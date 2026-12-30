// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package gcs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.chromium.org/luci/lucictx"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

type uploadedObject struct {
	data             []byte
	metaContentType  string
	mediaContentType string
	contentEncoding  string
}

type testUploadServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string]uploadedObject
}

func newTestUploadServer(t *testing.T, customHandler func(w http.ResponseWriter, r *http.Request) bool) *testUploadServer {
	t.Helper()
	ts := &testUploadServer{
		objects: map[string]uploadedObject{},
	}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if customHandler != nil && customHandler(w, r) {
			return
		}
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/related" {
			http.Error(w, "expected multipart/related upload", http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])

		metaPart, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta struct {
			Name            string `json:"name"`
			ContentType     string `json:"contentType"`
			ContentEncoding string `json:"contentEncoding"`
		}
		if err := json.NewDecoder(metaPart).Decode(&meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mediaPart, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(mediaPart)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		ts.mu.Lock()
		ts.objects[meta.Name] = uploadedObject{
			data:             data,
			metaContentType:  meta.ContentType,
			mediaContentType: mediaPart.Header.Get("Content-Type"),
			contentEncoding:  meta.ContentEncoding,
		}
		ts.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"bucket": "test-bucket",
			"name":   meta.Name,
		})
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *testUploadServer) newStorageClient(t *testing.T, timeout time.Duration) *storage.Client {
	t.Helper()
	hc := ts.srv.Client()
	hc.Timeout = timeout
	client, err := storage.NewClient(
		t.Context(),
		option.WithEndpoint(ts.srv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(hc),
	)
	require.NoError(t, err)
	client.SetRetry(storage.WithPolicy(storage.RetryAlways))
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func (ts *testUploadServer) get(name string) (uploadedObject, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	obj, ok := ts.objects[name]
	return obj, ok
}

func TestParseGCSURL(t *testing.T) {
	tests := []struct {
		raw        string
		wantBucket string
		wantPrefix string
		wantIsDir  bool
		wantErr    bool
	}{
		{"gs://skia-infra-gm", "skia-infra-gm", "", true, false},
		{"gs://skia-infra-gm/", "skia-infra-gm", "", true, false},
		{"gs://skia-infra-gm/dm-json-v1/dm.json", "skia-infra-gm", "dm-json-v1/dm.json", false, false},
		{"gs://skia-infra-gm/dm-images-v1/", "skia-infra-gm", "dm-images-v1", true, false},
		{"https://storage.googleapis.com/bucket/obj", "", "", false, true},
		{"gs:///obj", "", "", false, true},
	}
	for _, tc := range tests {
		bucket, prefix, isDir, err := parseGCSURL(tc.raw)
		if tc.wantErr {
			require.Error(t, err, tc.raw)
			continue
		}
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.wantBucket, bucket, tc.raw)
		assert.Equal(t, tc.wantPrefix, prefix, tc.raw)
		assert.Equal(t, tc.wantIsDir, isDir, tc.raw)
	}
}

func TestUseLUCIAuth(t *testing.T) {
	t.Run("no local_auth section", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		ctx := lucictx.SetLocalAuth(t.Context(), nil)
		assert.False(t, useLUCIAuth(ctx))
	})

	t.Run("empty default_account_id", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		ctx := lucictx.SetLocalAuth(t.Context(), &lucictx.LocalAuth{})
		assert.False(t, useLUCIAuth(ctx))
	})

	t.Run("valid default_account_id", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		ctx := lucictx.SetLocalAuth(t.Context(), &lucictx.LocalAuth{DefaultAccountId: "task"})
		assert.True(t, useLUCIAuth(ctx))
	})

	t.Run("GOOGLE_APPLICATION_CREDENTIALS overrides LUCI_CONTEXT", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/tmp/creds.json")
		ctx := lucictx.SetLocalAuth(t.Context(), &lucictx.LocalAuth{DefaultAccountId: "task"})
		assert.False(t, useLUCIAuth(ctx))
	})
}

func TestNewHTTPClient(t *testing.T) {
	hc := newHTTPClient(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}))
	assert.Equal(t, attemptTimeout, hc.Timeout)
	oauthTransport, ok := hc.Transport.(*oauth2.Transport)
	require.True(t, ok)
	baseTransport, ok := oauthTransport.Base.(*http.Transport)
	require.True(t, ok)
	assert.GreaterOrEqual(t, baseTransport.MaxIdleConnsPerHost, defaultWorkers)
}

func TestChunkSizeForFile(t *testing.T) {
	tests := []struct {
		fileSize int64
		want     int
	}{
		{-1, minChunkSize},
		{0, minChunkSize},
		{1, minChunkSize},
		{minChunkSize - 1, minChunkSize},
		{minChunkSize, 2 * minChunkSize},
		{minChunkSize + 1, 2 * minChunkSize},
		{maxChunkSize - 1, maxChunkSize},
		{maxChunkSize, maxChunkSize},
		{100 * 1024 * 1024, maxChunkSize},
		{math.MaxInt64, maxChunkSize},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, chunkSizeForFile(tc.fileSize), "fileSize=%d", tc.fileSize)
	}
}

