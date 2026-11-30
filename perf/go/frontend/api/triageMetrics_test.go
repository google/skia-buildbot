// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.skia.org/infra/go/alogin"
	aloginMocks "go.skia.org/infra/go/alogin/mocks"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/roles"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/perf/go/alerts"
	"go.skia.org/infra/perf/go/config"
	perfgit_mocks "go.skia.org/infra/perf/go/git/mocks"
	"go.skia.org/infra/perf/go/git/provider"
	perf_issuetracker "go.skia.org/infra/perf/go/issuetracker"
	"go.skia.org/infra/perf/go/regression"
	regression_mocks "go.skia.org/infra/perf/go/regression/mocks"
	"go.skia.org/infra/perf/go/types"
)

func triageActionsCount(action, backend, result string) int64 {
	return metrics2.GetCounter(triageActionsMetric, map[string]string{
		"action": action, "backend": backend, "result": result,
	}).Get()
}

func triageAnomaliesCount(action, backend string) int64 {
	return metrics2.GetCounter(triageAnomaliesMetric, map[string]string{
		"action": action, "backend": backend,
	}).Get()
}

// setInstanceConfig sets config.Config for the duration of the test so the
// tests don't depend on the order in which other tests set it.
func setInstanceConfig(t *testing.T, cfg *config.InstanceConfig) {
	orig := config.Config
	config.Config = cfg
	t.Cleanup(func() { config.Config = orig })
}

func editorLogin() *aloginMocks.Login {
	login := &aloginMocks.Login{}
	login.On("HasRole", mock.Anything, roles.Editor).Return(true)
	return login
}

func postJSON(t *testing.T, path string, body interface{}) (*httptest.ResponseRecorder, *http.Request) {
	b, err := json.Marshal(body)
	assert.NoError(t, err)
	return httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, bytes.NewBuffer(b))
}

func TestTriageMetrics_FileNewBug_SuccessAndError(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{})
	req := perf_issuetracker.FileBugRequest{Title: "t", Keys: []string{"1", "2", "3"}}

	okBefore := triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultSuccess)
	errBefore := triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultError)
	anomaliesBefore := triageAnomaliesCount(triageActionFileBug, triageBackendChromeperf)

	backend := &MockTriageBackend{}
	backend.On("FileBug", testutils.AnyContext, mock.Anything).Return(&SkiaFileBugResponse{BugId: 1}, nil).Once()
	w, r := postJSON(t, "/_/triage/file_bug", req)
	NewTriageApi(editorLogin(), backend, nil, nil).FileNewBug(w, r)

	backend = &MockTriageBackend{}
	backend.On("FileBug", testutils.AnyContext, mock.Anything).Return(&SkiaFileBugResponse{}, errors.New("backend error")).Once()
	w, r = postJSON(t, "/_/triage/file_bug", req)
	NewTriageApi(editorLogin(), backend, nil, nil).FileNewBug(w, r)

	assert.Equal(t, int64(1), triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultSuccess)-okBefore)
	assert.Equal(t, int64(1), triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultError)-errBefore)
	// Only the successful request adds its anomalies.
	assert.Equal(t, int64(3), triageAnomaliesCount(triageActionFileBug, triageBackendChromeperf)-anomaliesBefore)
}

func TestTriageMetrics_FileNewBug_SoftErrorInResponseIsCountedAsError(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{})
	okBefore := triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultSuccess)
	errBefore := triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultError)
	anomaliesBefore := triageAnomaliesCount(triageActionFileBug, triageBackendChromeperf)

	// The backend reports the failure in the response instead of returning an error.
	backend := &MockTriageBackend{}
	backend.On("FileBug", testutils.AnyContext, mock.Anything).Return(&SkiaFileBugResponse{Error: "quota exceeded"}, nil).Once()
	w, r := postJSON(t, "/_/triage/file_bug", perf_issuetracker.FileBugRequest{Title: "t", Keys: []string{"1", "2"}})
	NewTriageApi(editorLogin(), backend, nil, nil).FileNewBug(w, r)

	assert.Equal(t, int64(0), triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultSuccess)-okBefore)
	assert.Equal(t, int64(1), triageActionsCount(triageActionFileBug, triageBackendChromeperf, triageResultError)-errBefore)
	assert.Equal(t, int64(0), triageAnomaliesCount(triageActionFileBug, triageBackendChromeperf)-anomaliesBefore)
}

func TestTriageMetrics_EditAnomalies_ActionsAreNormalized(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{})
	for _, tc := range []struct {
		requestAction string
		labelAction   string
	}{
		{"IGNORE", triageActionIgnore},
		{"ignore", triageActionIgnore},
		{"RESET", triageActionReset},
		{"NUDGE", triageActionNudge},
		{"SOMETHING_ELSE", triageActionUnknown},
	} {
		t.Run(tc.requestAction, func(t *testing.T) {
			before := triageActionsCount(tc.labelAction, triageBackendChromeperf, triageResultSuccess)
			anomaliesBefore := triageAnomaliesCount(tc.labelAction, triageBackendChromeperf)

			backend := &MockTriageBackend{}
			backend.On("EditAnomalies", testutils.AnyContext, mock.Anything).Return(&EditAnomaliesResponse{}, nil).Once()
			w, r := postJSON(t, "/_/triage/edit_anomalies", EditAnomaliesRequest{Keys: []string{"1", "2"}, Action: tc.requestAction})
			NewTriageApi(editorLogin(), backend, nil, nil).EditAnomalies(w, r)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, int64(1), triageActionsCount(tc.labelAction, triageBackendChromeperf, triageResultSuccess)-before)
			assert.Equal(t, int64(2), triageAnomaliesCount(tc.labelAction, triageBackendChromeperf)-anomaliesBefore)
		})
	}
}

