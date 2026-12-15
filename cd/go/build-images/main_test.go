// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	osexec "os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"go.skia.org/infra/go/common"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/exec/testutils"
	"go.skia.org/infra/go/git/git_common"
	"go.skia.org/infra/task_driver/go/td"
)

func TestShallowClone_InputsThreadedThrough(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mock, ctx := commandCollectorWithStubbedGit(ctx)
		ctx = td.WithExecRunFn(ctx, mock.Run)

		// Arbitrary data that closely mirrors reality
		const gitRepo = "https://skia.googlesource.com/buildbot.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		dir, err := shallowClone(ctx, gitRepo, gitCommit)
		assert.NoError(t, err)
		if err != nil {
			return err
		}

		executedCommands := mock.Commands()
		testutils.AssertCommandsMatch(t, [][]string{
			{fakeGitPath, "--version"},
			{fakeGitPath, "init"},
			{fakeGitPath, "remote", "add", "origin", gitRepo},
			{fakeGitPath, "fetch", "--depth=1", "origin", gitCommit},
			{fakeGitPath, "checkout", "FETCH_HEAD"},
		}, executedCommands)

		// dir should be a temporary directory somewhere.
		assert.NotEmpty(t, dir)
		// Make sure dir is the working directory for all non-version git commands.
		for i := 1; i < len(executedCommands); i++ {
			assert.Equal(t, dir, executedCommands[1].Dir, "command index %d", i)
		}

		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

func TestShallowClone_FetchFailsCausesError(t *testing.T) {
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mock, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(command *exec.Command) error {
			if len(command.Args) > 0 && command.Args[0] == "fetch" {
				return errors.New("Stop trying to make fetch happen")
			}
			return nil
		}))
		ctx = td.WithExecRunFn(ctx, mock.Run)

		// Arbitrary data that closely mirrors reality
		const gitRepo = "https://skia.googlesource.com/buildbot.git"
		const gitCommit = "aabbccddeeff00112233445566778899aabbccdd"
		_, err := shallowClone(ctx, gitRepo, gitCommit)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "fetch happen")

		executedCommands := mock.Commands()
		testutils.AssertCommandsMatch(t, [][]string{
			{fakeGitPath, "--version"},
			{fakeGitPath, "init"},
			{fakeGitPath, "remote", "add", "origin", gitRepo},
			{fakeGitPath, "fetch", "--depth=1", "origin", gitCommit},
		}, executedCommands)
		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)
}

const fakeGitPath = "/path/to/fake/git"

type commandMatcher func(*exec.Command) error

// gitMatcher is a helper to create a commandMatcher that only listens to calls to the stubbed git.
func gitMatcher(f commandMatcher) commandMatcher {
	return func(cmd *exec.Command) error {
		if cmd.Name != fakeGitPath {
			return nil
		}
		return f(cmd)
	}
}