func TestResolveTargets(t *testing.T) {
	tmpDir := t.TempDir()
	singleDir := filepath.Join(tmpDir, "single")
	dupDirA := filepath.Join(tmpDir, "dup", "a")
	dupDirB := filepath.Join(tmpDir, "dup", "b")
	for _, d := range []string{singleDir, dupDirA, dupDirB} {
		require.NoError(t, os.MkdirAll(d, 0755))
	}

	dmJSON := filepath.Join(tmpDir, "dm.json")
	onePNG := filepath.Join(singleDir, "abc.png")
	bracketsFile := filepath.Join(tmpDir, "img[1].png")
	unclosedBracketFile := filepath.Join(tmpDir, "img[1.png")
	questionFile := filepath.Join(tmpDir, "img?1.png")
	require.NoError(t, os.WriteFile(dmJSON, []byte("{}"), 0644))
	require.NoError(t, os.WriteFile(onePNG, []byte("png"), 0644))
	require.NoError(t, os.WriteFile(bracketsFile, []byte("b"), 0644))
	require.NoError(t, os.WriteFile(unclosedBracketFile, []byte("u"), 0644))
	require.NoError(t, os.WriteFile(questionFile, []byte("q"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dupDirA, "same.png"), []byte("a"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dupDirB, "same.png"), []byte("b"), 0644))

	targets, err := resolveTargets(dmJSON, "dm-json-v1/dm.json", false)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: dmJSON, gcsPath: "dm-json-v1/dm.json"}}, targets)

	// Existing literal filenames containing glob metacharacters must not be treated as globs.
	targets, err = resolveTargets(bracketsFile, "exact/dest.png", false)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: bracketsFile, gcsPath: "exact/dest.png"}}, targets)

	targets, err = resolveTargets(bracketsFile, "prefix", true)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: bracketsFile, gcsPath: "prefix/img[1].png"}}, targets)

	targets, err = resolveTargets(unclosedBracketFile, "exact/dest.png", false)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: unclosedBracketFile, gcsPath: "exact/dest.png"}}, targets)

	targets, err = resolveTargets(questionFile, "exact/dest.png", false)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: questionFile, gcsPath: "exact/dest.png"}}, targets)

	if runtime.GOOS != "windows" {
		backslashFile := filepath.Join(tmpDir, `img\1.png`)
		require.NoError(t, os.WriteFile(backslashFile, []byte("bs"), 0644))
		targets, err = resolveTargets(backslashFile, "exact/dest.png", false)
		require.NoError(t, err)
		assert.Equal(t, []uploadTarget{{localPath: backslashFile, gcsPath: "exact/dest.png"}}, targets)
	}

	// A glob matching one file must still upload under the destination prefix.
	targets, err = resolveTargets(filepath.Join(singleDir, "*.png"), "dm-images-v1", false)
	require.NoError(t, err)
	assert.Equal(t, []uploadTarget{{localPath: onePNG, gcsPath: "dm-images-v1/abc.png"}}, targets)

	_, err = resolveTargets(filepath.Join(tmpDir, "*.webp"), "dm-images-v1", true)
	require.Error(t, err)

	_, err = resolveTargets(singleDir, "dm-images-v1", true)
	require.Error(t, err)

	_, err = resolveTargets(filepath.Join(tmpDir, "dup", "*", "*.png"), "dm-images-v1", false)
	require.Error(t, err)
}

