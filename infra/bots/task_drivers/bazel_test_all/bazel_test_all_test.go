// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/gold-client/go/goldclient"
	"go.skia.org/infra/gold-client/go/mocks"
	"go.skia.org/infra/golden/go/jsonio"
	"go.skia.org/infra/golden/go/types"
	"go.skia.org/infra/task_driver/go/td"
)

func writeTestPNG(t *testing.T, path string, c color.NRGBA) types.Digest {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.SetNRGBA(0, 0, c)
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, png.Encode(f, img))
	require.NoError(t, f.Close())
	sum := md5.Sum(img.Pix)
	return types.Digest(hex.EncodeToString(sum[:]))
}

func okHTTPResponse(body string) *http.Response {
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestGoldResultsFromFlags_PostSubmit(t *testing.T) {
	gr, err := goldResultsFromFlags("abcdef1234567890", "", "", "0")
	require.NoError(t, err)
	assert.Equal(t, jsonio.GoldResults{
		GitHash: "abcdef1234567890",
		Key: map[string]string{
			"build_system":    "bazel",
			types.CorpusField: "infra",
		},
	}, gr)
	require.NoError(t, gr.Validate())
}

func TestGoldResultsFromFlags_TryJob(t *testing.T) {
	gr, err := goldResultsFromFlags("abcdef1234567890", "123456", "3", "987654321")
	require.NoError(t, err)
	assert.Equal(t, jsonio.GoldResults{
		GitHash: "abcdef1234567890",
		Key: map[string]string{
			"build_system":    "bazel",
			types.CorpusField: "infra",
		},
		CodeReviewSystem:            "gerrit",
		ContinuousIntegrationSystem: "buildbucket",
		ChangelistID:                "123456",
		PatchsetOrder:               3,
		TryJobID:                    "987654321",
	}, gr)
	require.NoError(t, gr.Validate())
}

func TestGoldResultsFromFlags_InvalidPatchSet(t *testing.T) {
	_, err := goldResultsFromFlags("abcdef1234567890", "123456", "not-a-number", "987654321")
	require.Error(t, err)
}

func TestGoldResultsFromFlags_PartialPatchFlags(t *testing.T) {
	_, err := goldResultsFromFlags("abcdef1234567890", "123456", "", "987654321")
	require.Error(t, err)

	_, err = goldResultsFromFlags("abcdef1234567890", "", "3", "987654321")
	require.Error(t, err)
}

func TestUploadScreenshotsToGold_Success(t *testing.T) {
	const gitHash = "abcdef1234567890abcdef1234567890abcdef12"
	screenshotsDir := t.TempDir()
	goldWorkDir := t.TempDir()

	knownDigest := writeTestPNG(t, filepath.Join(screenshotsDir, "known-test.png"), color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	unseenPath := filepath.Join(screenshotsDir, "new-test.png")
	unseenDigest := writeTestPNG(t, unseenPath, color.NRGBA{R: 4, G: 5, B: 6, A: 255})
	require.NoError(t, os.Mkdir(filepath.Join(screenshotsDir, "subdir"), 0755))

	httpClient := mocks.NewHTTPClient(t)
	uploader := mocks.NewGCSUploader(t)
	downloader := mocks.NewImageDownloader(t)

	httpClient.On("Get", mock.Anything, "https://skia-infra-gold.skia.org/json/v1/hashes").Return(okHTTPResponse(string(knownDigest)+"\n"), nil)
	httpClient.On("Get", mock.Anything, "https://skia-infra-gold.skia.org/json/v2/expectations").Return(okHTTPResponse("{}"), nil)
	httpClient.On("Get", mock.Anything, "https://skia-infra-gold.skia.org/json/v1/groupings").Return(okHTTPResponse(`{"grouping_param_keys_by_corpus":{"infra":["name","source_type"]}}`), nil)

	uploader.On("UploadBytes", mock.Anything, mock.AnythingOfType("[]uint8"), unseenPath, "gs://skia-gold-skia-infra/dm-images-v1/"+string(unseenDigest)+".png").Return(nil).Once()
	uploader.On("UploadJSON", mock.Anything, mock.MatchedBy(func(data interface{}) bool {
		gr, ok := data.(jsonio.GoldResults)
		if !ok || len(gr.Results) != 2 {
			return false
		}
		return gr.GitHash == gitHash &&
			len(gr.Key) == 2 &&
			gr.Key["build_system"] == "bazel" &&
			gr.Key[types.CorpusField] == "infra" &&
			gr.Results[0].Key[types.PrimaryKeyField] == "known-test" &&
			gr.Results[0].Digest == knownDigest &&
			gr.Results[1].Key[types.PrimaryKeyField] == "new-test" &&
			gr.Results[1].Digest == unseenDigest
	}), filepath.Join(goldWorkDir, "dm.json"), mock.MatchedBy(func(gcsPath string) bool {
		return strings.HasPrefix(gcsPath, "skia-gold-skia-infra/dm-json-v1/")
	})).Return(nil).Once()

	gr, err := goldResultsFromFlags(gitHash, "", "", "")
	require.NoError(t, err)

	var uploadErr error
	baseCtx := goldclient.WithContext(context.Background(), uploader, httpClient, downloader)
	res := td.RunTestStepsWithContext(t, baseCtx, false, func(ctx context.Context) error {
		uploadErr = uploadScreenshotsToGold(ctx, screenshotsDir, goldWorkDir, gr)
		return uploadErr
	})
	require.NoError(t, uploadErr)
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
	assert.Equal(t, td.StepResultSuccess, res.Result)
	var stepNames []string
	for _, step := range res.Steps {
		assert.Equal(t, td.StepResultSuccess, step.Result)
		stepNames = append(stepNames, step.Name)
	}
	assert.Contains(t, stepNames, "Add 2 images to Gold")
}

func TestUploadScreenshotsToGold_PropagatesTestError(t *testing.T) {
	screenshotsDir := t.TempDir()
	goldWorkDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(screenshotsDir, "bad-image.png"), []byte("not a png"), 0644))

	httpClient := mocks.NewHTTPClient(t)
	uploader := mocks.NewGCSUploader(t)
	downloader := mocks.NewImageDownloader(t)

	httpClient.On("Get", mock.Anything, "https://skia-infra-gold.skia.org/json/v1/hashes").Return(okHTTPResponse(""), nil)
	httpClient.On("Get", mock.Anything, "https://skia-infra-gold.skia.org/json/v2/expectations").Return(okHTTPResponse("{}"), nil)

	gr, err := goldResultsFromFlags("abcdef1234567890abcdef1234567890abcdef12", "", "", "")
	require.NoError(t, err)

	var uploadErr error
	baseCtx := goldclient.WithContext(context.Background(), uploader, httpClient, downloader)
	res := td.RunTestStepsWithContext(t, baseCtx, false, func(ctx context.Context) error {
		uploadErr = uploadScreenshotsToGold(ctx, screenshotsDir, goldWorkDir, gr)
		return uploadErr
	})
	require.Error(t, uploadErr)
	assert.Contains(t, uploadErr.Error(), "bad-image")
	require.NotEmpty(t, res.Steps)
	assert.Equal(t, td.StepResultFailure, res.Steps[len(res.Steps)-1].Result)
	uploader.AssertNotCalled(t, "UploadJSON", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestWithGoldStepLogs_LocalBypassesTDExecCtx(t *testing.T) {
	origLocal := *local
	*local = true
	t.Cleanup(func() { *local = origLocal })

	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		stepCtx := withGoldStepLogs(ctx)
		assert.Equal(t, reflect.ValueOf(exec.DefaultRun).Pointer(), reflect.ValueOf(exec.GetRunFn(stepCtx)).Pointer())
		return nil
	})
	assert.Equal(t, td.StepResultSuccess, res.Result)
}