// commandCollectorWithStubbedGit returns an exec.CommandCollector and a context.Context configured
// to run the former instead of actually shelling out calls to our go/exec.Run*. If
// git_common.FindGit() is called with the returned function, a fake path and --version will be
// returned. If tests want to intercept other calls, they should add one or more extraMatchers.
func commandCollectorWithStubbedGit(ctx context.Context, extraMatchers ...commandMatcher) (*exec.CommandCollector, context.Context) {
	mock := exec.CommandCollector{}

	gitFinder := func() (string, error) {
		return fakeGitPath, nil
	}
	ctx = git_common.WithGitFinder(ctx, gitFinder)
	extraMatchers = append(extraMatchers, gitMatcher(func(cmd *exec.Command) error {
		if len(cmd.Args) == 1 && cmd.Args[0] == "--version" {
			_, _ = cmd.CombinedOutput.Write([]byte("git version 3.14.15.92653"))
			return nil
		}
		if len(cmd.Args) > 1 && cmd.Args[0] == "config" {
			_, _ = cmd.CombinedOutput.Write([]byte(`"stubbed call to git config (e.g. git_auth.New)"`))
			return nil
		}
		return nil
	}))
	mock.SetDelegateRun(func(_ context.Context, command *exec.Command) error {
		for _, matcher := range extraMatchers {
			err := matcher(command)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return &mock, ctx
}

func assertFileDoesNotExist(t *testing.T, f string) {
	t.Helper()
	_, err := os.Stat(f)
	require.Error(t, err)
	assert.True(t, os.IsNotExist(err))
}

var testBuildDockerRequiredArgs = []string{
	"--app-name=app",
	"--build-script=build.sh",
	"--commit=1234567",
	"--email=bot@example.com",
	"--image-path=gcr.io/skia-public/app",
	"--repo=https://skia.googlesource.com/skia",
	"--user=louhi",
	"--workspace=/tmp/ws",
}

func TestApp_RetryMaxElapsedTimeFlag(t *testing.T) {
	t.Run("no top-level flags", func(t *testing.T) {
		assert.Empty(t, newApp().Flags)
	})

	t.Run("registered on every subcommand and alias", func(t *testing.T) {
		app := newApp()
		names := make([]string, 0, len(app.Commands)+1)
		for _, cmd := range app.Commands {
			names = append(names, cmd.Name)
		}
		names = append(names, "build")
		for _, name := range names {
			cmd := app.Command(name)
			require.NotNil(t, cmd, "missing command %q", name)
			assert.NotNil(t, cmd.Before, "missing Before hook on %q", name)
			var found *cli.DurationFlag
			for _, f := range cmd.Flags {
				if df, ok := f.(*cli.DurationFlag); ok && df.Name == "retry-max-elapsed-time" {
					found = df
					break
				}
			}
			require.NotNil(t, found, "missing --retry-max-elapsed-time on %q", name)
			assert.Equal(t, 15*time.Minute, found.Value, "unexpected default on %q", name)
		}
	})

	t.Run("default value and context propagation", func(t *testing.T) {
		app := newApp()
		var gotDuration time.Duration
		var actionRunFn func(context.Context, *exec.Command) error
		app.Command("build-docker").Action = func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			actionRunFn = exec.GetRunFn(c.Context)
			return nil
		}
		baseCtx := exec.NewContext(context.Background(), func(context.Context, *exec.Command) error { return nil })
		baseRunFn := exec.GetRunFn(baseCtx)
		args := append([]string{"build-images", "build-docker"}, testBuildDockerRequiredArgs...)
		require.NoError(t, app.RunContext(baseCtx, args))
		assert.Equal(t, 15*time.Minute, gotDuration)
		require.NotNil(t, actionRunFn)
		assert.NotEqual(t, reflect.ValueOf(baseRunFn).Pointer(), reflect.ValueOf(actionRunFn).Pointer())
	})

	t.Run("custom duration limits retries", func(t *testing.T) {
		app := newApp()
		attempts := 0
		var gotDuration time.Duration
		app.Command("build-docker").Action = func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			return exec.Run(c.Context, &exec.Command{Name: "fail"})
		}
		baseCtx := exec.NewContext(context.Background(), func(context.Context, *exec.Command) error {
			attempts++
			time.Sleep(time.Millisecond)
			return errors.New("boom")
		})
		args := append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=1ns"}, testBuildDockerRequiredArgs...)
		err := app.RunContext(baseCtx, args)
		require.Error(t, err)
		assert.Equal(t, time.Nanosecond, gotDuration)
		assert.Equal(t, 1, attempts)
	})

	t.Run("zero duration accepted", func(t *testing.T) {
		app := newApp()
		var gotDuration time.Duration
		app.Command("build-docker").Action = func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			return nil
		}
		args := append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=0"}, testBuildDockerRequiredArgs...)
		require.NoError(t, app.RunContext(context.Background(), args))
		assert.Zero(t, gotDuration)
	})

	t.Run("negative duration rejected", func(t *testing.T) {
		app := newApp()
		ran := false
		app.Command("build-docker").Action = func(c *cli.Context) error {
			ran = true
			return nil
		}
		args := append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=-1s"}, testBuildDockerRequiredArgs...)
		err := app.RunContext(context.Background(), args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--retry-max-elapsed-time")
		assert.False(t, ran)
	})

	t.Run("parsed after common.Init flag.Parse", func(t *testing.T) {
		cmd := osexec.Command(os.Args[0], "-test.run=^TestApp_CommonInitSubprocess$")
		cmd.Env = append(os.Environ(), "GO_BUILD_IMAGES_COMMON_INIT_TEST=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	})
}

func TestApp_CommonInitSubprocess(t *testing.T) {
	if os.Getenv("GO_BUILD_IMAGES_COMMON_INIT_TEST") != "1" {
		return
	}
	os.Args = append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=1h"}, testBuildDockerRequiredArgs...)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	common.Init()

	app := newApp()
	var gotDuration time.Duration
	app.Command("build-docker").Action = func(c *cli.Context) error {
		gotDuration = c.Duration("retry-max-elapsed-time")
		return nil
	}
	require.NoError(t, app.RunContext(context.Background(), os.Args))
	assert.Equal(t, time.Hour, gotDuration)
}

func TestApp_BuildBazelAlias(t *testing.T) {
	app := newApp()
	primary := app.Command("build-bazel")
	require.NotNil(t, primary)
	assert.Equal(t, "build-bazel", primary.Name)
	alias := app.Command("build")
	require.NotNil(t, alias)
	assert.Same(t, primary, alias)
}

func TestNewCLDedupOptions(t *testing.T) {
	ts := FakeTokenSource(time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC))

	t.Run("empty_topic_returns_nil_without_running_git", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec, ctx := commandCollectorWithStubbedGit(ctx)
			ctx = td.WithExecRunFn(ctx, mockExec.Run)

			opts, err := newCLDedupOptions(ctx, "/tmp/checkout", ts, "")
			require.NoError(t, err)
			assert.Nil(t, opts)
			assert.Empty(t, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("valid_remote_populates_dedup_options", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
				if len(cmd.Args) == 3 && cmd.Args[0] == "remote" && cmd.Args[1] == "get-url" && cmd.Args[2] == "origin" {
					_, _ = cmd.CombinedOutput.Write([]byte("https://skia.googlesource.com/k8s-config.git\n"))
				}
				return nil
			}))
			ctx = td.WithExecRunFn(ctx, mockExec.Run)

			opts, err := newCLDedupOptions(ctx, "/tmp/checkout", ts, "perfserver-prod")
			require.NoError(t, err)
			require.NotNil(t, opts)
			assert.NotNil(t, opts.Gerrit)
			assert.Equal(t, "https://skia-review.googlesource.com/c/123", opts.Gerrit.Url(123))
			assert.Equal(t, "self", opts.Owner)
			assert.Equal(t, "k8s-config", opts.Project)
			assert.Equal(t, "perfserver-prod", opts.Topic)

			testutils.AssertCommandsMatch(t, [][]string{
				{fakeGitPath, "--version"},
				{fakeGitPath, "remote", "get-url", "origin"},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("git_remote_get_url_failure_returns_error", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
				if len(cmd.Args) == 3 && cmd.Args[0] == "remote" && cmd.Args[1] == "get-url" && cmd.Args[2] == "origin" {
					return errors.New("not a git repo")
				}
				return nil
			}))
			ctx = td.WithExecRunFn(ctx, mockExec.Run)

			opts, err := newCLDedupOptions(ctx, "/tmp/checkout", ts, "perfserver-prod")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not a git repo")
			assert.Nil(t, opts)
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("invalid_remote_returns_error", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec, ctx := commandCollectorWithStubbedGit(ctx, gitMatcher(func(cmd *exec.Command) error {
				if len(cmd.Args) == 3 && cmd.Args[0] == "remote" && cmd.Args[1] == "get-url" && cmd.Args[2] == "origin" {
					_, _ = cmd.CombinedOutput.Write([]byte("https://github.com/google/skia.git\n"))
				}
				return nil
			}))
			ctx = td.WithExecRunFn(ctx, mockExec.Run)

			opts, err := newCLDedupOptions(ctx, "/tmp/checkout", ts, "perfserver-prod")
			require.Error(t, err)
			assert.Nil(t, opts)
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})
}

func TestWithPermanentNoNewChanges(t *testing.T) {
	t.Run("no_new_changes_git_push_runs_only_once", func(t *testing.T) {
		attempts := 0
		ctx := exec.NewContext(context.Background(), func(_ context.Context, cmd *exec.Command) error {
			attempts++
			if cmd.CombinedOutput != nil {
				_, _ = cmd.CombinedOutput.Write([]byte(" ! [remote rejected] HEAD -> refs/for/main (no new changes)\n"))
			}
			return errors.New("exit status 1")
		})
		ctx = withPermanentNoNewChanges(ctx)
		ctx = exec.WithRetryContext(ctx, backoff.WithMaxRetries(&backoff.ZeroBackOff{}, 3))

		output, err := exec.RunCwd(ctx, "/tmp/checkout", fakeGitPath, "push", "origin", "HEAD:refs/for/main")
		require.Error(t, err)
		assert.Contains(t, output, "(no new changes)")
		assert.Equal(t, 1, attempts)
	})

	t.Run("transient_git_push_error_is_retried", func(t *testing.T) {
		attempts := 0
		ctx := exec.NewContext(context.Background(), func(_ context.Context, cmd *exec.Command) error {
			attempts++
			if attempts < 3 {
				if cmd.CombinedOutput != nil {
					_, _ = cmd.CombinedOutput.Write([]byte("fatal: unable to access remote: 503\n"))
				}
				return errors.New("exit status 128")
			}
			if cmd.CombinedOutput != nil {
				_, _ = cmd.CombinedOutput.Write([]byte("remote:   https://skia-review.googlesource.com/c/k8s-config/+/1001\n"))
			}
			return nil
		})
		ctx = withPermanentNoNewChanges(ctx)
		ctx = exec.WithRetryContext(ctx, backoff.WithMaxRetries(&backoff.ZeroBackOff{}, 3))

		output, err := exec.RunCwd(ctx, "/tmp/checkout", fakeGitPath, "push", "origin", "HEAD:refs/for/main")
		require.NoError(t, err)
		assert.Contains(t, output, "https://skia-review.googlesource.com/c/k8s-config/+/1001")
		assert.Equal(t, 3, attempts)
	})
}
