// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package api

import (
	"strings"

	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/perf/go/regression"
)

// Triage metrics are recorded on the API side so they cover every client
// (the UI, scripts and other services) and reflect the outcome of the
// request, not just a click in the UI.
const (
	// triageActionsMetric counts triage requests handled by the backend, by
	// action, backend and result.
	triageActionsMetric = "perf_triage_actions_total"

	// triageAnomaliesMetric counts anomalies changed by successful triage
	// requests, by action and backend. A bulk request on N anomalies adds N.
	triageAnomaliesMetric = "perf_triage_anomalies_total"
)

// Values of the "action" label.
const (
	triageActionFileBug      = "file_bug"
	triageActionAssociateBug = "associate_bug"
	triageActionIgnore       = "ignore"
	triageActionReset        = "reset"
	triageActionNudge        = "nudge"
	triageActionUnknown      = "unknown"

	// legacyTriageActionPrefix prefixes the status set through the legacy
	// /_/triage endpoint, e.g. "legacy_positive".
	legacyTriageActionPrefix = "legacy_"
)

// Values of the "backend" label.
const (
	triageBackendSkia       = "skia"
	triageBackendChromeperf = "chromeperf"
)

// Values of the "result" label.
const (
	triageResultSuccess = "success"
	triageResultError   = "error"
)

// editAnomaliesTriageAction maps an EditAnomaliesRequest action to the value of
// the "action" label. Unknown actions are grouped together to keep the label
// cardinality bounded.
func editAnomaliesTriageAction(action string) string {
	switch strings.ToUpper(action) {
	case "IGNORE":
		return triageActionIgnore
	case "RESET":
		return triageActionReset
	case "NUDGE":
		return triageActionNudge
	default:
		return triageActionUnknown
	}
}

// legacyTriageAction maps a status set through the legacy /_/triage endpoint
// to the value of the "action" label.
func legacyTriageAction(status regression.Status) string {
	for _, s := range regression.AllStatus {
		if s == status && s != regression.None {
			return legacyTriageActionPrefix + string(s)
		}
	}
	return legacyTriageActionPrefix + triageActionUnknown
}

// recordTriageAction records the outcome of a triage request that reached a
// triage backend. failed is true if the backend returned an error or the
// response carries an error message.
func recordTriageAction(action, backend string, numAnomalies int, failed bool) {
	result := triageResultSuccess
	if failed {
		result = triageResultError
	}
	metrics2.GetCounter(triageActionsMetric, map[string]string{
		"action":  action,
		"backend": backend,
		"result":  result,
	}).Inc(1)
	if !failed && numAnomalies > 0 {
		metrics2.GetCounter(triageAnomaliesMetric, map[string]string{
			"action":  action,
			"backend": backend,
		}).Inc(int64(numAnomalies))
	}
}

// triageBackendName returns the value of the "backend" label for the given
// backend.
func (api triageApi) triageBackendName(b TriageBackend) string {
	if b != nil && b == api.cpTriageBackend {
		return triageBackendChromeperf
	}
	return triageBackendSkia
}
