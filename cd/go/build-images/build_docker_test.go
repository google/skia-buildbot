// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/exec/testutils"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/task_driver/go/lib/auth_steps"
	"go.skia.org/infra/task_driver/go/td"
)

func TestBuildDocker_Success_OutputJSONFileCreated(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		var checkoutDir string
		mock, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
			if len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
				checkoutDir = cmd.Dir
			}
			return nil
		}))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		const gitRepo = "https://skia.googlesource.com/skia.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		workspace := t.TempDir()
		const username = "louhi"
		const email = "louhi-service-account@example.com"
		const buildDir = "infra/jsfiddle"
		const buildScript = "build.sh"
		const appName = "jsfiddle-final"
		const imagePath = "gcr.io/skia-public/jsfiddle-final"

		err := buildDocker(ctx, gitCommit, gitRepo, workspace, username, email, buildDir, buildScript, appName, imagePath, "")
		require.NoError(t, err)
		require.NotEmpty(t, checkoutDir)

		expectedScriptDir := filepath.Join(checkoutDir, buildDir)
		expectedScriptPath := filepath.Join(expectedScriptDir, buildScript)
		executedCommands := mock.Commands()
		testutils.AssertCommandsMatch(t, [][]string{
			{fakeGitPath, "--version"},
			{fakeGitPath, "config", "--global", "http.cookiefile", "/tmp/.gitcookies"},
			{fakeGitPath, "config", "--global", "user.email", email},
			{fakeGitPath, "config", "--global", "user.name", "louhi-service-account"},
			{fakeGitPath, "config", "--list", "--show-origin"},
			{fakeGitPath, "--version"},
			{fakeGitPath, "init"},
			{fakeGitPath, "remote", "add", "origin", gitRepo},
			{fakeGitPath, "fetch", "--depth=1", "origin", gitCommit},
			{fakeGitPath, "checkout", "FETCH_HEAD"},
			{expectedScriptPath},
			{"docker", "tag", appName,
				"louhi_ws/gcr.io/skia-public/jsfiddle-final:2023-07-01T02_03_04Z-louhi-aabbccd-clean"},
			{"docker", "tag", appName,
				"louhi_ws/gcr.io/skia-public/jsfiddle-final:git-aabbccddeeff00112233445566778899aabbccdd"},
			{"docker", "tag", appName,
				"louhi_ws/gcr.io/skia-public/jsfiddle-final:latest"},
		}, executedCommands)

		scriptCmd := executedCommands[10]
		assert.Equal(t, expectedScriptDir, scriptCmd.Dir)
		assert.Contains(t, scriptCmd.Env, "SKIP_UPLOAD=1")
		assert.Contains(t, scriptCmd.Env, "TAG=2023-07-01T02_03_04Z-louhi-aabbccd-clean")
		assert.True(t, scriptCmd.InheritEnv)

		contents, err := os.ReadFile(filepath.Join(workspace, "build-images.json"))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/jsfiddle-final","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}]}
