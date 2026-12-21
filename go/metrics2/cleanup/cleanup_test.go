// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package metrics_cleanup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/metrics2"
	metrics_testutils "go.skia.org/infra/go/metrics2/testutils"
)

func setupPromClient(t *testing.T) metrics2.Client {
	t.Helper()
	oldReg := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	t.Cleanup(func() {
		prometheus.DefaultRegisterer = oldReg
	})
	return metrics2.NewPromClient()
}

func TestDoMetricsWithCleanupOnce_PreservesActiveMetrics(t *testing.T) {
	ctx := context.Background()
	client := setupPromClient(t)
	lv := client.NewLiveness("test_liveness")

	tags1 := map[string]string{"id": "1"}
	tags2 := map[string]string{"id": "2"}
	tags3 := map[string]string{"id": "3"}

	// First cycle: metrics 1 and 2 are active.
	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(10)
		m2 := client.GetInt64Metric("test_metric", tags2)
		m2.Update(20)
		return []metrics2.Int64Metric{m1, m2}, nil
	})
	require.Equal(t, "10", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, "20", metrics_testutils.GetRecordedMetric(t, "test_metric", tags2))

	// Second cycle: metric 2 finishes, metric 1 stays active, metric 3 starts.
	// Non-zero metric 2 is reset to 0 and retained for one cycle before deletion.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(11)
		m3 := client.GetInt64Metric("test_metric", tags3)
		m3.Update(30)
		return []metrics2.Int64Metric{m1, m3}, nil
	})
	require.Equal(t, "11", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags2))
	require.Equal(t, "30", metrics_testutils.GetRecordedMetric(t, "test_metric", tags3))
	require.Len(t, oldMetrics, 3)

	// Third cycle: metric 1 finishes, metric 3 stays active.
	// Metric 2 (already zeroed) is deleted; metric 1 is reset to 0 and retained.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m3 := client.GetInt64Metric("test_metric", tags3)
		m3.Update(31)
		return []metrics2.Int64Metric{m3}, nil
	})
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, `Could not find anything for test_metric{id="2"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags2))
	require.Equal(t, "31", metrics_testutils.GetRecordedMetric(t, "test_metric", tags3))
	require.Len(t, oldMetrics, 2)

	// Fourth cycle: metric 3 stays active; zeroed metric 1 is now deleted.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m3 := client.GetInt64Metric("test_metric", tags3)
		m3.Update(32)
		return []metrics2.Int64Metric{m3}, nil
	})
	require.Equal(t, `Could not find anything for test_metric{id="1"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, "32", metrics_testutils.GetRecordedMetric(t, "test_metric", tags3))
	require.Len(t, oldMetrics, 1)
}

func TestDoMetricsWithCleanupOnce_ErrorPreservesMetrics(t *testing.T) {
	ctx := context.Background()
	client := setupPromClient(t)
	lv := client.NewLiveness("test_liveness")

	tags1 := map[string]string{"id": "1"}

	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(42)
		return []metrics2.Int64Metric{m1}, nil
	})

	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, errors.New("transient error")
	})
	require.Equal(t, "42", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Len(t, oldMetrics, 1)
}

func TestDoMetricsWithCleanupOnce_CleansUpAllWhenEmpty(t *testing.T) {
	ctx := context.Background()
	client := setupPromClient(t)
	lv := client.NewLiveness("test_liveness")

	tags1 := map[string]string{"id": "1"}
	tags2 := map[string]string{"id": "2"}
	tags3 := map[string]string{"id": "3"}

	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(10)
		m2 := client.GetInt64Metric("test_metric", tags2)
		m2.Update(20)
		m3 := client.GetInt64Metric("test_metric", tags3)
		m3.Update(0)
		return []metrics2.Int64Metric{m1, m2, m3}, nil
	})

	// First empty cycle: non-zero metrics are reset to 0 and retained; already-zero
	// metric is deleted immediately.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, nil
	})
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags2))
	require.Equal(t, `Could not find anything for test_metric{id="3"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags3))
	require.Len(t, oldMetrics, 2)

	// Second empty cycle: zeroed metrics are deleted.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, nil
	})
	require.Equal(t, `Could not find anything for test_metric{id="1"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Equal(t, `Could not find anything for test_metric{id="2"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags2))
	require.Empty(t, oldMetrics)
}

func TestDoMetricsWithCleanupOnce_ReappearingMetric(t *testing.T) {
	ctx := context.Background()
	client := setupPromClient(t)
	lv := client.NewLiveness("test_liveness")

	tags1 := map[string]string{"id": "1"}

	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(1)
		return []metrics2.Int64Metric{m1}, nil
	})

	// Disappears: reset to 0 and retained.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, nil
	})
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Len(t, oldMetrics, 1)

	// Reappears active: stays registered at 1.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		m1 := client.GetInt64Metric("test_metric", tags1)
		m1.Update(1)
		return []metrics2.Int64Metric{m1}, nil
	})
	require.Equal(t, "1", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Len(t, oldMetrics, 1)

	// Disappears again: reset to 0 for one cycle again, not deleted immediately.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, nil
	})
	require.Equal(t, "0", metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Len(t, oldMetrics, 1)

	// Still absent: deleted.
	oldMetrics = doMetricsWithCleanupOnce(ctx, oldMetrics, lv, func(ctx context.Context, now time.Time) ([]metrics2.Int64Metric, error) {
		return nil, nil
	})
	require.Equal(t, `Could not find anything for test_metric{id="1"}`, metrics_testutils.GetRecordedMetric(t, "test_metric", tags1))
	require.Empty(t, oldMetrics)
}
