// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	stdtesting "testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autogardener/go/db/mocks"
	autogardener_types "go.skia.org/infra/autogardener/go/types"
	"go.skia.org/infra/go/sklog/sklogimpl"
	"go.skia.org/infra/go/testutils"
)

func TestTaskSummaryHandler(t *stdtesting.T) {
	origDB := autogardenerDB
	t.Cleanup(func() {
		autogardenerDB = origDB
		sklogimpl.SetMetricsCallback(func(sklogimpl.Severity) {})
	})

	var errorLogs int
	sklogimpl.SetMetricsCallback(func(s sklogimpl.Severity) {
		if s == sklogimpl.Error {
			errorLogs++
		}
	})

	r := chi.NewRouter()
	r.HandleFunc("/json/task-summary/{taskId}", taskSummaryHandler)

	t.Run("missing summary returns 404 without logging at ERROR", func(t *stdtesting.T) {
		errorLogs = 0
		mockDB := mocks.NewAutoGardenerDB(t)
		autogardenerDB = mockDB
		mockDB.On("GetExtractedError", testutils.AnyContext, "task-missing").Return(nil, nil).Once()

		req := httptest.NewRequest(http.MethodGet, "/json/task-summary/task-missing", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusNotFound, rec.Code)
		require.Equal(t, "no task summary for task\n", rec.Body.String())
		require.Zero(t, errorLogs)
	})

	t.Run("existing summary returns 200", func(t *stdtesting.T) {
		errorLogs = 0
		mockDB := mocks.NewAutoGardenerDB(t)
		autogardenerDB = mockDB
		want := &autogardener_types.ExtractedError{
			Analysis:     "compile failure",
			ErrorMessage: "undefined reference",
		}
		mockDB.On("GetExtractedError", testutils.AnyContext, "task-found").Return(want, nil).Once()

		req := httptest.NewRequest(http.MethodGet, "/json/task-summary/task-found", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var got autogardener_types.ExtractedError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
		require.Equal(t, *want, got)
		require.Zero(t, errorLogs)
	})

	t.Run("db error returns 500 and logs at ERROR", func(t *stdtesting.T) {
		errorLogs = 0
		mockDB := mocks.NewAutoGardenerDB(t)
		autogardenerDB = mockDB
		mockDB.On("GetExtractedError", testutils.AnyContext, "task-err").Return(nil, errors.New("db error")).Once()

		req := httptest.NewRequest(http.MethodGet, "/json/task-summary/task-err", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.Equal(t, 1, errorLogs)
	})
}
