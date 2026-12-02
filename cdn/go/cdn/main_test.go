// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/sklog/sklogimpl"
	"google.golang.org/api/option"
)

type logSeverityCounter struct {
	mu     sync.Mutex
	counts map[sklogimpl.Severity]int
}

func captureLogSeverities(t *testing.T) *logSeverityCounter {
	t.Helper()
	restoreLogs := sklogimpl.SuppressLogs()
	counter := &logSeverityCounter{counts: map[sklogimpl.Severity]int{}}
	sklogimpl.SetMetricsCallback(func(s sklogimpl.Severity) {
		counter.mu.Lock()
		defer counter.mu.Unlock()
		counter.counts[s]++
	})
	t.Cleanup(func() {
		sklogimpl.SetMetricsCallback(func(sklogimpl.Severity) {})
		restoreLogs()
	})
	return counter
}

func (c *logSeverityCounter) count(s sklogimpl.Severity) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[s]
}

func setupTestGCSClient(t *testing.T, handler http.Handler) {
	t.Helper()
	gcsSrv := httptest.NewServer(handler)
	t.Cleanup(gcsSrv.Close)

	client, err := storage.NewClient(
		context.Background(),
		storage.WithJSONReads(),
		option.WithEndpoint(gcsSrv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(gcsSrv.Client()),
	)
	require.NoError(t, err)
	client.SetRetry(storage.WithMaxAttempts(1))
	t.Cleanup(func() { _ = client.Close() })

	oldClient := gcsClient
	oldBucket := *bucket
	gcsClient = client
	*bucket = "test-bucket"
	t.Cleanup(func() {
		gcsClient = oldClient
		*bucket = oldBucket
	})
}

type testObject struct {
	data            []byte
	contentType     string
	contentEncoding string
}

func newStaticGCSHandler(objects map[string]testObject) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/storage/v1/b/test-bucket/o/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, prefix)
		obj, ok := objects[name]
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"No such object"}}`))
			return
		}

		contentType := obj.contentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}

		if r.URL.Query().Get("alt") != "media" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"bucket":          "test-bucket",
				"name":            name,
				"size":            strconv.Itoa(len(obj.data)),
				"contentType":     contentType,
				"contentEncoding": obj.contentEncoding,
			})
			return
		}

		w.Header().Set("Content-Type", contentType)
		if obj.contentEncoding != "" {
			w.Header().Set("Content-Encoding", obj.contentEncoding)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.data)
	})
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(data)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func TestStorageHandler_GetHeadAndNotFound(t *testing.T) {
	payload := []byte("0123456789abcdef")
	plainText := []byte("hello decompressed world")
	gzippedText := gzipBytes(t, plainText)

	setupTestGCSClient(t, newStaticGCSHandler(map[string]testObject{
		"bazel/test.zip": {
			data:        payload,
			contentType: "application/octet-stream",
		},
		"misc/data.json": {
			data:            gzippedText,
			contentType:     "application/json",
			contentEncoding: "gzip",
		},
	}))
	logs := captureLogSeverities(t)

	t.Run("full GET", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/bazel/test.zip", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "application/octet-stream", rr.Header().Get("Content-Type"))
		assert.Empty(t, rr.Header().Get("Content-Encoding"))
		assert.Equal(t, strconv.Itoa(len(payload)), rr.Header().Get("Content-Length"))
		assert.Equal(t, payload, rr.Body.Bytes())
	})

	t.Run("HEAD", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/bazel/test.zip", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "application/octet-stream", rr.Header().Get("Content-Type"))
		assert.Empty(t, rr.Header().Get("Content-Encoding"))
		assert.Equal(t, strconv.Itoa(len(payload)), rr.Header().Get("Content-Length"))
		assert.Empty(t, rr.Body.Bytes())
	})

	t.Run("GET decompressed gzip object omits Content-Encoding and Content-Length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/misc/data.json", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		assert.Empty(t, rr.Header().Get("Content-Encoding"))
		assert.Empty(t, rr.Header().Get("Content-Length"))
		assert.Equal(t, plainText, rr.Body.Bytes())
	})

	t.Run("HEAD gzip object omits Content-Encoding and Content-Length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/misc/data.json", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
		assert.Empty(t, rr.Header().Get("Content-Encoding"))
		assert.Empty(t, rr.Header().Get("Content-Length"))
		assert.Empty(t, rr.Body.Bytes())
	})

	t.Run("GET object not found", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/bazel/missing.zip", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusNotFound, rr.Code)
	})

	t.Run("HEAD object not found", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/bazel/missing.zip", nil)
		rr := httptest.NewRecorder()
		storageHandler(rr, req)

		assert.Equal(t, http.StatusNotFound, rr.Code)
	})

	assert.Equal(t, 0, logs.count(sklogimpl.Error))
	assert.Equal(t, 0, logs.count(sklogimpl.Warning))
}

func TestStorageHandler_ClientDisconnectBeforeStream_LogsWarningNotError(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			started := make(chan struct{})
			setupTestGCSClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
			}))
			logs := captureLogSeverities(t)

			ctx, cancel := context.WithCancel(context.Background())
			req := httptest.NewRequest(method, "/bazel/slow.zip", nil).WithContext(ctx)
			rr := httptest.NewRecorder()

			done := make(chan struct{})
			go func() {
				defer close(done)
				storageHandler(rr, req)
			}()

			<-started
			cancel()
			<-done

			assert.Equal(t, 0, logs.count(sklogimpl.Error))
			assert.Equal(t, 1, logs.count(sklogimpl.Warning))
		})
	}
}

func TestStorageHandler_ClientDisconnectMidStream_LogsWarningNotError(t *testing.T) {
	// Stream enough data to exceed kernel TCP buffers so the server encounters a
	// real write error (ECONNRESET / EPIPE) when the client aborts with TCP RST.
	const totalSize = 32 * 1024 * 1024
	chunk := bytes.Repeat([]byte("a"), 64*1024)

	setupTestGCSClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(totalSize))
		w.WriteHeader(http.StatusOK)
		for written := 0; written < totalSize; written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	logs := captureLogSeverities(t)

	handlerDone := make(chan struct{})
	cdnSrv := httptest.NewServer(httputils.LoggingRequestResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		storageHandler(w, r)
	})))
	t.Cleanup(cdnSrv.Close)

	conn, err := net.DialTimeout("tcp", cdnSrv.Listener.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	tcpConn, ok := conn.(*net.TCPConn)
	require.True(t, ok)

	_, err = fmt.Fprintf(conn, "GET /bazel/large.zip HTTP/1.1\r\nHost: cdn.skia.org\r\n\r\n")
	require.NoError(t, err)

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, strconv.Itoa(totalSize), resp.Header.Get("Content-Length"))

	// Read a small prefix, then force an immediate TCP RST.
	buf := make([]byte, 4096)
	_, err = io.ReadFull(resp.Body, buf)
	require.NoError(t, err)
	require.NoError(t, tcpConn.SetLinger(0))
	require.NoError(t, conn.Close())

	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for storageHandler to finish after client disconnect")
	}

	assert.Equal(t, 0, logs.count(sklogimpl.Error), "client disconnect should not log ERROR")
	assert.Equal(t, 1, logs.count(sklogimpl.Warning), "client disconnect should log WARNING")
}

func TestStorageHandler_GCSReadErrorMidStream_LogsError(t *testing.T) {
	setupTestGCSClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		require.True(t, ok)
		conn, bufw, err := hj.Hijack()
		require.NoError(t, err)
		_, _ = bufw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100000\r\n\r\npartial-data")
		_ = bufw.Flush()
		_ = conn.Close()
	}))
	logs := captureLogSeverities(t)

	req := httptest.NewRequest(http.MethodGet, "/bazel/corrupt.zip", nil)
	rr := httptest.NewRecorder()
	storageHandler(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, logs.count(sklogimpl.Error), "GCS read error should log ERROR")
	assert.Equal(t, 0, logs.count(sklogimpl.Warning))
}

func TestStorageHandler_GCSOpenError_LogsErrorAndReturns500(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			setupTestGCSClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"backend failure"}}`))
			}))
			logs := captureLogSeverities(t)

			req := httptest.NewRequest(method, "/bazel/broken.zip", nil)
			rr := httptest.NewRecorder()
			storageHandler(rr, req)

			assert.Equal(t, http.StatusInternalServerError, rr.Code)
			assert.Equal(t, 1, logs.count(sklogimpl.Error))
			assert.Equal(t, 0, logs.count(sklogimpl.Warning))
		})
	}
}
