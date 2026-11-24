// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/fiddlek/go/types"
)

func TestRetryAfterDuration(t *testing.T) {
	assert.Equal(t, 2*time.Second, retryAfterDuration(&http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"2"}},
	}))
	assert.Equal(t, maxRetryAfter, retryAfterDuration(&http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"999"}},
	}))
	assert.Equal(t, time.Duration(0), retryAfterDuration(&http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"Retry-After": []string{"2"}},
	}))
	assert.Equal(t, time.Duration(0), retryAfterDuration(&http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"invalid"}},
	}))
}

func TestDo_RetriesAfter429RetryAfter(t *testing.T) {
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Too many requests.", http.StatusTooManyRequests)
			return
		}
		_, err := fmt.Fprintln(w, `{"fiddleHash": "abc123"}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	res, ok := Do([]byte(`{}`), false, ts.URL, func(*types.RunResults) bool { return true })
	require.True(t, ok)
	require.NotNil(t, res)
	assert.Equal(t, "abc123", res.FiddleHash)
	assert.Equal(t, int32(2), attempts.Load())
}
