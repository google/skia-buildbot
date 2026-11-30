// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package gerrit_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/httputils"
)

func TestCreateAndEditChange_SkipsDeleteWhenSetCommitMessageFails(t *testing.T) {
	ctx := context.Background()
	ci := &gerrit.ChangeInfo{
		Id:       "chromium%2Fsrc~12345",
		Issue:    12345,
		ChangeId: "I1234567890abcdef1234567890abcdef12345678",
	}
	g := mocks.NewGerritInterface(t)
	setErr := errors.New("404 Not found: chromium/src~12345")
	g.On("CreateChange", ctx, "chromium/src", "main", "Subject", "abc123", "").Return(ci, nil).Once()
	g.On("SetCommitMessage", ctx, ci, mock.AnythingOfType("string")).Return(setErr).Once()

	gotCI, err := gerrit.CreateAndEditChange(ctx, g, "chromium/src", "main", "Subject\n\nBody", "abc123", "", func(ctx context.Context, g gerrit.GerritInterface, ci *gerrit.ChangeInfo) error {
		t.Fatal("callback should not be invoked when SetCommitMessage fails")
		return nil
	})
	require.Equal(t, ci, gotCI)
	require.ErrorIs(t, err, setErr)
	g.AssertNotCalled(t, "DeleteChangeEdit", mock.Anything, mock.Anything)
}

func TestCreateAndEditChange_DeletesEditWhenCallbackFailsAfterSetCommitMessage(t *testing.T) {
	ctx := context.Background()
	ci := &gerrit.ChangeInfo{
		Id:       "chromium%2Fsrc~12345",
		Issue:    12345,
		ChangeId: "I1234567890abcdef1234567890abcdef12345678",
	}
	g := mocks.NewGerritInterface(t)
	editErr := errors.New("edit failed")
	g.On("CreateChange", ctx, "chromium/src", "main", "Subject", "abc123", "").Return(ci, nil).Once()
	g.On("SetCommitMessage", ctx, ci, mock.AnythingOfType("string")).Return(nil).Once()
	g.On("EditFile", ctx, ci, "DEPS", "content").Return(editErr).Once()
	g.On("DeleteChangeEdit", ctx, ci).Return(nil).Once()

	gotCI, err := gerrit.CreateAndEditChange(ctx, g, "chromium/src", "main", "Subject\n\nBody", "abc123", "", func(ctx context.Context, g gerrit.GerritInterface, ci *gerrit.ChangeInfo) error {
		return g.EditFile(ctx, ci, "DEPS", "content")
	})
	require.Equal(t, ci, gotCI)
	require.ErrorIs(t, err, editErr)
}

func TestCreateAndEditChange_RetriesDeleteChangeEditEventualConsistency404(t *testing.T) {
	var deleteCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/a/changes/":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, err := fmt.Fprintln(w, `)]}'
{
  "id": "chromium%2Fsrc~12345",
  "project": "chromium/src",
  "branch": "main",
  "change_id": "I1234567890abcdef1234567890abcdef12345678",
  "subject": "Subject",
  "status": "NEW",
  "_number": 12345
}`)
			assert.NoError(t, err)
		case r.Method == http.MethodPut && r.URL.EscapedPath() == "/a/changes/chromium%2Fsrc~12345/edit:message":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.EscapedPath() == "/a/changes/chromium%2Fsrc~12345/edit":
			if deleteCalls.Add(1) == 1 {
				http.Error(w, "Not found: chromium/src~12345", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			assert.Failf(t, "unexpected request", "%s %s", r.Method, r.URL.EscapedPath())
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()

	client := httputils.DefaultClientConfig().With2xxOnly().WithRetryStatusCodes(gerrit.TransientStatusCodes...).Client()
	api, err := gerrit.NewGerritWithConfig(gerrit.ConfigChromium, ts.URL, client)
	require.NoError(t, err)

	origErr := errors.New("subsequent edit failed")
	ci, err := gerrit.CreateAndEditChange(context.Background(), api, "chromium/src", "main", "Subject\n\nBody", "abc123", "", func(ctx context.Context, g gerrit.GerritInterface, ci *gerrit.ChangeInfo) error {
		return origErr
	})
	require.NotNil(t, ci)
	require.ErrorIs(t, err, origErr)
	require.NotContains(t, err.Error(), "failed to delete edit")
	require.Equal(t, int32(2), deleteCalls.Load())
}
