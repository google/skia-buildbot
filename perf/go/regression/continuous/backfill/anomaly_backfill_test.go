// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package backfill

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	alertconfigmocks "go.skia.org/infra/perf/go/alerts/mock"
	"go.skia.org/infra/perf/go/regression"
)

func TestProcessBackfillMessage_InvalidJSON_ReturnsErrorAndTrue(t *testing.T) {
	l := &Listener{}
	msg := &pubsub.Message{
		Data: []byte("invalid json"),
	}
	alertID, shouldAck, err := l.processBackfillMessage(context.Background(), msg)
	require.Error(t, err)
	assert.Equal(t, int64(0), alertID)
	assert.True(t, shouldAck)
}

func TestProcessBackfillMessage_InvalidAlertID_ReturnsErrorAndTrue(t *testing.T) {
	l := &Listener{}
	msg := &pubsub.Message{
		Data: []byte(`{"alert_id":"abc"}`),
	}
	alertID, shouldAck, err := l.processBackfillMessage(context.Background(), msg)
	require.Error(t, err)
	assert.Equal(t, int64(0), alertID)
	assert.True(t, shouldAck)
}

func TestProcessBackfillMessage_AlertNotFound_ReturnsErrorAndTrue(t *testing.T) {
	cp := alertconfigmocks.NewConfigProvider(t)
	cp.On("GetAlertConfig", int64(123)).Return(nil, skerr.Fmt("not found"))
	l := &Listener{
		provider: cp,
	}
	req := regression.BackfillRequest{
		AlertID: 123,
	}
	data, _ := json.Marshal(req)
	msg := &pubsub.Message{
		Data: data,
	}
	alertID, shouldAck, err := l.processBackfillMessage(context.Background(), msg)
	require.Error(t, err)
	assert.Equal(t, int64(123), alertID)
	assert.True(t, shouldAck)
}

func TestBackfillMetricTags_UsesAlertIDLabel(t *testing.T) {
	assert.Equal(t, map[string]string{"alert_id": "123"}, backfillMetricTags(123))
	assert.Equal(t, map[string]string{"alert_id": ""}, backfillMetricTags(0))
}

func backfillCounts(alertID string) (runs, success, failure int64) {
	tags := map[string]string{"alert_id": alertID}
	return metrics2.GetCounter("perf_backfill_runs_total", tags).Get(),
		metrics2.GetCounter("perf_backfill_success_total", tags).Get(),
		metrics2.GetCounter("perf_backfill_failure_total", tags).Get()
}

func TestRecordBackfillResult_CountsByAlertAndSkipsMessagesWithoutAlert(t *testing.T) {
	runs, success, failure := backfillCounts("4242")

	recordBackfillResult(4242, nil)
	recordBackfillResult(4242, errors.New("detection failed"))
	recordBackfillResult(0, errors.New("undecodable message"))

	r, s, f := backfillCounts("4242")
	assert.Equal(t, int64(2), r-runs)
	assert.Equal(t, int64(1), s-success)
	assert.Equal(t, int64(1), f-failure)

	// No series with an empty alert_id is created for messages without an alert.
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if !strings.HasPrefix(mf.GetName(), "perf_backfill_") {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "alert_id" {
					assert.NotEmpty(t, lp.GetValue(), mf.GetName())
				}
			}
		}
	}
}
