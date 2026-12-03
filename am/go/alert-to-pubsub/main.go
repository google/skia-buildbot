// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// alert-to-pubsub accepts POST messages from Prometheus for alerts and publishes them to Google PubSub.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/go-chi/chi/v5"
	"go.skia.org/infra/go/alerts"
	"go.skia.org/infra/go/cleanup"
	"go.skia.org/infra/go/common"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
)

// flags
var (
	location = flag.String("location", "skia-public", "The name where this prometheus server is running.")
	period   = flag.Duration("period", 15*time.Second, "How often to query for alerts.")
	port     = flag.String("port", ":8000", "HTTP service address (e.g., ':8000')")
	project  = flag.String("project", "skia-public", "The GCE project name.")
	promPort = flag.String("prom_port", ":20000", "Metrics service address (e.g., ':10110')")
	simulate = flag.Bool("simulate", false, "Send simulated alerts as opposed to polling Prometheus.")
)

// metrics
var (
	failureCounter  = metrics2.GetCounter("pubsub_send_failure", nil)
	successCounter  = metrics2.GetCounter("pubsub_send_success", nil)
	inFlightCounter = metrics2.GetCounter("pubsub_send_in_flight", nil)
	sendLatency     = metrics2.GetFloat64SummaryMetric("pubsub_send_latency_s", nil)
	liveness        = metrics2.NewLiveness("alert_to_pubsub_incoming_alerts")
)

var (
	// Version can be changed via -ldflags.
	Version = "kubernetes"
)

var (
	sim1 = map[string]string{
		"__name__":   "ALERTS",
		"alertname":  "BotUnemployed",
		"alertstate": "firing",
		"bot":        "skia-rpi-064",
		"category":   "infra",
		"instance":   "skia-datahopper2:20000",
		"job":        "datahopper",
		"pool":       "Skia",
		"severity":   "critical",
		"swarming":   "chromium-swarm.appspot.com",
	}
	sim2 = map[string]string{
		"__name__":   "ALERTS",
		"alertname":  "BotMissing",
		"alertstate": "firing",
		"bot":        "skia-rpi-064",
		"category":   "infra",
		"instance":   "skia-datahopper2:20000",
		"job":        "datahopper",
		"pool":       "Skia",
		"severity":   "critical",
		"swarming":   "chromium-swarm.appspot.com",
	}

	stateFromResolved = map[bool]string{
		true:  alerts.STATE_RESOLVED,
		false: alerts.STATE_ACTIVE,
	}
)

const (
	LINK_TO_SOURCE = "link_to_source"
)

// Optimally we would just use the prometheus code itself for the definition of
// Alert, but their code includes a different version of opencensus initialized
// in an init() call somewhere in their code.

// Alert is a generic representation of an alert in the Prometheus eco-system.
type Alert struct {
	// Label value pairs for purpose of aggregation, matching, and disposition
	// dispatching. This must minimally include an "alertname" label.
	Labels map[string]string `json:"labels"`

	// Extra key/value information which does not define alert identity.
	Annotations map[string]string `json:"annotations"`

	// The known time range for this alert. Both ends are optional.
	StartsAt     time.Time `json:"startsAt,omitempty"`
	EndsAt       time.Time `json:"endsAt,omitempty"`
	GeneratorURL string    `json:"generatorURL,omitempty"`
}

// Resolved returns true if the activity interval ended in the past.
func (a *Alert) Resolved() bool {
	resolved := a.ResolvedAt(time.Now())
	if resolved {
		sklog.Warningf("This received alert is already resolved: %+v", a)
	}
	return resolved
}

// ResolvedAt returns true if the activity interval ended before
// the given timestamp.
func (a *Alert) ResolvedAt(ts time.Time) bool {
	if a.EndsAt.IsZero() {
		return false
	}
	return !a.EndsAt.After(ts)
}