func TestUploadFiles(t *testing.T) {
	tmpDir := t.TempDir()

	dmJSONPath := filepath.Join(tmpDir, "dm.json")
	dmJSONContent := []byte(`{"results":[{"digest":"abc"}]}`)
	require.NoError(t, os.WriteFile(dmJSONPath, dmJSONContent, 0644))

	unknownExtPath := filepath.Join(tmpDir, "notes.unknownext")
	unknownExtContent := []byte("plain text content")
	require.NoError(t, os.WriteFile(unknownExtPath, unknownExtContent, 0644))

	t.Run("gzip single file sets ContentType and ContentEncoding", func(t *testing.T) {
		ts := newTestUploadServer(t, nil)
		client := ts.newStorageClient(t, 5*time.Second)

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: dmJSONPath, gcsPath: "dm-json-v1/dm.json"},
		}, true))

		obj, ok := ts.get("dm-json-v1/dm.json")
		require.True(t, ok)
		assert.Equal(t, "application/json", obj.metaContentType)
		assert.Equal(t, "gzip", obj.contentEncoding)

		gzr, err := gzip.NewReader(bytes.NewReader(obj.data))
		require.NoError(t, err)
		decompressed, err := io.ReadAll(gzr)
		require.NoError(t, err)
		require.NoError(t, gzr.Close())
		assert.Equal(t, dmJSONContent, decompressed)
	})

	t.Run("gzip unknown extension falls back to application/octet-stream", func(t *testing.T) {
		ts := newTestUploadServer(t, nil)
		client := ts.newStorageClient(t, 5*time.Second)

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: unknownExtPath, gcsPath: "raw/notes.unknownext"},
		}, true))

		obj, ok := ts.get("raw/notes.unknownext")
		require.True(t, ok)
		assert.Equal(t, "application/octet-stream", obj.metaContentType)
		assert.Equal(t, "gzip", obj.contentEncoding)
	})

	t.Run("uncompressed json sets application/json", func(t *testing.T) {
		ts := newTestUploadServer(t, nil)
		client := ts.newStorageClient(t, 5*time.Second)

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: dmJSONPath, gcsPath: "perf/nanobench.json"},
		}, false))

		obj, ok := ts.get("perf/nanobench.json")
		require.True(t, ok)
		assert.Equal(t, "application/json", obj.metaContentType)
		assert.Empty(t, obj.contentEncoding)
		assert.Equal(t, dmJSONContent, obj.data)
	})

	t.Run("uncompressed unknown extension sniffs content type", func(t *testing.T) {
		ts := newTestUploadServer(t, nil)
		client := ts.newStorageClient(t, 5*time.Second)

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: unknownExtPath, gcsPath: "raw/notes.unknownext"},
		}, false))

		obj, ok := ts.get("raw/notes.unknownext")
		require.True(t, ok)
		assert.Empty(t, obj.metaContentType)
		assert.Equal(t, "text/plain; charset=utf-8", obj.mediaContentType)
		assert.Empty(t, obj.contentEncoding)
		assert.Equal(t, unknownExtContent, obj.data)
	})

	t.Run("concurrent uncompressed multi-file upload", func(t *testing.T) {
		ts := newTestUploadServer(t, nil)
		client := ts.newStorageClient(t, 5*time.Second)

		var targets []uploadTarget
		for _, name := range []string{"1.png", "2.png", "3.png"} {
			src := filepath.Join(tmpDir, name)
			require.NoError(t, os.WriteFile(src, []byte("png-"+name), 0644))
			targets = append(targets, uploadTarget{localPath: src, gcsPath: "dm-images-v1/" + name})
		}

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", targets, false))
		for _, name := range []string{"1.png", "2.png", "3.png"} {
			obj, ok := ts.get("dm-images-v1/" + name)
			require.True(t, ok)
			assert.Equal(t, "image/png", obj.metaContentType)
			assert.Equal(t, []byte("png-"+name), obj.data)
		}
	})

	t.Run("write failure propagates error with bucket and path", func(t *testing.T) {
		ts := newTestUploadServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"forbidden"}}`))
			return true
		})
		client := ts.newStorageClient(t, 5*time.Second)

		err := uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: dmJSONPath, gcsPath: "dm-json-v1/dm.json"},
		}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "gs://test-bucket/dm-json-v1/dm.json")
	})

	t.Run("pre-canceled context returns error without uploading", func(t *testing.T) {
		var requests atomic.Int32
		ts := newTestUploadServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			requests.Add(1)
			return false
		})
		client := ts.newStorageClient(t, 5*time.Second)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := uploadFiles(ctx, client, "test-bucket", []uploadTarget{
			{localPath: dmJSONPath, gcsPath: "dm-json-v1/dm.json"},
		}, false)
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, requests.Load())
	})

	t.Run("mid-loop context cancellation never reports nil with un-uploaded files", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var canceledOnce sync.Once
		ts := newTestUploadServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			canceledOnce.Do(cancel)
			return false
		})
		client := ts.newStorageClient(t, 5*time.Second)

		targets := make([]uploadTarget, 0, defaultWorkers+5)
		for i := range defaultWorkers + 5 {
			targets = append(targets, uploadTarget{
				localPath: dmJSONPath,
				gcsPath:   filepath.ToSlash(filepath.Join("batch", string(rune('a'+i))+".json")),
			})
		}

		err := uploadFiles(ctx, client, "test-bucket", targets, false)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("stalled attempt times out and succeeds on retry", func(t *testing.T) {
		unblock := make(chan struct{})
		var unblockOnce sync.Once
		release := func() { unblockOnce.Do(func() { close(unblock) }) }

		var attempts atomic.Int32
		ts := newTestUploadServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if attempts.Add(1) == 1 {
				<-unblock
				return true
			}
			release()
			return false
		})
		// Register after newTestUploadServer so LIFO cleanup releases attempt 1 before srv.Close().
		t.Cleanup(release)
		client := ts.newStorageClient(t, 100*time.Millisecond)

		require.NoError(t, uploadFiles(t.Context(), client, "test-bucket", []uploadTarget{
			{localPath: dmJSONPath, gcsPath: "dm-json-v1/dm.json"},
		}, false))
		assert.Equal(t, int32(2), attempts.Load())
		obj, ok := ts.get("dm-json-v1/dm.json")
		require.True(t, ok)
		assert.Equal(t, dmJSONContent, obj.data)
	})
}
