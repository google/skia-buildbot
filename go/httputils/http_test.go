// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package httputils

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/mockhttpclient"
	"golang.org/x/oauth2"
)

func TestResponse2xxOnly(t *testing.T) {

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, err := strconv.Atoi(r.URL.Query().Get("code"))
		require.NoError(t, err)
		w.WriteHeader(code)
	}))
	defer s.Close()
	test := func(c *http.Client, code int, expectError bool) {
		resp, err := c.Get(s.URL + "/get?code=" + strconv.Itoa(code))
		if expectError {
			require.Error(t, err)
			var statusErr *HTTPStatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, code, statusErr.StatusCode)
		} else {
			require.NoError(t, err)
			require.Equal(t, code, resp.StatusCode)
			ReadAndClose(resp.Body)
		}
	}
	c := s.Client()
	test(c, http.StatusSwitchingProtocols, false)
	test(c, http.StatusOK, false)
	test(c, http.StatusNotModified, false)
	test(c, http.StatusNotFound, false)
	test(c, http.StatusServiceUnavailable, false)
	c = Response2xxOnly(c)
	test(c, http.StatusSwitchingProtocols, true)
	test(c, http.StatusOK, false)
	test(c, http.StatusNotModified, true)
	test(c, http.StatusNotFound, true)
	test(c, http.StatusServiceUnavailable, true)
}

var (
	mockRoundTripErr = errors.New("Can not round trip on a one-way street.")
)

type MockRoundTripper struct {
	// responseCodes gives the expected response for subsequent requests. The last response code is
	// repeated for subsequent requests. 0 means return mockRoundTripErr. You must set this field to a
	// non-empty slice before RoundTrip is called.
	responseCodes []int
}

func (t *MockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	code := t.responseCodes[0]
	if len(t.responseCodes) > 1 {
		t.responseCodes = t.responseCodes[1:]
	}
	if code == 0 {
		return nil, mockRoundTripErr
	}
	w := httptest.NewRecorder()
	w.WriteHeader(code)
	return w.Result(), nil
}

func TestBackoffTransport(t *testing.T) {
	// Use a fail-faster config so the test doesn't take so long.
	maxInterval := 600 * time.Millisecond
	config := &BackOffConfig{
		initialInterval: INITIAL_INTERVAL,
		maxInterval:     maxInterval,
		// Tests below expect at least three retries.
		maxElapsedTime:      3 * maxInterval,
		randomizationFactor: RANDOMIZATION_FACTOR,
		backOffMultiplier:   BACKOFF_MULTIPLIER,
	}
	wrapped := &MockRoundTripper{}
	bt := NewConfiguredBackOffTransport(config, wrapped)

	// test takes a slice of response codes for the server to respond with (the last being repeated)
	// and verifies that the response code from BackoffTransport is equal to the final value in codes.
	// A 0 code means the RoundTripper returns an error.
	test := func(codes []int) {
		wrapped.responseCodes = codes
		r, err := http.NewRequest("GET", "http://example.com/foo", nil)
		require.NoError(t, err)
		now := time.Now()
		resp, err := bt.RoundTrip(r)
		dur := time.Since(now)
		expected := codes[len(codes)-1]
		if expected == 0 {
			require.Equal(t, mockRoundTripErr, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, codes[len(codes)-1], resp.StatusCode)
			ReadAndClose(resp.Body)
		}
		if len(codes) > 1 {
			// There's not much we can assert other than there's a delay of at least
			// (INITIAL_INTERVAL * (1 - RANDOMIZATION_FACTOR)) after the first attempt.
			minDur := time.Duration(float64(INITIAL_INTERVAL) * (1 - RANDOMIZATION_FACTOR))
			require.Truef(t, dur >= minDur, "For codes %v, expected duration to be at least %d, but was %d", codes, minDur, dur)
		}
	}
	// No retries.
	test([]int{http.StatusOK})
	test([]int{http.StatusSwitchingProtocols})
	test([]int{http.StatusNotModified})
	test([]int{http.StatusNotFound})
	// Some retries before non-retriable status code.
	test([]int{http.StatusServiceUnavailable, http.StatusOK})
	test([]int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusNotFound})
	test([]int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadGateway, http.StatusNotModified})
	// Retries exhausted for server error.
	test([]int{http.StatusInternalServerError})
	// Retry transport error.
	test([]int{0, http.StatusOK})
	test([]int{0, 0, http.StatusOK})
	// Retries exhausted for transport error.
	test([]int{http.StatusInternalServerError, 0})
}

