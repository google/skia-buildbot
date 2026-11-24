// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"golang.org/x/time/rate"
)

const (
	defaultRunRateLimitQPS   = 0.5
	defaultRunRateLimitBurst = 5
	// GCLB appends "<client-ip>, <lb-ip>" to X-Forwarded-For (skfe Envoy does not append).
	trustedProxyHops   = 2
	maxRunRateLimiters = 10000
)

// ipRateLimiter enforces a per-IP token-bucket rate limit backed by an LRU cache.
type ipRateLimiter struct {
	qps   rate.Limit
	burst int
	now   func() time.Time

	mu       sync.Mutex
	limiters *lru.Cache
}

func newIPRateLimiter(qps float64, burst, maxEntries int) *ipRateLimiter {
	if qps > 0 && burst < 1 {
		burst = 1
	}
	if maxEntries < 1 {
		maxEntries = maxRunRateLimiters
	}
	cache, err := lru.New(maxEntries)
	if err != nil {
		// lru.New only returns an error for size <= 0.
		panic(err)
	}
	return &ipRateLimiter{
		qps:      rate.Limit(qps),
		burst:    burst,
		now:      time.Now,
		limiters: cache,
	}
}

func (l *ipRateLimiter) allow(ip string) bool {
	if l.qps <= 0 {
		return true
	}
	now := l.now()
	l.mu.Lock()
	var lim *rate.Limiter
	if v, ok := l.limiters.Get(ip); ok {
		lim = v.(*rate.Limiter)
	} else {
		lim = rate.NewLimiter(l.qps, l.burst)
		l.limiters.Add(ip, lim)
	}
	l.mu.Unlock()
	return lim.AllowN(now, 1)
}

func (l *ipRateLimiter) retryAfterSeconds() int {
	if l.qps <= 0 {
		return 1
	}
	secs := int(math.Ceil(1.0 / float64(l.qps)))
	if secs < 1 {
		return 1
	}
	return secs
}

func parseIP(s string) string {
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// clientIP extracts the client IP appended by GCLB from the right end of
// X-Forwarded-For (ignoring client-controlled left-hand entries), falling back
// to RemoteAddr when X-Forwarded-For has fewer than trustedProxyHops entries.
func clientIP(r *http.Request) string {
	var entries []string
	for _, hdr := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(hdr, ",") {
			if s := strings.TrimSpace(part); s != "" {
				entries = append(entries, s)
			}
		}
	}
	if len(entries) >= trustedProxyHops {
		if ip := parseIP(entries[len(entries)-trustedProxyHops]); ip != "" {
			return ip
		}
	}
	if ip := parseIP(r.RemoteAddr); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
