// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientIP(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		xff        []string
		want       string
	}{
		{
			name:       "GCLB client and LB pair uses client IP",
			remoteAddr: "10.0.0.1:1234",
			xff:        []string{"66.249.83.10, 34.110.212.89"},
			want:       "66.249.83.10",
		},
		{
			name:       "ignores spoofed left-hand XFF prefix",
			remoteAddr: "10.0.0.1:1234",
			xff:        []string{"1.2.3.4, 66.249.83.10, 34.110.212.89"},
			want:       "66.249.83.10",
		},
		{
			name:       "joins multiple XFF headers before indexing from right",
			remoteAddr: "10.0.0.1:1234",
			xff:        []string{"1.2.3.4", "66.249.83.10, 34.110.212.89"},
			want:       "66.249.83.10",
		},
		{
			name:       "canonicalizes IPv6 from trusted slot",
			remoteAddr: "10.0.0.1:1234",
			xff:        []string{"1.2.3.4, 2001:0db8::0001, 2600:1901:0:7125::"},
			want:       "2001:db8::1",
		},
		{
			name:       "strips port from trusted XFF entry",
			remoteAddr: "10.0.0.1:1234",
			xff:        []string{"203.0.113.5:54321, 34.110.212.89"},
			want:       "203.0.113.5",
		},
		{
			name:       "falls back to RemoteAddr when fewer XFF entries than trusted hops",
			remoteAddr: "192.0.2.9:4321",
			xff:        []string{"1.2.3.4"},
			want:       "192.0.2.9",
		},
		{
			name:       "falls back to RemoteAddr when trusted XFF entry is invalid",
			remoteAddr: "192.0.2.9:4321",
			xff:        []string{"not-an-ip, 34.110.212.89"},
			want:       "192.0.2.9",
		},
		{
			name:       "falls back to RemoteAddr when XFF absent",
			remoteAddr: "192.0.2.9:4321",
			want:       "192.0.2.9",
		},
		{
			name:       "falls back to RemoteAddr without port",
			remoteAddr: "192.0.2.9",
			want:       "192.0.2.9",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/_/run", nil)
			req.RemoteAddr = tc.remoteAddr
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			assert.Equal(t, tc.want, clientIP(req))
		})
	}
}

func TestIPRateLimiter_BurstRefillAndIsolation(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	l := newIPRateLimiter(0.5, 3, 100)
	l.now = func() time.Time { return now }

	assert.Equal(t, 2, l.retryAfterSeconds())

	// IP A uses its full burst of 3.
	require.True(t, l.allow("66.249.83.10"))
	require.True(t, l.allow("66.249.83.10"))
	require.True(t, l.allow("66.249.83.10"))
	assert.False(t, l.allow("66.249.83.10"))

	// IP B has an independent bucket.
	require.True(t, l.allow("198.51.100.7"))

	// Advancing 1s is not enough for 0.5 QPS (needs 2s per token).
	now = now.Add(time.Second)
	assert.False(t, l.allow("66.249.83.10"))

	// Advancing another 1s refills 1 token.
	now = now.Add(time.Second)
	assert.True(t, l.allow("66.249.83.10"))
	assert.False(t, l.allow("66.249.83.10"))
}

func TestIPRateLimiter_DisabledWhenNonPositiveQPS(t *testing.T) {
	l := newIPRateLimiter(0, 1, 100)
	for range 20 {
		assert.True(t, l.allow("66.249.83.10"))
	}
}

func TestIPRateLimiter_LRUEviction(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	l := newIPRateLimiter(1, 1, 3)
	l.now = func() time.Time { return now }

	require.True(t, l.allow("10.0.0.1"))
	require.True(t, l.allow("10.0.0.2"))
	require.True(t, l.allow("10.0.0.3"))
	assert.Equal(t, 3, l.limiters.Len())

	// Touch 10.0.0.1 so 10.0.0.2 becomes the least-recently-used entry.
	assert.False(t, l.allow("10.0.0.1"))

	// Adding 10.0.0.4 evicts only 10.0.0.2, keeping active 10.0.0.1 and 10.0.0.3 throttled.
	require.True(t, l.allow("10.0.0.4"))
	assert.Equal(t, 3, l.limiters.Len())
	assert.True(t, l.limiters.Contains("10.0.0.1"))
	assert.False(t, l.limiters.Contains("10.0.0.2"))
	assert.True(t, l.limiters.Contains("10.0.0.3"))
	assert.True(t, l.limiters.Contains("10.0.0.4"))
	assert.False(t, l.allow("10.0.0.1"))
}
