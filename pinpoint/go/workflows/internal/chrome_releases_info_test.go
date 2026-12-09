// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/gerrit"
	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/gitiles"
	gitiles_mocks "go.skia.org/infra/go/gitiles/mocks"
	"go.skia.org/infra/go/skerr"
)

func TestFilterBuilds_UnchangedVersion_Skipped(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	build := BuildInfo{
		Browser:  "chrome",
		Channel:  "stable",
		Platform: "mac",
		Version:  "136.0.7103.153",
	}
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/stable/mac.json").
		Return([]byte(`{"browser":"chrome","channel":"stable","platform":"mac","version":"136.0.7103.153"}`), nil).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{build})

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFilterBuilds_UpdatedVersion_Included(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	build := BuildInfo{
		Browser:  "chrome",
		Channel:  "stable",
		Platform: "mac",
		Version:  "136.0.7103.154",
	}
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/stable/mac.json").
		Return([]byte(`{"browser":"chrome","channel":"stable","platform":"mac","version":"136.0.7103.153"}`), nil).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{build})

	require.NoError(t, err)
	assert.Equal(t, []BuildInfo{build}, got)
}

func TestFilterBuilds_MissingFile_Included(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	build := BuildInfo{
		Browser:  "safari",
		Channel:  "technology-preview",
		Platform: "mac",
		Version:  "255",
	}
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/safari/technology-preview/mac.json").
		Return(nil, skerr.Wrapf(gitiles.ErrNotFound, "Request got status \"404 Not Found\"")).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{build})

	require.NoError(t, err)
	assert.Equal(t, []BuildInfo{build}, got)
}

func TestFilterBuilds_InvalidJSON_ReturnsError(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	build := BuildInfo{
		Browser:  "chrome",
		Channel:  "dev",
		Platform: "windows",
		Version:  "137.0.7151.10",
	}
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/dev/windows.json").
		Return([]byte(`{invalid json`), nil).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{build})

	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "testing/perf/cbb_ref_info/chrome/dev/windows.json")
}

func TestFilterBuilds_UnexpectedGitilesError_Propagated(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	build := BuildInfo{
		Browser:  "chrome",
		Channel:  "stable",
		Platform: "android",
		Version:  "136.0.7103.153",
	}
	gitilesErr := errors.New("503 service unavailable")
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/stable/android.json").
		Return(nil, gitilesErr).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{build})

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, gitilesErr)
}

func TestFilterBuilds_MixedBuilds_ReturnsOnlyNewAndUpdated(t *testing.T) {
	repo := gitiles_mocks.NewGitilesRepo(t)
	unchanged := BuildInfo{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.153"}
	updated := BuildInfo{Browser: "chrome", Channel: "dev", Platform: "windows", Version: "137.0.7151.11"}
	missing := BuildInfo{Browser: "edge", Channel: "stable", Platform: "windows", Version: "136.0.3240.50"}

	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/stable/mac.json").
		Return([]byte(`{"browser":"chrome","channel":"stable","platform":"mac","version":"136.0.7103.153"}`), nil).Once()
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/chrome/dev/windows.json").
		Return([]byte(`{"browser":"chrome","channel":"dev","platform":"windows","version":"137.0.7151.10"}`), nil).Once()
	repo.On("ReadFile", mock.Anything, "testing/perf/cbb_ref_info/edge/stable/windows.json").
		Return(nil, gitiles.ErrNotFound).Once()

	got, err := filterBuilds(context.Background(), repo, []BuildInfo{unchanged, updated, missing})

	require.NoError(t, err)
	assert.Equal(t, []BuildInfo{updated, missing}, got)
}

func TestGetChromeBuilds_ValidResponse_SelectsLatestPerChannelAndPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[
			{"channel": "Stable", "platform": "Mac", "version": "136.0.7103.100"},
			{"channel": "Stable", "platform": "Mac", "version": "136.0.7103.153"},
			{"channel": "Beta", "platform": "Mac", "version": "137.0.7150.10"},
			{"channel": "Dev", "platform": "Linux", "version": "137.0.7151.10"},
			{"channel": "Dev", "platform": "Windows", "version": "not-a-version"},
			{"channel": "Dev", "platform": "Windows", "version": "137.0.7151.12"}
		]`))
	}))
	defer srv.Close()

	got, err := getChromeBuilds(context.Background(), srv.Client(), srv.URL)

	require.NoError(t, err)
	assert.ElementsMatch(t, []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.153"},
		{Browser: "chrome", Channel: "dev", Platform: "windows", Version: "137.0.7151.12"},
	}, got)
}

func TestGetChromeBuilds_HTTPFailure_ReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := srv.URL
	client := srv.Client()
	srv.Close()

	got, err := getChromeBuilds(context.Background(), client, closedURL)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "failed to get ChromiumDash response")
}

func TestGetChromeBuilds_NonOKStatus_ReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	got, err := getChromeBuilds(context.Background(), srv.Client(), srv.URL)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "500")
}

func TestGetChromeBuilds_InvalidJSON_ReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not valid json`))
	}))
	defer srv.Close()

	got, err := getChromeBuilds(context.Background(), srv.Client(), srv.URL)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "failed to decode ChromiumDash response")
}

