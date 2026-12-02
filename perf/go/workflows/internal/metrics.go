// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"go.temporal.io/sdk/workflow"
)

// Names of the metrics emitted from workflow code.
const (
	// anomalyGroupIgnoredMetric counts groups whose action is NOACTION.
	anomalyGroupIgnoredMetric = "anomalygroup_ignored_total"

	// anomalyGroupReportedMetric counts groups for which a bug was filed.
	anomalyGroupReportedMetric = "anomalygroup_reported_total"

	// anomalyGroupBisectedMetric counts groups whose bisection completed and
	// was post-processed.
	anomalyGroupBisectedMetric = "anomalygroup_bisected_total"

	// anomalyGroupCulpritFoundMetric counts bisections whose culprits were
	// persisted.
	anomalyGroupCulpritFoundMetric = "anomalygroup_culprit_found_total"

	// autobisectionResultMetric counts saved autobisection results by their
	// status label: INSIGNIFICANT (the sandwich verification found no
	// significant difference), NO_CULPRIT_FOUND (the regression reproduced
	// but no culprit was found) or FOUND_CULPRITS, and by the Pinpoint job's
	// job_status label (completed, failed, cancelled or other).
	//
	// Failed and cancelled jobs usually have no difference and at most two
	// states, so they are saved as INSIGNIFICANT too. Use
	// job_status="completed" when measuring how often a bisected anomaly
	// didn't reproduce.
	autobisectionResultMetric = "perf_autobisection_result_total"
)

// incWorkflowCounter increments the counter with the given name by one.
//
// Counters in workflow code must go through workflow.GetMetricsHandler instead
// of metrics2. Temporal re-executes workflow code when it replays a
// workflow's history (e.g. after a worker restart or a sticky cache eviction),
// so incrementing a metrics2 counter directly counts the same event again on
// every replay. The handler returned by workflow.GetMetricsHandler is replay
// aware and drops metrics while replaying. In production the worker bridges
// this handler to metrics2 (see //temporal/go/metrics), so the metric names
// are unchanged; the SDK adds a workflow_type label.
func incWorkflowCounter(ctx workflow.Context, name string, tags map[string]string) {
	h := workflow.GetMetricsHandler(ctx)
	if len(tags) > 0 {
		h = h.WithTags(tags)
	}
	h.Counter(name).Inc(1)
}

// subscriptionTags returns the "sub_name" label with the anomaly group's
// subscription (sheriff). All the workflow counters carry it, so the label set
// of each metric is always the same. It builds a new map instead of copying
// one, because iterating over a map isn't deterministic in workflow code.
func subscriptionTags(subName string) map[string]string {
	return map[string]string{"sub_name": subName}
}
