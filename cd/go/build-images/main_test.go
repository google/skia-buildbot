// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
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
			assert.NotNil(t, cmd.Action, "missing Action on %q", name)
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
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			actionRunFn = exec.GetRunFn(c.Context)
			return nil
		})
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
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			return exec.Run(c.Context, &exec.Command{Name: "fail"})
		})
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
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			gotDuration = c.Duration("retry-max-elapsed-time")
			return nil
		})
		args := append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=0"}, testBuildDockerRequiredArgs...)
		require.NoError(t, app.RunContext(context.Background(), args))
		assert.Zero(t, gotDuration)
	})

	t.Run("negative duration rejected", func(t *testing.T) {
		app := newApp()
		ran := false
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			ran = true
			return nil
		})
		args := append([]string{"build-images", "build-docker", "--retry-max-elapsed-time=-1s"}, testBuildDockerRequiredArgs...)
		err := app.RunContext(context.Background(), args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--retry-max-elapsed-time")
		assert.False(t, ran)
	})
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

func TestApp_RunAndUpdateReferencesFlags(t *testing.T) {
	app := newApp()

	runCmd := app.Command("run")
	require.NotNil(t, runCmd)
	var configFlag *cli.StringFlag
	var buildFlag *cli.StringFlag
	for _, f := range runCmd.Flags {
		if sf, ok := f.(*cli.StringFlag); ok {
			switch sf.Name {
			case flagConfig:
				configFlag = sf
			case flagBuild:
				buildFlag = sf
			}
		}
	}
	require.NotNil(t, configFlag)
	assert.Empty(t, configFlag.Value)
	assert.True(t, configFlag.Required)
	require.NotNil(t, buildFlag)
	assert.True(t, buildFlag.Required)

	updateCmd := app.Command("update-references")
	require.NotNil(t, updateCmd)
	var repoFlag *cli.StringFlag
	for _, f := range updateCmd.Flags {
		if sf, ok := f.(*cli.StringFlag); ok && sf.Name == flagRepo {
			repoFlag = sf
			break
		}
	}
	require.NotNil(t, repoFlag)
	assert.False(t, repoFlag.Required)

	t.Run("run parses required --config and --build flags", func(t *testing.T) {
		var gotConfig string
		var gotBuild string
		app := newApp()
		app.Command("run").Action = func(c *cli.Context) error {
			gotConfig = c.String(flagConfig)
			gotBuild = c.String(flagBuild)
			return nil
		}
		err := app.RunContext(context.Background(), []string{
			"build-images", "run",
			"--commit=1234567",
			"--repo=https://skia.googlesource.com/buildbot.git",
			"--workspace=/tmp/ws",
			"--user=louhi",
			"--email=bot@example.com",
			"--config=cd/builds.yaml",
			"--build=helloworld",
		})
		require.NoError(t, err)
		assert.Equal(t, "cd/builds.yaml", gotConfig)
		assert.Equal(t, "helloworld", gotBuild)
	})

	t.Run("run rejects missing --config flag", func(t *testing.T) {
		app := newApp()
		app.Command("run").Action = func(c *cli.Context) error {
			return nil
		}
		err := app.RunContext(context.Background(), []string{
			"build-images", "run",
			"--commit=1234567",
			"--repo=https://skia.googlesource.com/buildbot.git",
			"--workspace=/tmp/ws",
			"--user=louhi",
			"--email=bot@example.com",
			"--build=helloworld",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "config")
	})

	t.Run("update-references accepts omitted --repo flag", func(t *testing.T) {
		var gotRepo string
		app := newApp()
		app.Command("update-references").Action = func(c *cli.Context) error {
			gotRepo = c.String(flagRepo)
			return nil
		}
		err := app.RunContext(context.Background(), []string{
			"build-images", "update-references",
			"--workspace=/tmp/ws",
			"--user=louhi",
			"--email=bot@example.com",
		})
		require.NoError(t, err)
		assert.Empty(t, gotRepo)
	})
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

func parseRunOptions(t *testing.T, extraArgs ...string) (td.RunOptions, error) {
	t.Helper()
	app := newApp()
	var opts td.RunOptions
	var optsErr error
	app.Command("build-docker").Action = func(c *cli.Context) error {
		opts, optsErr = buildRunOptions(c)
		return nil
	}
	args := append([]string{"build-images", "build-docker"}, extraArgs...)
	args = append(args, testBuildDockerRequiredArgs...)
	require.NoError(t, app.RunContext(context.Background(), args))
	return opts, optsErr
}

func TestApp_TaskDriverFlags(t *testing.T) {
	t.Run("registered on every subcommand with empty default td-url", func(t *testing.T) {
		app := newApp()
		requiredFlags := []string{
			"louhi-execution-id",
			"louhi-flow-name",
			"louhi-project-id",
			"louhi-stage",
			"td-project-id",
			"td-url",
		}
		pubsubCommands := map[string]bool{
			"update-references": true,
			"upload-cl":         true,
		}
		for _, cmd := range app.Commands {
			assert.NotNil(t, cmd.Action, "missing Action on %q", cmd.Name)
			flagNames := map[string]bool{}
			for _, f := range cmd.Flags {
				for _, n := range f.Names() {
					flagNames[n] = true
				}
				if sf, ok := f.(*cli.StringFlag); ok && sf.Name == "td-url" {
					assert.Empty(t, sf.Value, "--td-url must not have a hard-coded default on %q", cmd.Name)
				}
			}
			for _, req := range requiredFlags {
				assert.True(t, flagNames[req], "missing --%s on %q", req, cmd.Name)
			}
			assert.Equal(t, pubsubCommands[cmd.Name], flagNames["louhi-pubsub-project"], "unexpected --louhi-pubsub-project registration on %q", cmd.Name)
		}
	})

	t.Run("local mode ignores louhi flags", func(t *testing.T) {
		opts, err := parseRunOptions(t,
			"--louhi-execution-id=exec-123",
			"--louhi-project-id=6316342352543744",
			"--louhi-flow-name=Build Foo",
		)
		require.NoError(t, err)
		assert.Empty(t, opts.ProjectID)
		assert.Empty(t, opts.TaskID)
		assert.Empty(t, opts.ParentStepID)
		assert.Equal(t, "build-images build-docker", opts.TaskName)
		assert.Equal(t, "-", opts.Output)
		require.NotNil(t, opts.Properties)
		assert.True(t, opts.Properties.Local)
		assert.Empty(t, opts.Properties.LouhiExecutionID)
	})

	t.Run("cloud logging mode builds louhi stage options and trims whitespace", func(t *testing.T) {
		opts, err := parseRunOptions(t,
			"--td-project-id= skia-swarming-bots-internal ",
			"--louhi-execution-id= 5660155978317824 ",
			"--louhi-project-id= 6316342352543744 ",
			"--louhi-flow-name= Build Foo ",
			"--louhi-stage= Build Docker Image ",
		)
		require.NoError(t, err)
		assert.Equal(t, "skia-swarming-bots-internal", opts.ProjectID)
		assert.Equal(t, "louhi-5660155978317824", opts.TaskID)
		assert.Equal(t, "Build Docker Image", opts.TaskName)
		assert.Equal(t, td.StepIDRoot, opts.ParentStepID)
		assert.Empty(t, opts.Output)
		assert.Equal(t, &td.RunProperties{
			LouhiExecutionID: "5660155978317824",
			LouhiProjectID:   "6316342352543744",
			LouhiFlowName:    "Build Foo",
		}, opts.Properties)
		require.NoError(t, opts.Properties.Validate())
	})

	t.Run("cloud logging mode defaults stage name to subcommand when louhi-stage is empty", func(t *testing.T) {
		opts, err := parseRunOptions(t,
			"--td-project-id=skia-swarming-bots-internal",
			"--louhi-execution-id=exec-456",
			"--louhi-project-id=6316342352543744",
			"--louhi-flow-name=Build Foo",
		)
		require.NoError(t, err)
		assert.Equal(t, "build-images build-docker", opts.TaskName)
	})

	t.Run("whitespace-only td-project-id runs locally and missing louhi metadata is rejected", func(t *testing.T) {
		opts, err := parseRunOptions(t, "--td-project-id=   ")
		require.NoError(t, err)
		require.NotNil(t, opts.Properties)
		assert.True(t, opts.Properties.Local)

		_, err = parseRunOptions(t,
			"--td-project-id=skia-swarming-bots-internal",
			"--louhi-execution-id=   ",
			"--louhi-project-id=6316342352543744",
			"--louhi-flow-name=Build Foo",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "execution ID")

		_, err = parseRunOptions(t,
			"--td-project-id=skia-swarming-bots-internal",
			"--louhi-execution-id=exec-456",
			"--louhi-flow-name=Build Foo",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "LouhiProjectID")

		_, err = parseRunOptions(t,
			"--td-project-id=skia-swarming-bots-internal",
			"--louhi-execution-id=exec-456",
			"--louhi-project-id=6316342352543744",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FlowName")
	})

	t.Run("hash in louhi-execution-id rejected before running action", func(t *testing.T) {
		app := newApp()
		ran := false
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			ran = true
			return nil
		})
		args := append([]string{
			"build-images", "build-docker",
			"--td-project-id=skia-swarming-bots-internal",
			"--louhi-execution-id=bad#id",
			"--louhi-project-id=6316342352543744",
			"--louhi-flow-name=Build Foo",
			"--louhi-stage=Build Docker Image",
		}, testBuildDockerRequiredArgs...)
		err := app.RunContext(context.Background(), args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "#")
		assert.False(t, ran)
	})
}

func captureStepReport(t *testing.T, fn func()) *td.StepReport {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(&buf, r)
		done <- copyErr
	}()

	func() {
		defer func() {
			os.Stdout = origStdout
			_ = w.Close()
		}()
		fn()
	}()

	require.NoError(t, <-done)
	require.NoError(t, r.Close())
	if buf.Len() == 0 {
		return nil
	}
	var report td.StepReport
	require.NoError(t, json.Unmarshal(buf.Bytes(), &report), "stdout: %s", buf.String())
	return &report
}

