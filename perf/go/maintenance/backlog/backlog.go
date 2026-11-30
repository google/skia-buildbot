// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package backlog exports the size and age of the untriaged anomaly backlog
// per subscription (sheriff) as metrics.
package backlog

import (
	"context"
	"time"

	"go.opencensus.io/trace"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/sql/pool"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/perf/go/regression"
)

const (
	// BacklogMetric is the number of untriaged regressions per subscription.
	BacklogMetric = "perf_untriaged_backlog"

	// OldestAgeMetric is the age in seconds of the oldest untriaged regression
	// per subscription.
	OldestAgeMetric = "perf_untriaged_oldest_age_seconds"

	// queryTimeout bounds a single backlog query.
	queryTimeout = time.Minute
)

// untriagedBySubscription counts the untriaged regressions per subscription.
// Improvements are excluded, matching the default view of the anomalies table
// that sheriffs triage from. Regressions with an empty sub_name (alerts that
// don't come from a sheriff config) are kept, so the total backlog stays
// complete; they're reported with sub_name="". MIN(creation_time) is NULL
// only if every row of a subscription lacks a creation time.
const untriagedBySubscription = `
	SELECT
		sub_name, COUNT(*), MIN(creation_time)
	FROM
		Regressions2
	WHERE
		triage_status = $1
		AND (is_improvement = false OR is_improvement IS NULL)
		AND sub_name IS NOT NULL
	GROUP BY
		sub_name
	`

// subscriptionBacklog is the untriaged backlog of one subscription.
type subscriptionBacklog struct {
	count int64
	// oldest is the creation time of the oldest untriaged regression, or nil
	// if none of them has a creation time.
	oldest *time.Time
}

// Reporter periodically queries the untriaged backlog and exports it as
// gauges labeled by sub_name.
type Reporter struct {
	db  pool.Pool
	now func() time.Time

	// reported holds the subscriptions reported by the previous run, so that
	// subscriptions whose backlog dropped to zero are reset instead of keeping
	// their last value.
	reported map[string]bool
}

// New returns a new Reporter.
func New(db pool.Pool) *Reporter {
	return &Reporter{
		db:       db,
		now:      time.Now,
		reported: map[string]bool{},
	}
}

// Start reports the backlog every period until ctx is cancelled.
func (r *Reporter) Start(ctx context.Context, period time.Duration) {
	go util.RepeatCtx(ctx, period, func(ctx context.Context) {
		if err := r.ReportOnce(ctx); err != nil {
			// Keep the previous values; they're overwritten by the next
			// successful run.
			sklog.Errorf("Failed to report untriaged backlog: %s", err)
		}
	})
}

// ReportOnce queries the backlog and updates the gauges.
func (r *Reporter) ReportOnce(ctx context.Context) error {
	ctx, span := trace.StartSpan(ctx, "backlog.ReportOnce")
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	backlogs, err := r.query(ctx)
	if err != nil {
		return skerr.Wrap(err)
	}
	now := r.now()
	current := map[string]bool{}
	for subName, b := range backlogs {
		current[subName] = true
		tags := map[string]string{"sub_name": subName}
		metrics2.GetInt64Metric(BacklogMetric, tags).Update(b.count)
		metrics2.GetFloat64Metric(OldestAgeMetric, tags).Update(oldestAgeSeconds(now, b.oldest))
	}
	for subName := range r.reported {
		if !current[subName] {
			tags := map[string]string{"sub_name": subName}
			metrics2.GetInt64Metric(BacklogMetric, tags).Update(0)
			metrics2.GetFloat64Metric(OldestAgeMetric, tags).Update(0)
		}
	}
	r.reported = current
	return nil
}

// oldestAgeSeconds returns the age of the oldest untriaged regression, or 0
// if it's unknown. It's never negative, even with clock skew between the
// database and this process.
func oldestAgeSeconds(now time.Time, oldest *time.Time) float64 {
	if oldest == nil {
		return 0
	}
	return max(0, now.Sub(*oldest).Seconds())
}

func (r *Reporter) query(ctx context.Context) (map[string]subscriptionBacklog, error) {
	rows, err := r.db.Query(ctx, untriagedBySubscription, string(regression.Untriaged))
	if err != nil {
		return nil, skerr.Wrapf(err, "querying untriaged backlog")
	}
	defer rows.Close()
	ret := map[string]subscriptionBacklog{}
	for rows.Next() {
		var subName string
		var b subscriptionBacklog
		if err := rows.Scan(&subName, &b.count, &b.oldest); err != nil {
			return nil, skerr.Wrapf(err, "scanning untriaged backlog")
		}
		ret[subName] = b
	}
	if err := rows.Err(); err != nil {
		return nil, skerr.Wrapf(err, "reading untriaged backlog")
	}
	return ret, nil
}