// RoundTripperFunc transforms a function into a RoundTripper
type RoundTripperFunc func(req *http.Request) (*http.Response, error)

func (f RoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestBackoffTransportWithContext(t *testing.T) {
	// Use a fail-faster config so the test doesn't take so long.
	maxInterval := 600 * time.Millisecond
	config := &BackOffConfig{
		initialInterval: INITIAL_INTERVAL,
		maxInterval:     maxInterval,
		// We should never reach this deadline.
		maxElapsedTime:      10 * maxInterval,
		randomizationFactor: RANDOMIZATION_FACTOR,
		backOffMultiplier:   BACKOFF_MULTIPLIER,
	}

	// Test canceling the context after the nth request. See MockRoundTripper docs for codes;
	// len(codes) > cancelAfter. Request context will be canceled during the request with index
	// cancelAfter. Asserts that the number of retries agrees with cancelAfter.
	test := func(codes []int, cancelAfter int) {
		mock := MockRoundTripper{
			responseCodes: codes,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		callCount := 0
		wrapped := func(req *http.Request) (*http.Response, error) {
			if cancelAfter == callCount {
				cancel()
			}
			callCount++
			return mock.RoundTrip(req)
		}
		bt := NewConfiguredBackOffTransport(config, RoundTripperFunc(wrapped))
		req, err := http.NewRequestWithContext(ctx, "GET", "http://example.com/foo", nil)
		require.NoError(t, err)
		resp, err := bt.RoundTrip(req)
		// We expect no calls after the context is canceled.
		require.Equal(t, cancelAfter, callCount-1)
		// We expect the result to be the result of the call when the context is canceled.
		expected := codes[cancelAfter]
		if expected == 0 {
			require.Equal(t, mockRoundTripErr, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, expected, resp.StatusCode)
			ReadAndClose(resp.Body)
		}
	}
	// No retries needed.
	test([]int{http.StatusOK}, 0)
	// Context is canceled, so no retry.
	test([]int{http.StatusServiceUnavailable}, 0)
	// Second request should never happen.
	test([]int{http.StatusServiceUnavailable, http.StatusInternalServerError}, 0)
	// Some retries before context canceled.
	test([]int{http.StatusServiceUnavailable, http.StatusOK}, 1)
	test([]int{http.StatusServiceUnavailable, http.StatusInternalServerError}, 1)
	test([]int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadGateway}, 2)

	// Transport error; context is canceled, so no retry.
	test([]int{0}, 0)
	// Transport error; some retries before context is canceled.
	test([]int{0, 0}, 1)
	test([]int{0, http.StatusOK}, 1)
	test([]int{0, http.StatusInternalServerError}, 1)
	test([]int{http.StatusInternalServerError, 0}, 1)
}

func TestForceHTTPS(t *testing.T) {
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, "Hello World!")
		require.NoError(t, err)
	})
	// Test w/o ForceHTTPS in place.
	r := httptest.NewRequest("GET", "http://example.com/foo", nil)
	r.Header.Set(SCHEME_AT_LOAD_BALANCER_HEADER, "http")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, 200, w.Result().StatusCode)
	require.Equal(t, "", w.Result().Header.Get("Location"))
	b, err := io.ReadAll(w.Result().Body)
	require.NoError(t, err)
	require.Len(t, b, 12)

	// Add in ForceHTTPS behavior.
	h = HealthzAndHTTPS(h)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, 301, w.Result().StatusCode)
	require.Equal(t, "https://example.com/foo", w.Result().Header.Get("Location"))

	// Test the healthcheck handling.
	r = httptest.NewRequest("GET", "http://example.com/", nil)
	r.Header.Set("User-Agent", "GoogleHC/1.0")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, 200, w.Result().StatusCode)
	require.Equal(t, "", w.Result().Header.Get("Location"))
	b, err = io.ReadAll(w.Result().Body)
	require.NoError(t, err)
	require.Len(t, b, 0)
}

func TestGetWithContextSunnyDay(t *testing.T) {

	content := []byte("something")
	m := mockhttpclient.NewURLMock()
	resp := mockhttpclient.MockGetDialogue(content)
	m.Mock("https://example.com/foo", resp)

	r, err := GetWithContext(context.Background(), m.Client(), "https://example.com/foo")
	require.NoError(t, err)
	msg, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, content, msg)
	require.NoError(t, r.Body.Close())
}

