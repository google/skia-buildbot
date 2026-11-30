// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package backlog

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/sql/pool"
	"go.skia.org/infra/perf/go/sql/sqltest"
)

func insertRegression(ctx context.Context, t *testing.T, db pool.Pool, subName, status string, isImprovement bool, created time.Time) string {
	id := uuid.NewString()
	_, err := db.Exec(ctx, `INSERT INTO Regressions2 (id, sub_name, triage_status, is_improvement, creation_time) VALUES ($1, $2, $3, $4, $5)`,
		id, subName, status, isImprovement, created)
	require.NoError(t, err)
	return id
}

func gauges(subName string) (int64, float64) {
	tags := map[string]string{"sub_name": subName}
	return metrics2.GetInt64Metric(BacklogMetric, tags).Get(), metrics2.GetFloat64Metric(OldestAgeMetric, tags).Get()
}

func TestReportOnce_ExportsBacklogPerSubscriptionAndResetsEmptyOnes(t *testing.T) {
	ctx := context.Background()
	db := sqltest.NewSpannerDBForTests(t, "backlog")
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	const subA, subB = "backlog-test-sheriff-a", "backlog-test-sheriff-b"

	insertRegression(ctx, t, db, subA, "untriaged", false, now.Add(-3*time.Hour))
	insertRegression(ctx, t, db, subA, "untriaged", false, now.Add(-time.Hour))
	// Not part of the backlog: triaged, ignored, and improvements.
	insertRegression(ctx, t, db, subA, "ignored", false, now.Add(-10*time.Hour))
	insertRegression(ctx, t, db, subA, "negative", false, now.Add(-10*time.Hour))
	insertRegression(ctx, t, db, subA, "untriaged", true, now.Add(-10*time.Hour))
	idB := insertRegression(ctx, t, db, subB, "untriaged", false, now.Add(-30*time.Minute))

	r := New(db)
	r.now = func() time.Time { return now }
	require.NoError(t, r.ReportOnce(ctx))

	count, age := gauges(subA)
	assert.Equal(t, int64(2), count)
	assert.InDelta(t, (3 * time.Hour).Seconds(), age, 1)
	count, age = gauges(subB)
	assert.Equal(t, int64(1), count)
	assert.InDelta(t, (30 * time.Minute).Seconds(), age, 1)

	// Once subB has nothing left to triage it no longer appears in the query
	// results; its gauges must drop to zero instead of keeping the old value.
	_, err := db.Exec(ctx, `UPDATE Regressions2 SET triage_status = 'ignored' WHERE id = $1`, idB)
	require.NoError(t, err)
	require.NoError(t, r.ReportOnce(ctx))

	count, age = gauges(subB)
	assert.Equal(t, int64(0), count)
	assert.Equal(t, float64(0), age)
	count, _ = gauges(subA)
	assert.Equal(t, int64(2), count)
}

func TestReportOnce_NullColumnsAndClockSkew(t *testing.T) {
	ctx := context.Background()
	db := sqltest.NewSpannerDBForTests(t, "backlog")
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	const subNullImprovement = "backlog-test-null-improvement"
	const subNullCreation = "backlog-test-null-creation"
	const subFuture = "backlog-test-future"

	// is_improvement IS NULL counts as a regression.
	_, err := db.Exec(ctx, `INSERT INTO Regressions2 (id, sub_name, triage_status, creation_time) VALUES ($1, $2, 'untriaged', $3)`,
		uuid.NewString(), subNullImprovement, now.Add(-2*time.Hour))
	require.NoError(t, err)
	// sub_name IS NULL is skipped.
	_, err = db.Exec(ctx, `INSERT INTO Regressions2 (id, triage_status, is_improvement, creation_time) VALUES ($1, 'untriaged', false, $2)`,
		uuid.NewString(), now.Add(-2*time.Hour))
	require.NoError(t, err)
	// creation_time IS NULL is counted, with an unknown (zero) age.
	_, err = db.Exec(ctx, `INSERT INTO Regressions2 (id, sub_name, triage_status, is_improvement, creation_time) VALUES ($1, $2, 'untriaged', false, NULL)`,
		uuid.NewString(), subNullCreation)
	require.NoError(t, err)
	// A creation time after now (clock skew) gives age 0, not a negative age.
	insertRegression(ctx, t, db, subFuture, "untriaged", false, now.Add(time.Minute))

	r := New(db)
	r.now = func() time.Time { return now }
	require.NoError(t, r.ReportOnce(ctx))

	count, age := gauges(subNullImprovement)
	assert.Equal(t, int64(1), count)
	assert.InDelta(t, (2 * time.Hour).Seconds(), age, 1)
	count, age = gauges(subNullCreation)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, float64(0), age)
	count, age = gauges(subFuture)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, float64(0), age)
	_, found := r.reported[""]
	assert.False(t, found, "regressions with a NULL sub_name must not be reported")
}

func TestOldestAgeSeconds(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	assert.Equal(t, float64(0), oldestAgeSeconds(now, nil))
	assert.Equal(t, float64(60), oldestAgeSeconds(now, &past))
	assert.Equal(t, float64(0), oldestAgeSeconds(now, &future))
}