`, string(contents))

		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_EmptyBuildDir_RunsInRepoRoot(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		var checkoutDir string
		mock, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
			if len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
				checkoutDir = cmd.Dir
			}
			return nil
		}))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		workspace := t.TempDir()
		err := buildDocker(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/skia.git", workspace, "louhi", "louhi-service-account@example.com", "", "./build.sh", "my-app", "gcr.io/skia-public/my-app", "")
		require.NoError(t, err)
		require.NotEmpty(t, checkoutDir)

		scriptCmd := mock.Commands()[10]
		assert.Equal(t, filepath.Join(checkoutDir, "build.sh"), scriptCmd.Name)
		assert.Equal(t, checkoutDir, scriptCmd.Dir)
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_InvalidArgs_CausesFailure(t *testing.T) {
	const validCommit = "aabbccddeeff00112233445566778899aabbccdd"
	cases := []struct {
		name        string
		commit      string
		buildDir    string
		buildScript string
		appName     string
		imagePath   string
		errSubstr   string
	}{
		{
			name:        "absolute build-dir",
			commit:      validCommit,
			buildDir:    "/abs/dir",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-dir",
		},
		{
			name:        "root slash build-dir",
			commit:      validCommit,
			buildDir:    "/",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   `--build-dir: path "/" must be relative`,
		},
		{
			name:        "repeated slash build-dir",
			commit:      validCommit,
			buildDir:    "///",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   `--build-dir: path "///" must be relative`,
		},
		{
			name:        "escaping build-dir",
			commit:      validCommit,
			buildDir:    "../outside",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-dir",
		},
		{
			name:        "nested escaping build-dir",
			commit:      validCommit,
			buildDir:    "a/../../outside",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-dir",
		},
		{
			name:        "empty build-script",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: "",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-script",
		},
		{
			name:        "dot build-script",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: ".",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-script",
		},
		{
			name:        "absolute build-script",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: "/abs/build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-script",
		},
		{
			name:        "escaping build-script",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: "../build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--build-script",
		},
		{
			name:        "empty app-name",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: "build.sh",
			appName:     "",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "--app-name",
		},
		{
			name:        "empty image-path",
			commit:      validCommit,
			buildDir:    "infra/jsfiddle",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "",
			errSubstr:   "--image-path",
		},
		{
			name:        "short commit",
			commit:      "abc123",
			buildDir:    "infra/jsfiddle",
			buildScript: "build.sh",
			appName:     "app",
			imagePath:   "gcr.io/skia-public/app",
			errSubstr:   "Invalid commit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := td.RunTestSteps(t, false, func(ctx context.Context) error {
				ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
				ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
				mock, ctx := commandCollectorWithStubbedGit(ctx)
				ctx = td.WithExecRunFn(ctx, mock.Run)

				const email = "louhi-service-account@example.com"
				workspace := t.TempDir()
				err := buildDocker(ctx, tc.commit, "https://skia.googlesource.com/skia.git", workspace, "louhi", email, tc.buildDir, tc.buildScript, tc.appName, tc.imagePath, "")
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errSubstr)

				assert.Empty(t, mock.Commands())
				assertFileDoesNotExist(t, filepath.Join(workspace, "build-images.json"))
				return nil
			})
			require.Empty(t, res.Errors)
			require.Empty(t, res.Exceptions)
		})
	}
}

func TestBuildDocker_ScriptError_CausesFailure(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		var checkoutDir string
		mock, ctx := commandCollectorWithStubbedGit(ctx, func(cmd *exec.Command) error {
			if cmd.Name == fakeGitPath && len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
				checkoutDir = cmd.Dir
			}
			if filepath.Base(cmd.Name) == "build.sh" {
				return errors.New("script boom")
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mock.Run)

		const gitRepo = "https://skia.googlesource.com/skia.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		const email = "louhi-service-account@example.com"
		workspace := t.TempDir()
		err := buildDocker(ctx, gitCommit, gitRepo, workspace, "louhi", email, "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "script boom")

		testutils.AssertCommandsMatch(t, [][]string{
			{fakeGitPath, "--version"},
			{fakeGitPath, "config", "--global", "http.cookiefile", "/tmp/.gitcookies"},
			{fakeGitPath, "config", "--global", "user.email", email},
			{fakeGitPath, "config", "--global", "user.name", "louhi-service-account"},
			{fakeGitPath, "config", "--list", "--show-origin"},
			{fakeGitPath, "--version"},
			{fakeGitPath, "init"},
			{fakeGitPath, "remote", "add", "origin", gitRepo},
			{fakeGitPath, "fetch", "--depth=1", "origin", gitCommit},
			{fakeGitPath, "checkout", "FETCH_HEAD"},
			{filepath.Join(checkoutDir, "infra/jsfiddle/build.sh")},
		}, mock.Commands())
		assertFileDoesNotExist(t, filepath.Join(workspace, "build-images.json"))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_DockerTagError_CausesFailure(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, func(cmd *exec.Command) error {
			if cmd.Name == "docker" {
				return errors.New("fail whale")
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mock.Run)

		workspace := t.TempDir()
		err := buildDocker(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/skia.git", workspace, "louhi", "louhi-service-account@example.com", "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fail whale")
		assertFileDoesNotExist(t, filepath.Join(workspace, "build-images.json"))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_FreezeFileExists_ExitsEarly(t *testing.T) {
	const freezeFileName = "FREEZELOCK"
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
			if len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
				return os.WriteFile(filepath.Join(cmd.Dir, freezeFileName), []byte("frozen"), 0644)
			}
			return nil
		}))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		const gitRepo = "https://skia.googlesource.com/skia.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		const email = "louhi-service-account@example.com"
		workspace := t.TempDir()
		err := buildDocker(ctx, gitCommit, gitRepo, workspace, "louhi", email, "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", freezeFileName)
		require.NoError(t, err)

		testutils.AssertCommandsMatch(t, [][]string{
			{fakeGitPath, "--version"},
			{fakeGitPath, "config", "--global", "http.cookiefile", "/tmp/.gitcookies"},
			{fakeGitPath, "config", "--global", "user.email", email},
			{fakeGitPath, "config", "--global", "user.name", "louhi-service-account"},
			{fakeGitPath, "config", "--list", "--show-origin"},
			{fakeGitPath, "--version"},
			{fakeGitPath, "init"},
			{fakeGitPath, "remote", "add", "origin", gitRepo},
			{fakeGitPath, "fetch", "--depth=1", "origin", gitCommit},
			{fakeGitPath, "checkout", "FETCH_HEAD"},
		}, mock.Commands())

		contents, err := os.ReadFile(filepath.Join(workspace, "build-images.json"))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[]}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_FreezeFileDoesNotExist_BuildsNormally(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx)
		ctx = td.WithExecRunFn(ctx, mock.Run)

		workspace := t.TempDir()
		err := buildDocker(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/skia.git", workspace, "louhi", "louhi-service-account@example.com", "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", "FREEZELOCK")
		require.NoError(t, err)

		contents, err := os.ReadFile(filepath.Join(workspace, "build-images.json"))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/jsfiddle-final","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}]}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_RetriesTransientScriptError(t *testing.T) {
	const maxRetries = 2
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		scriptAttempts := 0
		mock, ctx := commandCollectorWithStubbedGit(ctx, func(cmd *exec.Command) error {
			if filepath.Base(cmd.Name) == "build.sh" {
				scriptAttempts++
				if scriptAttempts <= maxRetries {
					return errors.New("transient download error")
				}
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mock.Run)
		ctx = exec.WithRetryContext(ctx, backoff.WithMaxRetries(&backoff.ZeroBackOff{}, maxRetries))

		workspace := t.TempDir()
		err := buildDocker(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/skia.git", workspace, "louhi", "louhi-service-account@example.com", "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", "")
		require.NoError(t, err)
		assert.Equal(t, maxRetries+1, scriptAttempts)

		contents, err := os.ReadFile(filepath.Join(workspace, "build-images.json"))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/jsfiddle-final","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}]}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestBuildDocker_StopsAfterRetriesExhausted(t *testing.T) {
	const maxRetries = 2
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		scriptAttempts := 0
		mock, ctx := commandCollectorWithStubbedGit(ctx, func(cmd *exec.Command) error {
			if filepath.Base(cmd.Name) == "build.sh" {
				scriptAttempts++
				return errors.New("persistent error")
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mock.Run)
		ctx = exec.WithRetryContext(ctx, backoff.WithMaxRetries(&backoff.ZeroBackOff{}, maxRetries))

		workspace := t.TempDir()
		err := buildDocker(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/skia.git", workspace, "louhi", "louhi-service-account@example.com", "infra/jsfiddle", "build.sh", "jsfiddle-final", "gcr.io/skia-public/jsfiddle-final", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "persistent error")
		assert.Equal(t, maxRetries+1, scriptAttempts)
		assertFileDoesNotExist(t, filepath.Join(workspace, "build-images.json"))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}
