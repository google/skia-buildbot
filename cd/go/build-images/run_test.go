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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/exec/testutils"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/task_driver/go/lib/auth_steps"
	"go.skia.org/infra/task_driver/go/td"
)

const sampleBuildsYAML = `builds:
  - name: helloworld
    trigger: manual
    bazel:
      extra_args:
        - --config=remote
        - --remote_download_toplevel
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git
  - name: prober
    trigger: commit
    bazel:
      targets:
        - target: //prober:load_proberk
          image: gcr.io/skia-public/proberk
  - name: task-scheduler
    trigger: commit
    trigger_path_filters:
      - task_scheduler/**
    bazel:
      extra_args:
        - --config=remote
      targets:
        - target: //task_scheduler:load_task_scheduler_be
          image: gcr.io/skia-public/task-scheduler-be
        - target: //task_scheduler:load_task_scheduler_fe
          image: gcr.io/skia-public/task-scheduler-fe
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git
`

func writeCheckoutConfig(t *testing.T, configRelPath, content string) commandMatcher {
	t.Helper()
	return gitMatcher(func(cmd *exec.Command) error {
		if len(cmd.Args) > 0 && cmd.Args[0] == "checkout" {
			cfgPath := filepath.Join(cmd.Dir, configRelPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0755))
			require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0644))
		}
		return nil
	})
}

func TestRunBuild_SingleTarget_WritesBuildImagesJSONWithRepo(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", sampleBuildsYAML))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		const gitRepo = "https://skia.googlesource.com/buildbot.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		workspace := t.TempDir()
		const username = "louhi"
		const email = "louhi-service-account@example.com"

		err := runBuild(ctx, gitCommit, gitRepo, workspace, username, email, "cd/builds.yaml", "helloworld")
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
			{"bazelisk", "run", "--config=remote", "--remote_download_toplevel", "//helloworld:load_helloworld"},
			{"docker", "tag", "gcr.io/skia-public/helloworld:latest",
				"louhi_ws/gcr.io/skia-public/helloworld:2023-07-01T02_03_04Z-louhi-aabbccd-clean"},
			{"docker", "tag", "gcr.io/skia-public/helloworld:latest",
				"louhi_ws/gcr.io/skia-public/helloworld:git-aabbccddeeff00112233445566778899aabbccdd"},
			{"docker", "tag", "gcr.io/skia-public/helloworld:latest",
				"louhi_ws/gcr.io/skia-public/helloworld:latest"},
		}, mock.Commands())

		contents, err := os.ReadFile(filepath.Join(workspace, buildImagesJSONFile))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/helloworld","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}],"update_refs_in_repo":"https://skia.googlesource.com/k8s-config.git"}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestRunBuild_WithoutUpdateRefsInRepo_OmitsField(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", sampleBuildsYAML))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		workspace := t.TempDir()
		err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "prober")
		require.NoError(t, err)

		contents, err := os.ReadFile(filepath.Join(workspace, buildImagesJSONFile))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/proberk","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}]}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestRunBuild_UnknownBuildFailsBeforeRunningBazel(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", sampleBuildsYAML))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		workspace := t.TempDir()
		err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "nonexistent")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `build "nonexistent" not found`)

		for _, cmd := range mock.Commands() {
			assert.NotEqual(t, "bazelisk", cmd.Name)
			assert.NotEqual(t, "docker", cmd.Name)
		}
		assertFileDoesNotExist(t, filepath.Join(workspace, buildImagesJSONFile))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestRunBuild_InvalidInputsFailBeforeClone(t *testing.T) {
	t.Run("empty config path", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mock, ctx := commandCollectorWithStubbedGit(ctx)
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "", "helloworld")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --config")
			assert.Empty(t, mock.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("invalid config path traversal", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mock, ctx := commandCollectorWithStubbedGit(ctx)
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "../secret.yaml", "helloworld")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --config")
			assert.Empty(t, mock.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("empty build name", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mock, ctx := commandCollectorWithStubbedGit(ctx)
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "   ")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--build must not be empty")
			assert.Empty(t, mock.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})
}

func TestRunBuild_MultiTargetBuild_CustomConfigPath(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
		ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
		mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "custom/builds.yaml", sampleBuildsYAML))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		const gitRepo = "https://skia.googlesource.com/buildbot.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		workspace := t.TempDir()
		const username = "louhi"
		const email = "louhi-service-account@example.com"

		err := runBuild(ctx, gitCommit, gitRepo, workspace, username, email, "custom/builds.yaml", "task-scheduler")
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
			{"bazelisk", "run", "--config=remote", "//task_scheduler:load_task_scheduler_be"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-be:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-be:2023-07-01T02_03_04Z-louhi-aabbccd-clean"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-be:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-be:git-aabbccddeeff00112233445566778899aabbccdd"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-be:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-be:latest"},
			{"bazelisk", "run", "--config=remote", "//task_scheduler:load_task_scheduler_fe"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-fe:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-fe:2023-07-01T02_03_04Z-louhi-aabbccd-clean"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-fe:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-fe:git-aabbccddeeff00112233445566778899aabbccdd"},
			{"docker", "tag", "gcr.io/skia-public/task-scheduler-fe:latest",
				"louhi_ws/gcr.io/skia-public/task-scheduler-fe:latest"},
		}, mock.Commands())

		contents, err := os.ReadFile(filepath.Join(workspace, buildImagesJSONFile))
		require.NoError(t, err)
		assert.Equal(t, `{"images":[{"image":"gcr.io/skia-public/task-scheduler-be","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"},{"image":"gcr.io/skia-public/task-scheduler-fe","tag":"2023-07-01T02_03_04Z-louhi-aabbccd-clean"}],"update_refs_in_repo":"https://skia.googlesource.com/k8s-config.git"}
`, string(contents))
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestRunBuild_BazelOrDockerError_DoesNotWriteJSON(t *testing.T) {
	t.Run("bazel error mid-run", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
			ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
			bazelCalls := 0
			mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", sampleBuildsYAML), func(cmd *exec.Command) error {
				if cmd.Name == "bazelisk" {
					bazelCalls++
					if bazelCalls == 2 {
						return errors.New("bazel compile failed")
					}
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "task-scheduler")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "bazel compile failed")
			assertFileDoesNotExist(t, filepath.Join(workspace, buildImagesJSONFile))
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("docker tag error mid-run", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
			ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
			mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", sampleBuildsYAML), func(cmd *exec.Command) error {
				if cmd.Name == "docker" {
					return errors.New("docker daemon unavailable")
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "helloworld")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "docker daemon unavailable")
			assertFileDoesNotExist(t, filepath.Join(workspace, buildImagesJSONFile))
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})
}

