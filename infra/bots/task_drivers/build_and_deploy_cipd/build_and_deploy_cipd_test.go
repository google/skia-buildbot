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
	"slices"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/task_driver/go/lib/bazel"
	"go.skia.org/infra/task_driver/go/td"
)

func noRetryBackOff() backoff.BackOff {
	return &backoff.StopBackOff{}
}

func zeroDelayMaxRetries(max uint64) func() backoff.BackOff {
	return func() backoff.BackOff {
		return backoff.WithMaxRetries(&backoff.ZeroBackOff{}, max)
	}
}

func TestBuildPackages_RBE(t *testing.T) {
	workspace := t.TempDir()
	execRoot := t.TempDir()
	binDir := filepath.Join(execRoot, "bazel-out", "k8-fastbuild", "bin", "app")
	require.NoError(t, os.MkdirAll(binDir, 0755))

	macTmp := t.TempDir()
	winTmp := t.TempDir()
	pkgs := []*pkgSpec{
		{
			bazelPlatform: "@rules_go//go/toolchain:darwin_amd64",
			cipdPlatform:  "mac-amd64",
			tmpDir:        macTmp,
		},
		{
			bazelPlatform: "@rules_go//go/toolchain:windows_amd64",
			cipdPlatform:  "windows-amd64",
			tmpDir:        winTmp,
		},
	}

	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mockRun := &exec.CommandCollector{}
		mockRun.SetDelegateRun(func(ctx context.Context, cmd *exec.Command) error {
			require.Equal(t, "bazelisk", cmd.Name)
			require.Equal(t, workspace, cmd.Dir)
			switch cmd.Args[0] {
			case "info":
				_, err := cmd.Stdout.Write([]byte(execRoot + "\n"))
				return err
			case "build":
				if slices.Contains(cmd.Args, "--platforms=@rules_go//go/toolchain:darwin_amd64") {
					return os.WriteFile(filepath.Join(binDir, "app"), []byte("mac-binary"), 0755)
				}
				if slices.Contains(cmd.Args, "--platforms=@rules_go//go/toolchain:windows_amd64") {
					// Leave the previous platform's "app" file in place to verify
					// only the files reported by cquery are copied to winTmp.
					return os.WriteFile(filepath.Join(binDir, "app.exe"), []byte("win-binary"), 0755)
				}
			case "cquery":
				if cmd.Stderr != nil {
					_, _ = cmd.Stderr.Write([]byte("INFO: Analyzed target //app:app\n"))
				}
				if slices.Contains(cmd.Args, "--platforms=@rules_go//go/toolchain:darwin_amd64") {
					_, err := cmd.Stdout.Write([]byte("bazel-out/k8-fastbuild/bin/app/app\n"))
					return err
				}
				if slices.Contains(cmd.Args, "--platforms=@rules_go//go/toolchain:windows_amd64") {
					_, err := cmd.Stdout.Write([]byte("bazel-out/k8-fastbuild/bin/app/app.exe\n"))
					return err
				}
			}
			return nil
		})
		ctx = exec.NewContext(ctx, mockRun.Run)

		bzl, err := bazel.New(ctx, workspace, "", bazel.BazelOptions{})
		require.NoError(t, err)
		defer bzl.Cleanup()

		err = buildPackages(ctx, bzl, []string{"//app:app"}, pkgs, true, noRetryBackOff)
		require.NoError(t, err)

		cmds := mockRun.Commands()
		require.Len(t, cmds, 5)
		require.Equal(t, []string{"info", "execution_root"}, cmds[0].Args)
		require.Equal(t, []string{
			"build",
			"--config=remote",
			"--sandbox_base=/dev/shm",
			"--google_default_credentials",
			"--platforms=@rules_go//go/toolchain:darwin_amd64",
			"//app:app",
		}, cmds[1].Args)
		require.Equal(t, []string{
			"cquery",
			"--config=remote",
			"--sandbox_base=/dev/shm",
			"--google_default_credentials",
			"--platforms=@rules_go//go/toolchain:darwin_amd64",
			"--output=files",
			"//app:app",
		}, cmds[2].Args)
		require.Equal(t, []string{
			"build",
			"--config=remote",
			"--sandbox_base=/dev/shm",
			"--google_default_credentials",
			"--platforms=@rules_go//go/toolchain:windows_amd64",
			"//app:app",
		}, cmds[3].Args)
		require.Equal(t, []string{
			"cquery",
			"--config=remote",
			"--sandbox_base=/dev/shm",
			"--google_default_credentials",
			"--platforms=@rules_go//go/toolchain:windows_amd64",
			"--output=files",
			"//app:app",
		}, cmds[4].Args)

		return nil
	})
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)

	// Verify each platform directory contains only its own outputs.
	macEntries, err := os.ReadDir(macTmp)
	require.NoError(t, err)
	require.Len(t, macEntries, 1)
	require.Equal(t, "app", macEntries[0].Name())
	macContent, err := os.ReadFile(filepath.Join(macTmp, "app"))
	require.NoError(t, err)
	require.Equal(t, "mac-binary", string(macContent))

	winEntries, err := os.ReadDir(winTmp)
	require.NoError(t, err)
	require.Len(t, winEntries, 1)
	require.Equal(t, "app.exe", winEntries[0].Name())
	winContent, err := os.ReadFile(filepath.Join(winTmp, "app.exe"))
	require.NoError(t, err)
	require.Equal(t, "win-binary", string(winContent))
}

