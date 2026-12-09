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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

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
