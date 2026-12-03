// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/alerts"
	"go.skia.org/infra/go/emulators/gcp_emulator"
	"go.skia.org/infra/go/util"
)

func summarySampleCount(t *testing.T, name string) uint64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() == name {
			var total uint64
			for _, m := range mf.GetMetric() {
				total += m.GetSummary().GetSampleCount()
			}
			return total
		}
	}
	return 0
}

func setupPubSubTestTopic(t *testing.T, ctx context.Context) (*pubsub.Topic, *pubsub.Subscription) {
	t.Helper()
	gcp_emulator.RequirePubSub(t)

	client, err := pubsub.NewClient(ctx, "test-project")
	require.NoError(t, err)
	t.Cleanup(func() { util.Close(client) })
	name := fmt.Sprintf("alert-to-pubsub-test-%s", uuid.New())
	topic, err := client.CreateTopic(ctx, name)
	require.NoError(t, err)
	t.Cleanup(topic.Stop)
	sub, err := client.CreateSubscription(ctx, name, pubsub.SubscriptionConfig{Topic: topic})
	require.NoError(t, err)
	return topic, sub
}

func receiveMessages(t *testing.T, ctx context.Context, sub *pubsub.Subscription, count int) []map[string]string {
	t.Helper()
	var mtx sync.Mutex
	var received [][]byte
	receiveCtx, cancelReceive := context.WithCancel(ctx)
	defer cancelReceive()
	require.NoError(t, sub.Receive(receiveCtx, func(_ context.Context, msg *pubsub.Message) {
		msg.Ack()
		mtx.Lock()
		defer mtx.Unlock()
		received = append(received, msg.Data)
		if len(received) == count {
			cancelReceive()
		}
	}))

	actual := make([]map[string]string, 0, len(received))
	for _, data := range received {
		var m map[string]string
		require.NoError(t, json.Unmarshal(data, &m))
		actual = append(actual, m)
	}
	return actual
}

func TestAlertHandler_MultipleAlerts_PublishesEveryAlertAndHealthz(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	topic, sub := setupPubSubTestTopic(t, ctx)

	startSuccess := successCounter.Get()
	startLatencyCount := summarySampleCount(t, "pubsub_send_latency_s")

	// The largest batch of alerts which Prometheus sends in a single request.
	const numAlerts = 64
	incoming := make([]Alert, 0, numAlerts)
	expected := make([]map[string]string, 0, numAlerts+1)
	for i := 0; i < numAlerts; i++ {
		alert := Alert{
			Labels:       map[string]string{"alertname": fmt.Sprintf("Alert%d", i)},
			Annotations:  map[string]string{"description": fmt.Sprintf("Description %d", i)},
			GeneratorURL: fmt.Sprintf("https://prom.example.com/%d", i),
		}
		state := alerts.STATE_ACTIVE
		if i == 0 {
			alert.EndsAt = time.Now().Add(-time.Minute)
			state = alerts.STATE_RESOLVED
		}
		incoming = append(incoming, alert)
		expected = append(expected, map[string]string{
			"alertname":     alert.Labels["alertname"],
			"description":   alert.Annotations["description"],
			LINK_TO_SOURCE:  alert.GeneratorURL,
			alerts.STATE:    state,
			alerts.LOCATION: *location,
		})
	}
	expected = append(expected, map[string]string{
		alerts.TYPE:     alerts.TYPE_HEALTHZ,
		alerts.LOCATION: *location,
	})

	body, err := json.Marshal(incoming)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/alerts", bytes.NewReader(body))
	NewServer(topic).alertHandler(w, r)
	require.Equal(t, http.StatusOK, w.Code)

	actual := receiveMessages(t, ctx, sub, len(expected))
	require.ElementsMatch(t, expected, actual)

	require.Eventually(t, func() bool {
		return inFlightCounter.Get() == 0 &&
			successCounter.Get() == startSuccess+int64(len(expected)) &&
			summarySampleCount(t, "pubsub_send_latency_s") == startLatencyCount+1
	}, 5*time.Second, 10*time.Millisecond)
}

func TestAlertHandler_PublishesAsynchronously_TracksInFlightAndLatency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	topic, sub := setupPubSubTestTopic(t, ctx)
	// Delay batch flushing so the handler must return before Pub/Sub accepts the messages.
	topic.PublishSettings.DelayThreshold = 30 * time.Second

	startSuccess := successCounter.Get()
	startLatencyCount := summarySampleCount(t, "pubsub_send_latency_s")

	body, err := json.Marshal([]Alert{{
		Labels: map[string]string{"alertname": "DelayedAlert"},
	}})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/alerts", bytes.NewReader(body))

	start := time.Now()
	NewServer(topic).alertHandler(w, r)
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int64(2), inFlightCounter.Get())

	// Flushing via Stop mirrors graceful shutdown and releases the delayed batch immediately.
	topic.Stop()

	require.Eventually(t, func() bool {
		return inFlightCounter.Get() == 0 &&
			successCounter.Get() == startSuccess+2 &&
			summarySampleCount(t, "pubsub_send_latency_s") == startLatencyCount+1
	}, 5*time.Second, 10*time.Millisecond)

	actual := receiveMessages(t, ctx, sub, 2)
	require.Len(t, actual, 2)
}

func TestSendPubSub_StoppedTopic_TracksFailureAndClearsInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	topic, _ := setupPubSubTestTopic(t, ctx)
	topic.Stop()

	startFailure := failureCounter.Get()
	startLatencyCount := summarySampleCount(t, "pubsub_send_latency_s")

	sendPubSub(topic, map[string]string{"alertname": "A"}, map[string]string{"alertname": "B"})

	require.Eventually(t, func() bool {
		return inFlightCounter.Get() == 0 &&
			failureCounter.Get() == startFailure+2 &&
			summarySampleCount(t, "pubsub_send_latency_s") == startLatencyCount+1
	}, 5*time.Second, 10*time.Millisecond)
}