func overrideGerritIntervals(t *testing.T, initial, maxInterval, maxElapsed, poll time.Duration) {
	t.Helper()
	origInitial := gerritRetryInitialInterval
	origMaxInterval := gerritRetryMaxInterval
	origMaxElapsed := gerritRetryMaxElapsedTime
	origPoll := clSubmitPollInterval
	gerritRetryInitialInterval = initial
	gerritRetryMaxInterval = maxInterval
	gerritRetryMaxElapsedTime = maxElapsed
	clSubmitPollInterval = poll
	t.Cleanup(func() {
		gerritRetryInitialInterval = origInitial
		gerritRetryMaxInterval = origMaxInterval
		gerritRetryMaxElapsedTime = origMaxElapsed
		clSubmitPollInterval = origPoll
	})
}

func TestCommitBuildsInfo_EditFileTransient404_RetriesAndSubmits(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.154"},
	}

	draftCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~12345",
		Issue:     12345,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	publishedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~12345",
		Issue:     12345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	committedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~12345",
		Issue:     12345,
		Status:    gerrit.ChangeStatusMerged,
		Committed: true,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
		Return(draftCI, nil).Once()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/mac.json", mock.AnythingOfType("string")).
		Return(errors.New("Got status 404 Not Found (404): Not found")).Twice()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/mac.json", mock.AnythingOfType("string")).
		Return(nil).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(publishedCI, nil).Once()
	gc.On("SetReview", mock.Anything, publishedCI, "", map[string]int{"Auto-Submit": 1},
		[]string{"rubber-stamper@appspot.gserviceaccount.com"}, gerrit.NotifyOption(""),
		gerrit.NotifyDetails(nil), "", 0, []*gerrit.AttentionSetInput(nil)).
		Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(committedCI, nil).Once()
	gc.On("GetCommit", mock.Anything, int64(12345), "rev2").
		Return(&gerrit.CommitInfo{Message: "Update CBB\n\nCr-Commit-Position: refs/heads/main@{#987654}\n"}, nil).Once()

	got, err := commitBuildsInfo(context.Background(), client, builds, false)

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "987654", got.CommitPosition)
	assert.Equal(t, "rev2", got.CommitHash)
	assert.Equal(t, builds, got.Builds)
	gc.AssertNotCalled(t, "Abandon", mock.Anything, mock.Anything, mock.Anything)
}