func TestBuildPackages_EmptyCqueryOutput(t *testing.T) {
	workspace := t.TempDir()
	execRoot := t.TempDir()
	pkgs := []*pkgSpec{
		{
			bazelPlatform: "@rules_go//go/toolchain:linux_amd64",
			cipdPlatform:  "linux-amd64",
			tmpDir:        t.TempDir(),
		},
	}

	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mockRun := &exec.CommandCollector{}
		mockRun.SetDelegateRun(func(ctx context.Context, cmd *exec.Command) error {
			if cmd.Args[0] == "info" {
				_, err := cmd.Stdout.Write([]byte(execRoot + "\n"))
				return err
			}
			return nil
		})
		ctx = exec.NewContext(ctx, mockRun.Run)

		bzl, err := bazel.New(ctx, workspace, "", bazel.BazelOptions{})
		require.NoError(t, err)
		defer bzl.Cleanup()

		err = buildPackages(ctx, bzl, []string{"//app:app"}, pkgs, false, zeroDelayMaxRetries(2))
		require.ErrorContains(t, err, "no output files found")

		cmds := mockRun.Commands()
		require.Len(t, cmds, 3)
		require.Equal(t, []string{"build", "--platforms=@rules_go//go/toolchain:linux_amd64", "//app:app"}, cmds[1].Args)
		require.Equal(t, []string{"cquery", "--platforms=@rules_go//go/toolchain:linux_amd64", "--output=files", "//app:app"}, cmds[2].Args)
		return nil
	})
	require.Empty(t, res.Exceptions)
}

func TestBuildPackages_RetriesBazelFailures(t *testing.T) {
	workspace := t.TempDir()
	execRoot := t.TempDir()
	binDir := filepath.Join(execRoot, "bazel-out", "k8-fastbuild", "bin", "app")
	require.NoError(t, os.MkdirAll(binDir, 0755))

	linuxTmp := t.TempDir()
	pkgs := []*pkgSpec{
		{
			bazelPlatform: "@rules_go//go/toolchain:linux_amd64",
			cipdPlatform:  "linux-amd64",
			tmpDir:        linuxTmp,
		},
	}

	attempts := map[string]int{}
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mockRun := &exec.CommandCollector{}
		mockRun.SetDelegateRun(func(ctx context.Context, cmd *exec.Command) error {
			subCmd := cmd.Args[0]
			attempts[subCmd]++
			switch subCmd {
			case "info":
				if attempts[subCmd] == 1 {
					_, _ = cmd.Stdout.Write([]byte("/stale/exec/root\n"))
					_, _ = cmd.Stderr.Write([]byte("transient info error\n"))
					return errors.New("exit status 1")
				}
				_, err := cmd.Stdout.Write([]byte(execRoot + "\n"))
				return err
			case "build":
				if attempts[subCmd] == 1 {
					_, _ = cmd.Stderr.Write([]byte("transient RBE error\n"))
					return errors.New("exit status 1")
				}
				// Use 0555 permissions to match read-only Bazel outputs.
				return os.WriteFile(filepath.Join(binDir, "app"), []byte("linux-binary"), 0555)
			case "cquery":
				if attempts[subCmd] == 1 {
					_, _ = cmd.Stdout.Write([]byte("bazel-out/stale/partial"))
					_, _ = cmd.Stderr.Write([]byte("transient cquery error\n"))
					return errors.New("exit status 1")
				}
				_, err := cmd.Stdout.Write([]byte("bazel-out/k8-fastbuild/bin/app/app\n"))
				return err
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mockRun.Run)

		bzl, err := bazel.New(ctx, workspace, "", bazel.BazelOptions{})
		require.NoError(t, err)
		defer bzl.Cleanup()

		err = buildPackages(ctx, bzl, []string{"//app:app"}, pkgs, true, zeroDelayMaxRetries(2))
		require.NoError(t, err)

		require.Equal(t, map[string]int{
			"info":   2,
			"build":  2,
			"cquery": 2,
		}, attempts)
		return nil
	})
	require.Equal(t, td.StepResultSuccess, res.Result)
	require.Empty(t, res.Errors)
	require.Empty(t, res.Exceptions)

	content, err := os.ReadFile(filepath.Join(linuxTmp, "app"))
	require.NoError(t, err)
	require.Equal(t, "linux-binary", string(content))
}