// sendPubSub queues the given messages to be published asynchronously to the
// topic and awaits the results in a background goroutine to update metrics and
// log failures. It uses its own background context (bounded by
// topic.PublishSettings.Timeout) so publishing outlives the caller's request.
func sendPubSub(topic *pubsub.Topic, msgs ...map[string]string) {
	ctx := context.Background()
	start := time.Now()
	pubsubMsgs := make([]*pubsub.Message, 0, len(msgs))
	results := make([]*pubsub.PublishResult, 0, len(msgs))
	for _, msg := range msgs {
		if msg[alerts.LOCATION] == "" {
			msg[alerts.LOCATION] = *location
		}
		b, err := json.Marshal(msg)
		if err != nil {
			sklog.Errorf("Failed to encode message Data: %s: %#v", err, msg)
			continue
		}
		pubsubMsg := &pubsub.Message{
			Data: b,
		}
		// Queue inline so messages are batched and registered with the topic
		// before returning (and before topic.Stop runs on shutdown).
		pubsubMsgs = append(pubsubMsgs, pubsubMsg)
		results = append(results, topic.Publish(ctx, pubsubMsg))
	}
	if len(results) == 0 {
		return
	}
	inFlightCounter.Inc(int64(len(results)))
	go func() {
		for i, res := range results {
			if _, err := res.Get(ctx); err != nil {
				failureCounter.Inc(1)
				sklog.Errorf("Failed to send message %+v: %s", pubsubMsgs[i], err)
			} else {
				successCounter.Inc(1)
			}
			inFlightCounter.Dec(1)
		}
		sendLatency.Observe(time.Since(start).Seconds())
	}()
}

type Server struct {
	topic *pubsub.Topic
}

func NewServer(topic *pubsub.Topic) *Server {
	return &Server{
		topic: topic,
	}
}

func (s *Server) alertHandler(w http.ResponseWriter, r *http.Request) {
	liveness.Reset()
	var incomingAlerts []Alert
	b, err := io.ReadAll(r.Body)
	if err != nil {
		httputils.ReportError(w, err, "Failed to read JSON.", http.StatusInternalServerError)
		return
	}
	defer util.Close(r.Body)
	if err := json.Unmarshal(b, &incomingAlerts); err != nil {
		httputils.ReportError(w, err, "Failed to decode JSON.", http.StatusInternalServerError)
		return
	}
	sklog.Infof("Received %d incomingAlerts.", len(incomingAlerts))
	msgs := make([]map[string]string, 0, len(incomingAlerts)+1)
	for _, alert := range incomingAlerts {
		msg := map[string]string{
			alerts.STATE:   stateFromResolved[alert.Resolved()],
			LINK_TO_SOURCE: alert.GeneratorURL,
		}
		for k, v := range alert.Labels {
			msg[k] = v
		}
		for k, v := range alert.Annotations {
			msg[k] = v
		}
		msgs = append(msgs, msg)
	}

	// Send a healthz alert to be used as a marker that pubsub is still working.
	msgs = append(msgs, map[string]string{
		"__name__": "HEALTHZ",
	})
	sklog.Info("healthz")
	sendPubSub(s.topic, msgs...)
}

func main() {
	common.InitWithMust(
		"alert-to-pubsub",
		common.PrometheusOpt(promPort),
	)

	sklog.Infof("Version: %s", Version)

	ctx := context.Background()
	ts, err := google.DefaultTokenSource(ctx, pubsub.ScopePubSub)
	if err != nil {
		sklog.Fatal(err)
	}
	client, err := pubsub.NewClient(ctx, *project, option.WithTokenSource(ts))
	if err != nil {
		sklog.Fatal(err)
	}
	topic := client.Topic(alerts.TOPIC)
	exists, err := topic.Exists(ctx)
	if err != nil {
		sklog.Fatal(err)
	}
	if !exists {
		topic, err = client.CreateTopic(ctx, alerts.TOPIC)
		if err != nil {
			sklog.Fatal(err)
		}
	}
	cleanup.AtExit(topic.Stop)
	if *simulate {
		go func() {
			for range time.Tick(*period) {
				sendPubSub(topic, sim1, sim2)
			}
		}()
	}

	server := NewServer(topic)

	r := chi.NewRouter()
	r.HandleFunc("/api/v1/alerts", server.alertHandler)
	h := httputils.LoggingRequestResponse(r)
	h = httputils.HealthzAndHTTPS(h)
	http.Handle("/", h)
	sklog.Info("Ready to serve.")
	sklog.Fatal(http.ListenAndServe(*port, nil))
}