func TestCommitBuildsInfo_EditFileNoChanges_Ignored(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.154"},
	}

	draftCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~12346",
		Issue:     12346,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	publishedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~12346",
		Issue:     12346,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
		Return(draftCI, nil).Once()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/mac.json", mock.AnythingOfType("string")).
		Return(errors.New("Got status 409 Conflict (409): " + gerrit.ErrNoChanges)).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(publishedCI, nil).Once()

	got, err := commitBuildsInfo(context.Background(), client, builds, true)

	require.NoError(t, err)
	assert.Nil(t, got)
	gc.AssertNotCalled(t, "Abandon", mock.Anything, mock.Anything, mock.Anything)
	gc.AssertNotCalled(t, "SetReview", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestCommitBuildsInfo_PublishChangeEdit409NoEditExists_RetriesAndSucceeds(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "dev", Platform: "windows", Version: "137.0.7151.12"},
	}

	draftCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~22345",
		Issue:     22345,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	publishedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~22345",
		Issue:     22345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
		Return(draftCI, nil).Once()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/dev/windows.json", mock.AnythingOfType("string")).
		Return(nil).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).
		Return(errors.New("Got status 409 Conflict (409); response:\nno edit exists")).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).
		Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(publishedCI, nil).Once()

	got, err := commitBuildsInfo(context.Background(), client, builds, true)

	require.NoError(t, err)
	assert.Nil(t, got)
	gc.AssertNotCalled(t, "Abandon", mock.Anything, mock.Anything, mock.Anything)
}

func TestCommitBuildsInfo_PostPublishGetChangeWaitsForSecondPatchset(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "android", Version: "136.0.7103.154"},
	}

	draftCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~32345",
		Issue:     32345,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	staleCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~32345",
		Issue:     32345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	publishedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~32345",
		Issue:     32345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	committedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~32345",
		Issue:     32345,
		Status:    gerrit.ChangeStatusMerged,
		Committed: true,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
		Return(draftCI, nil).Once()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/android.json", mock.AnythingOfType("string")).
		Return(nil).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(staleCI, nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(publishedCI, nil).Once()
	gc.On("SetReview", mock.Anything, publishedCI, "", map[string]int{"Auto-Submit": 1},
		[]string{"rubber-stamper@appspot.gserviceaccount.com"}, gerrit.NotifyOption(""),
		gerrit.NotifyDetails(nil), "", 0, []*gerrit.AttentionSetInput(nil)).
		Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(committedCI, nil).Once()
	gc.On("GetCommit", mock.Anything, int64(32345), "rev2").
		Return(&gerrit.CommitInfo{Message: "Cr-Commit-Position: refs/heads/main@{#112233}\n"}, nil).Once()

	got, err := commitBuildsInfo(context.Background(), client, builds, false)

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "112233", got.CommitPosition)
	assert.Equal(t, "rev2", got.CommitHash)
}

func TestCommitBuildsInfo_PermanentEditError_NoRetryAndAbandonsDraft(t *testing.T) {
	testCases := []struct {
		name    string
		editErr error
	}{
		{
			name:    "400 Bad Request",
			editErr: errors.New("Got status 400 Bad Request (400): invalid path"),
		},
		{
			name:    "403 Forbidden",
			editErr: errors.New("Got status 403 Forbidden (403): permission denied"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

			gc := gerrit_mocks.NewGerritInterface(t)
			client := &gitClient{gerritClient: gc}
			builds := []BuildInfo{
				{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.154"},
			}
			draftCI := &gerrit.ChangeInfo{
				Id:        "chromium%2Fsrc~42345",
				Issue:     42345,
				Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
			}

			gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
				Return(draftCI, nil).Once()
			gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/mac.json", mock.AnythingOfType("string")).
				Return(tc.editErr).Once()
			gc.On("Abandon", mock.Anything, draftCI, mock.AnythingOfType("string")).
				Return(nil).Once()

			got, err := commitBuildsInfo(context.Background(), client, builds, false)

			require.Error(t, err)
			assert.Nil(t, got)
			assert.ErrorIs(t, err, tc.editErr)
		})
	}
}

func TestWaitForSubmitCl_ToleratesTransientErrorsAndSubmits(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.154"},
	}
	initialCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~52345",
		Issue:     52345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	committedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~52345",
		Issue:     52345,
		Status:    gerrit.ChangeStatusMerged,
		Committed: true,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("GetChange", mock.Anything, initialCI.Id).
		Return(nil, errors.New("Error retrieving /changes/...: 503 503 Service Unavailable")).Once()
	gc.On("GetChange", mock.Anything, initialCI.Id).
		Return(nil, gerrit.ErrNotFound).Once()
	gc.On("GetChange", mock.Anything, initialCI.Id).
		Return(committedCI, nil).Once()
	gc.On("GetCommit", mock.Anything, int64(52345), "rev2").
		Return(nil, errors.New("Resource not found: /changes/52345/revisions/rev2/commit")).Once()
	gc.On("GetCommit", mock.Anything, int64(52345), "rev2").
		Return(&gerrit.CommitInfo{Message: "Cr-Commit-Position: refs/heads/main@{#555666}\n"}, nil).Once()

	got, err := waitForSubmitCl(context.Background(), client, initialCI, builds)

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "555666", got.CommitPosition)
	assert.Equal(t, "rev2", got.CommitHash)
	assert.Equal(t, builds, got.Builds)
}