func TestBuildPackages_RetryExhausted(t *testing.T) {
	workspace := t.TempDir()
	execRoot := t.TempDir()
	pkgs := []*pkgSpec{
		{
			bazelPlatform: "@rules_go//go/toolchain:linux_amd64",
			cipdPlatform:  "linux-amd64",
			tmpDir:        t.TempDir(),
		},
	}

	buildAttempts := 0
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		mockRun := &exec.CommandCollector{}
		mockRun.SetDelegateRun(func(ctx context.Context, cmd *exec.Command) error {
			switch cmd.Args[0] {
			case "info":
				_, err := cmd.Stdout.Write([]byte(execRoot + "\n"))
				return err
			case "build":
				buildAttempts++
				_, _ = cmd.Stderr.Write([]byte("persistent build failure\n"))
				return errors.New("exit status 1")
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mockRun.Run)

		bzl, err := bazel.New(ctx, workspace, "", bazel.BazelOptions{})
		require.NoError(t, err)
		defer bzl.Cleanup()

		err = buildPackages(ctx, bzl, []string{"//app:app"}, pkgs, true, zeroDelayMaxRetries(2))
		require.ErrorContains(t, err, "persistent build failure")
		require.Equal(t, 3, buildAttempts)
		return nil
	})
	require.Empty(t, res.Exceptions)
}

func TestBuildPackages_ContextCanceledStopsRetries(t *testing.T) {
	workspace := t.TempDir()
	execRoot := t.TempDir()
	pkgs := []*pkgSpec{
		{
			bazelPlatform: "@rules_go//go/toolchain:linux_amd64",
			cipdPlatform:  "linux-amd64",
			tmpDir:        t.TempDir(),
		},
	}

	buildAttempts := 0
	res := td.RunTestSteps(t, false, func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		mockRun := &exec.CommandCollector{}
		mockRun.SetDelegateRun(func(ctx context.Context, cmd *exec.Command) error {
			switch cmd.Args[0] {
			case "info":
				_, err := cmd.Stdout.Write([]byte(execRoot + "\n"))
				return err
			case "build":
				buildAttempts++
				cancel()
				return errors.New("exit status 1")
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mockRun.Run)

		bzl, err := bazel.New(ctx, workspace, "", bazel.BazelOptions{})
		require.NoError(t, err)
		defer bzl.Cleanup()

		longBackOff := func() backoff.BackOff {
			return backoff.NewConstantBackOff(time.Hour)
		}
		err = buildPackages(ctx, bzl, []string{"//app:app"}, pkgs, true, longBackOff)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, buildAttempts)
		return nil
	})
	require.Empty(t, res.Exceptions)
}

func TestDefaultBackOff(t *testing.T) {
	b, ok := defaultBackOff().(*backoff.ExponentialBackOff)
	require.True(t, ok)
	require.Equal(t, 5*time.Second, b.InitialInterval)
	require.Equal(t, 0.5, b.RandomizationFactor)
	require.Equal(t, 2.0, b.Multiplier)
	require.Equal(t, time.Minute, b.MaxInterval)
	require.Equal(t, 15*time.Minute, b.MaxElapsedTime)
	require.Equal(t, backoff.Stop, b.Stop)
	require.Equal(t, backoff.SystemClock, b.Clock)
}
