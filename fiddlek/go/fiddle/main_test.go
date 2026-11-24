// Copyright 2021 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// fiddle is the web server for fiddle.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/fiddlek/go/store/mocks"
	"go.skia.org/infra/fiddlek/go/types"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/scrap/go/scrap"
	scrapMocks "go.skia.org/infra/scrap/go/scrap/mocks"
)

const (
	code = "void draw(SkCanvas* canvas) {}"
	hash = "1234567890"
)

var (
	errMyMockError = fmt.Errorf("my mock error")
)

func TestScrapHandler_HappyPath(t *testing.T) {

	r := httptest.NewRequest("GET", "/scrap/svg/@smiley", nil)
	w := httptest.NewRecorder()

	// Mock the scrapClient.
	scrapClientMock := &scrapMocks.ScrapExchange{}
	scrapClientMock.On("Expand", testutils.AnyContext, scrap.SVG, "@smiley", scrap.CPP, mock.Anything).Run(func(args mock.Arguments) {
		_, err := args.Get(4).(io.Writer).Write([]byte(code))
		require.NoError(t, err)
	}).Return(nil)
	defer scrapClientMock.AssertExpectations(t)
	scrapClient = scrapClientMock

	// Mock the fiddle store.
	store := &mocks.Store{}
	expectedOptions := types.Options{
		Width:  256,
		Height: 256,
		Source: 1,
	}
	store.On("Put", code, expectedOptions, (*types.Result)(nil)).Return(hash, nil)
	defer store.AssertExpectations(t)
	fiddleStore = store

	// Make the request through a chi.Router so the URL paths get parsed and
	// routed correctly.
	router := chi.NewRouter()
	addHandlers(router)

	router.ServeHTTP(w, r)

	// Should redirect to the newly created fiddle.
	require.Equal(t, 307, w.Code)
	require.Equal(t, fmt.Sprintf("/c/%s", hash), w.Header().Get("Location"))
}

func TestScrapHandler_ScrapExchangeFails_ReturnsInternalServerError(t *testing.T) {

	r := httptest.NewRequest("GET", "/scrap/svg/@smiley", nil)
	w := httptest.NewRecorder()

	// Mock the scrapClient.
	scrapClientMock := &scrapMocks.ScrapExchange{}
	scrapClientMock.On("Expand", testutils.AnyContext, scrap.SVG, "@smiley", scrap.CPP, mock.Anything).Return(errMyMockError)
	defer scrapClientMock.AssertExpectations(t)
	scrapClient = scrapClientMock

	// Make the request through a chi.Router so the URL paths get parsed and
	// routed correctly.
	router := chi.NewRouter()
	addHandlers(router)

	router.ServeHTTP(w, r)

	require.Equal(t, 500, w.Code)
}

func TestScrapHandler_FiddleStorePutFails_ReturnsInternalServerError(t *testing.T) {

	r := httptest.NewRequest("GET", "/scrap/svg/@smiley", nil)
	w := httptest.NewRecorder()

	// Mock the scrapClient.
	scrapClientMock := &scrapMocks.ScrapExchange{}
	scrapClientMock.On("Expand", testutils.AnyContext, scrap.SVG, "@smiley", scrap.CPP, mock.Anything).Run(func(args mock.Arguments) {
		_, err := args[4].(io.Writer).Write([]byte(code))
		require.NoError(t, err)
	}).Return(nil)
	defer scrapClientMock.AssertExpectations(t)
	scrapClient = scrapClientMock

	// Mock the fiddle store.
	store := &mocks.Store{}
	expectedOptions := types.Options{
		Width:  256,
		Height: 256,
		Source: 1,
	}
	store.On("Put", code, expectedOptions, (*types.Result)(nil)).Return("", errMyMockError)
	defer store.AssertExpectations(t)
	fiddleStore = store

	// Make the request through a chi.Router so the URL paths get parsed and
	// routed correctly.
	router := chi.NewRouter()
	addHandlers(router)

	router.ServeHTTP(w, r)

	require.Equal(t, 500, w.Code)
}

func TestScrapHandler_WithInvalidType_ReturnsBadRequest(t *testing.T) {

	r := httptest.NewRequest("GET", "/scrap/NotAType/@smiley", nil)
	w := httptest.NewRecorder()

	// Make the request through a chi.Router so the URL paths get parsed and
	// routed correctly.
	router := chi.NewRouter()
	addHandlers(router)

	router.ServeHTTP(w, r)

	require.Equal(t, 404, w.Code)
}

func TestRunHandler_RateLimited_Returns429WithoutCallingRunImpl(t *testing.T) {
	origLimiter := runLimiter
	origStore := fiddleStore
	t.Cleanup(func() {
		runLimiter = origLimiter
		fiddleStore = origStore
	})
	runLimiter = newIPRateLimiter(0.5, 2, 100)

	reqBody := types.FiddleContext{
		Code: code,
		Fast: true,
		Options: types.Options{
			Width:  256,
			Height: 256,
		},
	}
	fiddleHash, err := reqBody.Options.ComputeHash(reqBody.Code)
	require.NoError(t, err)
	payload, err := json.Marshal(reqBody)
	require.NoError(t, err)

	// Expecting exactly 3 GetCode calls proves rate-limited requests never reach runImpl.
	storeMock := &mocks.Store{}
	storeMock.On("GetCode", fiddleHash).Return(code, &reqBody.Options, nil).Times(3)
	defer storeMock.AssertExpectations(t)
	fiddleStore = storeMock

	router := chi.NewRouter()
	addHandlers(router)

	doPost := func(xff string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/_/run", bytes.NewReader(payload))
		r.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	// OPTIONS preflight should not consume rate limit tokens.
	optReq := httptest.NewRequest(http.MethodOptions, "/_/run", nil)
	optReq.Header.Set("X-Forwarded-For", "66.249.83.10, 34.110.212.89")
	optW := httptest.NewRecorder()
	runHandler(optW, optReq)
	require.Equal(t, http.StatusOK, optW.Code)

	// First two requests from client IP succeed (burst = 2).
	require.Equal(t, http.StatusOK, doPost("66.249.83.10, 34.110.212.89").Code)
	require.Equal(t, http.StatusOK, doPost("66.249.83.10, 34.110.212.89").Code)

	// Third immediate request from same IP returns 429 before runImpl.
	beforeRateLimited := runRateLimited.Get()
	w := doPost("66.249.83.10, 34.110.212.89")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Contains(t, w.Body.String(), "Too many requests.")
	assert.Equal(t, "2", w.Header().Get("Retry-After"))
	assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, beforeRateLimited+1, runRateLimited.Get())

	// Spoofing a random left-hand XFF entry does not bypass the rate limit.
	w = doPost("9.9.9.9, 66.249.83.10, 34.110.212.89")
	require.Equal(t, http.StatusTooManyRequests, w.Code)

	// A different client IP is unaffected.
	require.Equal(t, http.StatusOK, doPost("198.51.100.7, 34.110.212.89").Code)
}