func TestWaitForSubmitCl_AbandonedCL_FailsImmediately(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Hour)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	initialCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~62345",
		Issue:     62345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	abandonedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~62345",
		Issue:     62345,
		Status:    gerrit.ChangeStatusAbandoned,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("GetChange", mock.Anything, initialCI.Id).Return(abandonedCI, nil).Once()

	got, err := waitForSubmitCl(context.Background(), client, initialCI, nil)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "abandoned")
}

func TestWaitForSubmitCl_ContextCanceled_ExitsPromptly(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, 10*time.Second)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	initialCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~72345",
		Issue:     72345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	gc.On("GetChange", mock.Anything, initialCI.Id).
		Run(func(args mock.Arguments) {
			cancel()
		}).
		Return(initialCI, nil).Once()

	start := time.Now()
	got, err := waitForSubmitCl(ctx, client, initialCI, nil)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Nil(t, got)
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, time.Second, "waitForSubmitCl should exit immediately on context cancellation")
}

func TestWaitForSubmitCl_ExceedsMaxConsecutiveErrors_Fails(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	initialCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~82345",
		Issue:     82345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	transientErr := errors.New("Error retrieving /changes/...: 503 503 Service Unavailable")
	gc.On("GetChange", mock.Anything, initialCI.Id).
		Return(nil, transientErr).Times(maxConsecutivePollErrors)

	got, err := waitForSubmitCl(context.Background(), client, initialCI, nil)

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, transientErr)
}

func TestCommitBuildsInfo_WaitFailureAfterSetReview_DoesNotAbandon(t *testing.T) {
	overrideGerritIntervals(t, time.Millisecond, 2*time.Millisecond, time.Second, time.Millisecond)

	gc := gerrit_mocks.NewGerritInterface(t)
	client := &gitClient{gerritClient: gc}
	builds := []BuildInfo{
		{Browser: "chrome", Channel: "stable", Platform: "mac", Version: "136.0.7103.154"},
	}

	draftCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~92345",
		Issue:     92345,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}},
	}
	publishedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~92345",
		Issue:     92345,
		Status:    gerrit.ChangeStatusNew,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}
	abandonedCI := &gerrit.ChangeInfo{
		Id:        "chromium%2Fsrc~92345",
		Issue:     92345,
		Status:    gerrit.ChangeStatusAbandoned,
		Patchsets: []*gerrit.Revision{{ID: "rev1", Number: 1}, {ID: "rev2", Number: 2}},
	}

	gc.On("CreateChange", mock.Anything, "chromium/src", "main", cbbCommitMessage, "", "").
		Return(draftCI, nil).Once()
	gc.On("EditFile", mock.Anything, draftCI, "testing/perf/cbb_ref_info/chrome/stable/mac.json", mock.AnythingOfType("string")).
		Return(nil).Once()
	gc.On("PublishChangeEdit", mock.Anything, draftCI).Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(publishedCI, nil).Once()
	gc.On("SetReview", mock.Anything, publishedCI, "", map[string]int{"Auto-Submit": 1},
		[]string{"rubber-stamper@appspot.gserviceaccount.com"}, gerrit.NotifyOption(""),
		gerrit.NotifyDetails(nil), "", 0, []*gerrit.AttentionSetInput(nil)).
		Return(nil).Once()
	gc.On("GetChange", mock.Anything, draftCI.Id).Return(abandonedCI, nil).Once()

	got, err := commitBuildsInfo(context.Background(), client, builds, false)

	require.Error(t, err)
	assert.Nil(t, got)
	gc.AssertNotCalled(t, "Abandon", mock.Anything, mock.Anything, mock.Anything)
}
