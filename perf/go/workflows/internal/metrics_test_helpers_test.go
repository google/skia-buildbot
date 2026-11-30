// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"go.temporal.io/sdk/client"
)

// countingMetricsHandler is a client.MetricsHandler that records counter
// increments so tests can assert on the metrics emitted by workflows.
type countingMetricsHandler struct {
	tags   map[string]string
	mu     *sync.Mutex
	counts map[string]int64
}

func newCountingMetricsHandler() *countingMetricsHandler {
	return &countingMetricsHandler{
		tags:   map[string]string{},
		mu:     &sync.Mutex{},
		counts: map[string]int64{},
	}
}

// metricKey returns "name" or "name{k1=v1,k2=v2}" with keys sorted.
func metricKey(name string, tags map[string]string) string {
	if len(tags) == 0 {
		return name
	}
	parts := []string{}
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		parts = append(parts, fmt.Sprintf("%s=%s", k, tags[k]))
	}
	return name + "{" + strings.Join(parts, ",") + "}"
}

// WithTags implements client.MetricsHandler.
func (h *countingMetricsHandler) WithTags(tags map[string]string) client.MetricsHandler {
	// Pre-allocate so a zero-value handler (nil h.tags) doesn't panic.
	merged := make(map[string]string, len(h.tags)+len(tags))
	maps.Copy(merged, h.tags)
	maps.Copy(merged, tags)
	return &countingMetricsHandler{tags: merged, mu: h.mu, counts: h.counts}
}

// Counter implements client.MetricsHandler.
func (h *countingMetricsHandler) Counter(name string) client.MetricsCounter {
	key := metricKey(name, h.tags)
	return counterFunc(func(d int64) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.counts[key] += d
	})
}

// Gauge implements client.MetricsHandler.
func (h *countingMetricsHandler) Gauge(name string) client.MetricsGauge {
	return client.MetricsNopHandler.Gauge(name)
}

// Timer implements client.MetricsHandler.
func (h *countingMetricsHandler) Timer(name string) client.MetricsTimer {
	return client.MetricsNopHandler.Timer(name)
}

// count returns the value of the counter with the given name and tags.
func (h *countingMetricsHandler) count(name string, tags map[string]string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[metricKey(name, tags)]
}

type counterFunc func(int64)

func (f counterFunc) Inc(d int64) { f(d) }
