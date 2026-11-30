// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package regression

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/perf/go/alerts"
	"go.skia.org/infra/perf/go/clustering2"
	"go.skia.org/infra/perf/go/config"
	"go.skia.org/infra/perf/go/progress"
)

func setDefaultRefiner(t *testing.T, name string) {
	old := config.Config
	config.Config = &config.InstanceConfig{AnomalyConfig: config.AnomalyConfig{DefaultRefiner: name}}
	t.Cleanup(func() { config.Config = old })
}

func TestRefinerName(t *testing.T) {
	setDefaultRefiner(t, "")
	assert.Equal(t, DefaultRefinerName, RefinerName(nil))
	assert.Equal(t, DefaultRefinerName, RefinerName(&alerts.Alert{}))
	assert.Equal(t, "improved", RefinerName(&alerts.Alert{Refiner: "improved"}))

	setDefaultRefiner(t, "anomaly_bounds")
	assert.Equal(t, "anomaly_bounds", RefinerName(&alerts.Alert{}))
	assert.Equal(t, "improved", RefinerName(&alerts.Alert{Refiner: "improved"}))

	config.Config = nil
	assert.Equal(t, DefaultRefinerName, RefinerName(&alerts.Alert{}))

	// Unknown names fall back to the refiner that runs for them.
	assert.Equal(t, DefaultRefinerName, RefinerName(&alerts.Alert{Refiner: "no-such-refiner"}))
	setDefaultRefiner(t, "no-such-default")
	assert.Equal(t, DefaultRefinerName, RefinerName(&alerts.Alert{}))
}

func refinerCounts(name string) (int64, int64) {
	tags := refinerMetricTags(name)
	return metrics2.GetCounter(refinerInputMetric, tags).Get(), metrics2.GetCounter(refinerOutputMetric, tags).Get()
}

// refinerTimerCount returns the number of samples of the refiner timer with
// the given refiner label.
func refinerTimerCount(t *testing.T, refinerName string) uint64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != "timer_"+refinerProcessTimerName+"_ns" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "refiner" && lp.GetValue() == refinerName {
					return m.GetSummary().GetSampleCount()
				}
			}
		}
	}
	return 0
}

func TestRefineAndReportRegressions_RecordsRefinerCounts(t *testing.T) {
	ctx := context.Background()
	const refinerName = AnomalyBoundsRefinerName
	setDefaultRefiner(t, "")
	cfg := &alerts.Alert{Radius: 5, Refiner: refinerName}
	mockRefiner := &mockRegressionRefiner{}
	p := &regressionDetectionProcess{
		request:           &RegressionDetectionRequest{Alert: cfg, Progress: progress.New()},
		regressionRefiner: mockRefiner,
		confirmedRegressionHandler: func(context.Context, *RegressionDetectionRequest, []*ConfirmedRegression, string) error {
			return nil
		},
	}
	responses := []*RegressionDetectionResponse{{Message: "a"}, {Message: "b"}, {Message: "c"}}
	confirmed := []*ConfirmedRegression{{Summary: &clustering2.ClusterSummaries{}}}
	mockRefiner.On("Process", ctx, cfg, responses).Return(confirmed, nil).Once()
	inBefore, outBefore := refinerCounts(refinerName)
	timerBefore := refinerTimerCount(t, refinerName)

	require.NoError(t, p.refineAndReportRegressions(ctx, responses))

	inAfter, outAfter := refinerCounts(refinerName)
	assert.Equal(t, int64(3), inAfter-inBefore)
	assert.Equal(t, int64(1), outAfter-outBefore)
	assert.Equal(t, uint64(1), refinerTimerCount(t, refinerName)-timerBefore)
}

func TestRefineAndReportRegressions_NoResponses_DoesNotRecordMetrics(t *testing.T) {
	ctx := context.Background()
	const refinerName = ImprovedRefinerName
	setDefaultRefiner(t, "")
	cfg := &alerts.Alert{Radius: 5, Refiner: refinerName}
	mockRefiner := &mockRegressionRefiner{}
	p := &regressionDetectionProcess{
		request:           &RegressionDetectionRequest{Alert: cfg, Progress: progress.New()},
		regressionRefiner: mockRefiner,
	}
	var responses []*RegressionDetectionResponse
	mockRefiner.On("Process", ctx, cfg, responses).Return(([]*ConfirmedRegression)(nil), nil).Once()
	inBefore, outBefore := refinerCounts(refinerName)
	timerBefore := refinerTimerCount(t, refinerName)

	require.NoError(t, p.refineAndReportRegressions(ctx, responses))

	inAfter, outAfter := refinerCounts(refinerName)
	assert.Equal(t, int64(0), inAfter-inBefore)
	assert.Equal(t, int64(0), outAfter-outBefore)
	assert.Equal(t, uint64(0), refinerTimerCount(t, refinerName)-timerBefore)
}

func TestRefineAndReportRegressions_RefinerError_DoesNotRecordCounts(t *testing.T) {
	setDefaultRefiner(t, "")
	ctx := context.Background()
	const refinerName = DefaultRefinerName
	cfg := &alerts.Alert{Radius: 5, Refiner: refinerName}
	mockRefiner := &mockRegressionRefiner{}
	p := &regressionDetectionProcess{
		request:           &RegressionDetectionRequest{Alert: cfg, Progress: progress.New()},
		regressionRefiner: mockRefiner,
	}
	responses := []*RegressionDetectionResponse{{Message: "a"}}
	mockRefiner.On("Process", ctx, cfg, responses).Return(([]*ConfirmedRegression)(nil), errors.New("refiner failed")).Once()
	inBefore, outBefore := refinerCounts(refinerName)

	require.Error(t, p.refineAndReportRegressions(ctx, responses))

	inAfter, outAfter := refinerCounts(refinerName)
	assert.Equal(t, int64(0), inAfter-inBefore)
	assert.Equal(t, int64(0), outAfter-outBefore)
}