func TestGetWithContextCanceled(t *testing.T) {

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := GetWithContext(ctx, http.DefaultClient, "https://example.com/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "canceled")
}

func TestPostWithContextSunnyDay(t *testing.T) {

	const mimeType = "text/plain"
	const input = "something"
	output := []byte("different")
	m := mockhttpclient.NewURLMock()
	resp := mockhttpclient.MockPostDialogue(mimeType, []byte(input), output)
	m.Mock("https://example.com/foo", resp)

	r, err := PostWithContext(context.Background(), m.Client(), "https://example.com/foo", mimeType, strings.NewReader(input))
	require.NoError(t, err)
	msg, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, output, msg)
	require.NoError(t, r.Body.Close())
}

func TestPostWithContextCancelled(t *testing.T) {

	const mimeType = "text/plain"
	const input = "something"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := PostWithContext(ctx, http.DefaultClient, "https://example.com", mimeType, strings.NewReader(input))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "canceled")
}

func TestCrossOriginResourcePolicy_Success(t *testing.T) {

	w := httptest.NewRecorder()
	var h http.Handler
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h = CrossOriginResourcePolicy(h)
	r := httptest.NewRequest("GET", "/", nil)
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "cross-origin", w.Header().Get("Cross-Origin-Resource-Policy"))
}

func TestClientConfig_RefreshesTokenDuringRetries(t *testing.T) {
	run := func(t *testing.T, retryCodes []int, firstStatus int) {
		var tokenCalls atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				// expires_in=1 is within oauth2's 10s expiry delta, so the next
				// Token() call refreshes immediately without sleeping.
				_, err := io.WriteString(w, `{"access_token":"token-1","refresh_token":"refresh-token","token_type":"Bearer","expires_in":1}`)
				assert.NoError(t, err)
				return
			}
			_, err := io.WriteString(w, `{"access_token":"token-2","refresh_token":"refresh-token","token_type":"Bearer","expires_in":3600}`)
			assert.NoError(t, err)
		}))
		defer tokenServer.Close()

		var mu sync.Mutex
		var gotAuthHeaders []string
		var gotBodies []string
		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			mu.Lock()
			gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
			gotBodies = append(gotBodies, string(body))
			attempt := len(gotAuthHeaders)
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(firstStatus)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer apiServer.Close()

		oauthCfg := &oauth2.Config{
			Endpoint: oauth2.Endpoint{
				TokenURL: tokenServer.URL,
			},
		}
		ts := oauthCfg.TokenSource(context.Background(), &oauth2.Token{
			RefreshToken: "refresh-token",
			Expiry:       time.Now().Add(-time.Hour),
		})

		cfg := DefaultClientConfig().WithTokenSource(ts).With2xxOnly()
		cfg.Retries = &BackOffConfig{
			initialInterval:     10 * time.Millisecond,
			maxInterval:         20 * time.Millisecond,
			maxElapsedTime:      2 * time.Second,
			randomizationFactor: 0,
			backOffMultiplier:   1.5,
		}
		if len(retryCodes) > 0 {
			cfg = cfg.WithRetryStatusCodes(retryCodes...)
		}
		client := cfg.Client()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, apiServer.URL+"/test", strings.NewReader("payload"))
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		require.Equal(t, int32(2), tokenCalls.Load())
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"Bearer token-1", "Bearer token-2"}, gotAuthHeaders)
		require.Equal(t, []string{"payload", "payload"}, gotBodies)
		require.Empty(t, req.Header.Get("Authorization"))
	}

	t.Run("5xx retry refreshes token", func(t *testing.T) {
		run(t, nil, http.StatusServiceUnavailable)
	})
	t.Run("401 retry with WithRetryStatusCodes refreshes token", func(t *testing.T) {
		run(t, []int{http.StatusUnauthorized}, http.StatusUnauthorized)
	})
}