func TestApp_TaskDriverLifecycle(t *testing.T) {
	t.Run("success finalizes run via deferred td.EndRun", func(t *testing.T) {
		app := newApp()
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			return nil
		})
		args := append([]string{"build-images", "build-docker"}, testBuildDockerRequiredArgs...)
		report := captureStepReport(t, func() {
			require.NoError(t, app.RunContext(context.Background(), args))
		})
		require.NotNil(t, report)
		assert.Equal(t, td.StepResultSuccess, report.Result)
		assert.Empty(t, report.Errors)
		assert.Empty(t, report.Exceptions)
	})

	t.Run("real subcommand error marks root step FAILURE", func(t *testing.T) {
		app := newApp()
		args := []string{
			"build-images", "upload-cl",
			"--commit-subject=Test",
			"--email=bot@example.com",
			"--dedup-topic=invalid topic with spaces",
		}
		report := captureStepReport(t, func() {
			require.Error(t, app.RunContext(context.Background(), args))
		})
		require.NotNil(t, report)
		assert.Equal(t, td.StepResultFailure, report.Result)
		require.Len(t, report.Errors, 1)
		assert.Contains(t, report.Errors[0], "invalid topic with spaces")
		assert.Empty(t, report.Exceptions)
	})

	t.Run("non-error panic handled natively by deferred td.EndRun", func(t *testing.T) {
		app := newApp()
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			panic("unexpected boom")
		})
		args := append([]string{"build-images", "build-docker"}, testBuildDockerRequiredArgs...)
		report := captureStepReport(t, func() {
			assert.PanicsWithValue(t, "unexpected boom", func() {
				_ = app.RunContext(context.Background(), args)
			})
		})
		require.NotNil(t, report)
		assert.Equal(t, td.StepResultException, report.Result)
		assert.Empty(t, report.Errors)
		require.Len(t, report.Exceptions, 1)
		assert.Contains(t, report.Exceptions[0], "Caught panic: unexpected boom")
	})

	t.Run("error panic handled natively by deferred td.EndRun", func(t *testing.T) {
		app := newApp()
		boomErr := errors.New("fatal action error")
		app.Command("build-docker").Action = actionAsTaskDriver(func(c *cli.Context) error {
			panic(boomErr)
		})
		args := append([]string{"build-images", "build-docker"}, testBuildDockerRequiredArgs...)
		report := captureStepReport(t, func() {
			assert.PanicsWithValue(t, boomErr, func() {
				_ = app.RunContext(context.Background(), args)
			})
		})
		require.NotNil(t, report)
		assert.Equal(t, td.StepResultFailure, report.Result)
		require.Len(t, report.Errors, 1)
		assert.Equal(t, "fatal action error", report.Errors[0])
		assert.Empty(t, report.Exceptions)
	})

	t.Run("validation error before StartRunWithOptions skips EndRun", func(t *testing.T) {
		app := newApp()
		args := append([]string{
			"build-images", "build-docker",
			"--td-project-id=skia-swarming-bots-internal",
		}, testBuildDockerRequiredArgs...)
		report := captureStepReport(t, func() {
			require.Error(t, app.RunContext(context.Background(), args))
		})
		assert.Nil(t, report)
	})
}