func TestRunBuild_MissingOrInvalidConfig_FailsCleanly(t *testing.T) {
	t.Run("missing config file", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
			ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
			mock, ctx := commandCollectorWithStubbedGit(ctx)
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "helloworld")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "reading build config")
			assertFileDoesNotExist(t, filepath.Join(workspace, buildImagesJSONFile))
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("invalid yaml config", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			ctx = context.WithValue(ctx, now.ContextKey, time.Date(2023, time.July, 1, 2, 3, 4, 0, time.UTC))
			ctx = auth_steps.WithTokenSource(ctx, FakeTokenSource(time.Date(2023, time.July, 1, 2, 33, 4, 0, time.UTC)))
			mock, ctx := commandCollectorWithStubbedGit(ctx, writeCheckoutConfig(t, "cd/builds.yaml", "builds:\n  - name: bad\n    trigger: nope\n"))
			ctx = td.WithExecRunFn(ctx, mock.Run)

			workspace := t.TempDir()
			err := runBuild(ctx, "aabbccddeeff00112233445566778899aabbccdd", "https://skia.googlesource.com/buildbot.git", workspace, "louhi", "louhi-service-account@example.com", "cd/builds.yaml", "bad")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid trigger")
			assertFileDoesNotExist(t, filepath.Join(workspace, buildImagesJSONFile))
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})
}