func TestClientConfig_TokenFetchErrorRetryBehavior(t *testing.T) {
	t.Run("permanent 4xx RetrieveError is not retried", func(t *testing.T) {
		var tokenCalls atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, err := io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been revoked"}`)
			assert.NoError(t, err)
		}))
		defer tokenServer.Close()

		var apiCalls atomic.Int32
		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer apiServer.Close()

		oauthCfg := &oauth2.Config{
			Endpoint: oauth2.Endpoint{
				TokenURL:  tokenServer.URL,
				AuthStyle: oauth2.AuthStyleInParams,
			},
		}
		ts := oauthCfg.TokenSource(context.Background(), &oauth2.Token{
			RefreshToken: "revoked-refresh-token",
			Expiry:       time.Now().Add(-time.Hour),
		})

		cfg := DefaultClientConfig().WithTokenSource(ts).With2xxOnly()
		cfg.Retries = &BackOffConfig{
			initialInterval:     10 * time.Millisecond,
			maxInterval:         20 * time.Millisecond,
			maxElapsedTime:      2 * time.Second,
			randomizationFactor: 0,
			backOffMultiplier:   1.5,
		}
		client := cfg.WithRetryStatusCodes(http.StatusBadRequest).Client()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiServer.URL+"/test", nil)
		require.NoError(t, err)
		_, err = client.Do(req)
		require.Error(t, err)
		var retrieveErr *oauth2.RetrieveError
		require.ErrorAs(t, err, &retrieveErr)
		require.Equal(t, "invalid_grant", retrieveErr.ErrorCode)
		require.Equal(t, int32(1), tokenCalls.Load())
		require.Equal(t, int32(0), apiCalls.Load())
	})

	t.Run("transient 5xx RetrieveError is retried", func(t *testing.T) {
		var tokenCalls atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tokenCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, err := io.WriteString(w, `{"access_token":"recovered-token","refresh_token":"refresh-token","token_type":"Bearer","expires_in":3600}`)
			assert.NoError(t, err)
		}))
		defer tokenServer.Close()

		var mu sync.Mutex
		var gotAuth string
		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer apiServer.Close()

		oauthCfg := &oauth2.Config{
			Endpoint: oauth2.Endpoint{
				TokenURL:  tokenServer.URL,
				AuthStyle: oauth2.AuthStyleInParams,
			},
		}
		ts := oauthCfg.TokenSource(context.Background(), &oauth2.Token{
			RefreshToken: "refresh-token",
			Expiry:       time.Now().Add(-time.Hour),
		})

		cfg := DefaultClientConfig().WithTokenSource(ts).With2xxOnly()
		cfg.Retries = &BackOffConfig{
			initialInterval:     10 * time.Millisecond,
			maxInterval:         20 * time.Millisecond,
			maxElapsedTime:      2 * time.Second,
			randomizationFactor: 0,
			backOffMultiplier:   1.5,
		}
		client := cfg.Client()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, apiServer.URL+"/test", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, int32(2), tokenCalls.Load())
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, "Bearer recovered-token", gotAuth)
	})
}

func TestBackOffTransport_BodyClosingAndNoBodySentinel(t *testing.T) {
	cfg := &BackOffConfig{
		initialInterval:     10 * time.Millisecond,
		maxInterval:         20 * time.Millisecond,
		maxElapsedTime:      500 * time.Millisecond,
		randomizationFactor: 0,
		backOffMultiplier:   1.5,
	}

	t.Run("closes original request body", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "body")
		require.NoError(t, err)
		_, err = f.WriteString("hello")
		require.NoError(t, err)
		_, err = f.Seek(0, io.SeekStart)
		require.NoError(t, err)

		var gotBodies []string
		attempts := 0
		bt := NewConfiguredBackOffTransport(cfg, RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			b, readErr := io.ReadAll(req.Body)
			require.NoError(t, readErr)
			gotBodies = append(gotBodies, string(b))
			attempts++
			w := httptest.NewRecorder()
			if attempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			return w.Result(), nil
		}))

		req, err := http.NewRequest(http.MethodPost, "http://example.com/upload", f)
		require.NoError(t, err)
		resp, err := bt.RoundTrip(req)
		require.NoError(t, err)
		ReadAndClose(resp.Body)
		require.Equal(t, []string{"hello", "hello"}, gotBodies)

		// Verify the original file body was closed by BackOffTransport.
		buf := make([]byte, 1)
		_, err = f.Read(buf)
		require.ErrorIs(t, err, os.ErrClosed)
	})

	t.Run("preserves http.NoBody sentinel", func(t *testing.T) {
		var sawNoBody bool
		bt := NewConfiguredBackOffTransport(cfg, RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			sawNoBody = req.Body == http.NoBody
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusOK)
			return w.Result(), nil
		}))

		req, err := http.NewRequest(http.MethodPost, "http://example.com/empty", http.NoBody)
		require.NoError(t, err)
		resp, err := bt.RoundTrip(req)
		require.NoError(t, err)
		ReadAndClose(resp.Body)
		require.True(t, sawNoBody)
	})
}