func TestTriageMetrics_EditAnomalies_InvalidRequestIsNotCounted(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{})
	before := triageActionsCount(triageActionIgnore, triageBackendChromeperf, triageResultSuccess)
	errBefore := triageActionsCount(triageActionIgnore, triageBackendChromeperf, triageResultError)

	// No keys: rejected before reaching the backend.
	w, r := postJSON(t, "/_/triage/edit_anomalies", EditAnomaliesRequest{Action: "IGNORE"})
	NewTriageApi(editorLogin(), &MockTriageBackend{}, nil, nil).EditAnomalies(w, r)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, int64(0), triageActionsCount(triageActionIgnore, triageBackendChromeperf, triageResultSuccess)-before)
	assert.Equal(t, int64(0), triageActionsCount(triageActionIgnore, triageBackendChromeperf, triageResultError)-errBefore)
}

func TestTriageMetrics_AssociateAlerts_SkiaBackend(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{FetchAnomaliesFromSql: true})

	before := triageActionsCount(triageActionAssociateBug, triageBackendSkia, triageResultSuccess)
	anomaliesBefore := triageAnomaliesCount(triageActionAssociateBug, triageBackendSkia)

	sqlBackend := &MockTriageBackend{}
	sqlBackend.On("AssociateAlerts", testutils.AnyContext, mock.Anything).Return(&SkiaAssociateBugResponse{BugId: 7}, nil).Once()
	w, r := postJSON(t, "/_/triage/associate_alerts", SkiaAssociateBugRequest{BugId: 7, Keys: []string{"a", "b", "c", "d"}})
	NewTriageApi(editorLogin(), &MockTriageBackend{}, sqlBackend, nil).AssociateAlerts(w, r)

	sqlBackend.AssertExpectations(t)
	assert.Equal(t, int64(1), triageActionsCount(triageActionAssociateBug, triageBackendSkia, triageResultSuccess)-before)
	assert.Equal(t, int64(4), triageAnomaliesCount(triageActionAssociateBug, triageBackendSkia)-anomaliesBefore)
}

func TestLegacyTriageAction(t *testing.T) {
	assert.Equal(t, "legacy_positive", legacyTriageAction(regression.Positive))
	assert.Equal(t, "legacy_negative", legacyTriageAction(regression.Negative))
	assert.Equal(t, "legacy_untriaged", legacyTriageAction(regression.Untriaged))
	assert.Equal(t, "legacy_unknown", legacyTriageAction(regression.None))
	assert.Equal(t, "legacy_unknown", legacyTriageAction(regression.Status("made-up")))
}

func TestTriageMetrics_LegacyTriageHandler_SuccessAndError(t *testing.T) {
	setInstanceConfig(t, &config.InstanceConfig{})
	okBefore := triageActionsCount("legacy_positive", triageBackendSkia, triageResultSuccess)
	errBefore := triageActionsCount("legacy_positive", triageBackendSkia, triageResultError)
	anomaliesBefore := triageAnomaliesCount("legacy_positive", triageBackendSkia)

	login := editorLogin()
	login.On("LoggedInAs", mock.Anything).Return(alogin.EMail("someone@example.com"))
	git := &perfgit_mocks.Git{}
	git.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(10)).Return(provider.Commit{CommitNumber: 10}, nil)
	store := regression_mocks.NewStore(t)
	store.On("TriageHigh", testutils.AnyContext, types.CommitNumber(10), "1", mock.Anything).Return(nil).Once()
	store.On("TriageHigh", testutils.AnyContext, types.CommitNumber(10), "1", mock.Anything).Return(errors.New("db error")).Once()
	rApi := regressionsApi{loginProvider: login, perfGit: git, regStore: store}
	req := TriageRequest{
		Cid:         10,
		Alert:       alerts.Alert{IDAsString: "1"},
		Triage:      regression.TriageStatus{Status: regression.Positive},
		ClusterType: "high",
	}

	w, r := postJSON(t, "/_/triage", req)
	rApi.triageHandler(w, r)
	assert.Equal(t, http.StatusOK, w.Code)
	w, r = postJSON(t, "/_/triage", req)
	rApi.triageHandler(w, r)
	assert.Equal(t, http.StatusInternalServerError, w.Code)

	assert.Equal(t, int64(1), triageActionsCount("legacy_positive", triageBackendSkia, triageResultSuccess)-okBefore)
	assert.Equal(t, int64(1), triageActionsCount("legacy_positive", triageBackendSkia, triageResultError)-errBefore)
	// Only the successful request adds its anomaly.
	assert.Equal(t, int64(1), triageAnomaliesCount("legacy_positive", triageBackendSkia)-anomaliesBefore)
}