func TestBackOffTransport_RetryStatusCodes(t *testing.T) {
	fastRetries := func() *BackOffConfig {
		return &BackOffConfig{
			initialInterval:     time.Millisecond,
			maxInterval:         5 * time.Millisecond,
			maxElapsedTime:      200 * time.Millisecond,
			randomizationFactor: 0,
			backOffMultiplier:   1.5,
		}
	}

	t.Run("retries configured 4xx codes and 5xx codes", func(t *testing.T) {
		responses := []int{
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusTooManyRequests,
			http.StatusServiceUnavailable,
			http.StatusOK,
		}
		var mu sync.Mutex
		var bodies []string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			mu.Lock()
			idx := len(bodies)
			bodies = append(bodies, string(b))
			mu.Unlock()
			w.WriteHeader(responses[idx])
		}))
		defer s.Close()

		cfg := DefaultClientConfig()
		cfg.Retries = fastRetries()
		client := cfg.WithRetryStatusCodes(http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests).Client()

		resp, err := client.Post(s.URL, "application/json", strings.NewReader(`{"hello":"world"}`))
		require.NoError(t, err)
		defer ReadAndClose(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{
			`{"hello":"world"}`,
			`{"hello":"world"}`,
			`{"hello":"world"}`,
			`{"hello":"world"}`,
			`{"hello":"world"}`,
			`{"hello":"world"}`,
		}, bodies)
	})

	t.Run("does not retry unconfigured 4xx codes like 409 or 400", func(t *testing.T) {
		for _, status := range []int{http.StatusConflict, http.StatusBadRequest} {
			var mu sync.Mutex
			attempts := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempts++
				mu.Unlock()
				w.WriteHeader(status)
			}))

			cfg := DefaultClientConfig()
			cfg.Retries = fastRetries()
			client := cfg.WithRetryStatusCodes(http.StatusNotFound, http.StatusTooManyRequests).Client()

			resp, err := client.Post(s.URL, "application/json", strings.NewReader(`{}`))
			s.Close()
			require.NoError(t, err)
			ReadAndClose(resp.Body)
			require.Equal(t, status, resp.StatusCode)
			mu.Lock()
			require.Equal(t, 1, attempts)
			mu.Unlock()
		}
	})

	t.Run("WithRetryStatusCodes does not mutate base config and supports chaining", func(t *testing.T) {
		baseCfg := DefaultClientConfig()
		baseCfg.Retries = fastRetries()
		chainedCfg := baseCfg.WithRetryStatusCodes(http.StatusNotFound).WithRetryStatusCodes(http.StatusTooManyRequests)
		require.Empty(t, baseCfg.Retries.retryStatusCodes)
		require.True(t, chainedCfg.Retries.retryStatusCodes[http.StatusNotFound])
		require.True(t, chainedCfg.Retries.retryStatusCodes[http.StatusTooManyRequests])

		responses := []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusOK}
		var mu sync.Mutex
		attempts := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			idx := attempts
			attempts++
			mu.Unlock()
			w.WriteHeader(responses[idx])
		}))
		defer s.Close()

		resp, err := chainedCfg.Client().Get(s.URL)
		require.NoError(t, err)
		ReadAndClose(resp.Body)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		mu.Lock()
		require.Equal(t, 3, attempts)
		mu.Unlock()
	})
}

func TestClientConfig_WithRequestTimeout(t *testing.T) {
	cfg := DefaultClientConfig().WithRequestTimeout(15 * time.Second)
	require.Equal(t, 15*time.Second, cfg.RequestTimeout)
	require.Equal(t, 15*time.Second, cfg.Client().Timeout)
}

func TestClientConfig_ResponseHeaderTimeout(t *testing.T) {
	t.Run("times out when headers stall", func(t *testing.T) {
		release := make(chan struct{})
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			s.Close()
		}()

		cfg := DefaultClientConfig().WithoutRetries().WithResponseHeaderTimeout(50 * time.Millisecond)
		cfg.RequestTimeout = 0
		cfg.Metrics = false
		client := cfg.Client()

		_, err := client.Get(s.URL)
		require.Error(t, err)
		require.Contains(t, err.Error(), "timeout awaiting response headers")
	})

	t.Run("allows slow body read after headers arrive", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte("done"))
		}))
		defer s.Close()

		cfg := DefaultClientConfig().WithoutRetries().WithResponseHeaderTimeout(50 * time.Millisecond)
		cfg.RequestTimeout = 0
		cfg.Metrics = false
		client := cfg.Client()

		resp, err := client.Get(s.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, "done", string(body))
	})
}
