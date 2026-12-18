// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package td

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/skerr"
)

func TestCopyRunProperties(t *testing.T) {
	p := &RunProperties{
		Local:            true,
		SwarmingBot:      "bot",
		SwarmingServer:   "server",
		SwarmingTask:     "task",
		LouhiExecutionID: "exec-123",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build My App",
	}
	assertdeep.Copy(t, p, p.Copy())
}

func TestRunPropertiesValidate(t *testing.T) {
	require.NoError(t, (&RunProperties{Local: true}).Validate())
	require.NoError(t, (&RunProperties{
		SwarmingBot:    "bot",
		SwarmingServer: "https://chromium-swarm.appspot.com",
		SwarmingTask:   "task1",
	}).Validate())
	require.NoError(t, (&RunProperties{
		LouhiExecutionID: "exec-123",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build My App",
	}).Validate())

	require.EqualError(t, skerr.Unwrap((&RunProperties{
		Local:            true,
		LouhiExecutionID: "exec-123",
	}).Validate()), "Louhi properties must be empty for local runs!")
	require.EqualError(t, skerr.Unwrap((&RunProperties{
		LouhiProjectID: "6316342352543744",
		LouhiFlowName:  "Build My App",
	}).Validate()), "LouhiExecutionID is required for Louhi runs!")
	require.EqualError(t, skerr.Unwrap((&RunProperties{
		LouhiExecutionID: "exec-123",
		LouhiFlowName:    "Build My App",
	}).Validate()), "LouhiProjectID is required for Louhi runs!")
	require.EqualError(t, skerr.Unwrap((&RunProperties{
		LouhiExecutionID: "exec-123",
		LouhiProjectID:   "6316342352543744",
	}).Validate()), "LouhiFlowName is required for Louhi runs!")
	require.EqualError(t, skerr.Unwrap((&RunProperties{
		LouhiExecutionID: "exec-123",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build My App",
		SwarmingBot:      "bot",
	}).Validate()), "Swarming properties must be empty for Louhi runs!")
	require.EqualError(t, skerr.Unwrap((&RunProperties{
		SwarmingServer: "server",
		SwarmingTask:   "task",
	}).Validate()), "SwarmingBot is required for non-local runs!")
}

func TestStartRunWithOptions(t *testing.T) {
	// Missing RunProperties fails.
	_, err := StartRunWithOptions(context.Background(), RunOptions{})
	require.EqualError(t, skerr.Unwrap(err), "RunProperties are required.")

	// Local run without ProjectID does not require ADC, generates a task ID,
	// and preserves the parent context's exec RunFn.
	ranCustomExec := false
	baseCtx := exec.NewContext(context.Background(), func(_ context.Context, _ *exec.Command) error {
		ranCustomExec = true
		return nil
	})
	ctx, err := StartRunWithOptions(baseCtx, RunOptions{
		TaskName:   "local-test",
		Output:     "-",
		Properties: &RunProperties{Local: true},
	})
	require.NoError(t, err)
	require.NotEmpty(t, getCtx(ctx).run.taskId)
	require.NoError(t, exec.Run(ctx, &exec.Command{Name: "true"}))
	require.True(t, ranCustomExec)
	EndRun(ctx)

	// ParentStepID starts a child step under ParentStepID rather than StepIDRoot,
	// takes precedence over EnvVarWrappedStepID, writes a valid ReportReceiver
	// report, and nests sub-steps under that child step.
	t.Setenv(EnvVarWrappedStepID, "ignored-wrapped-step")
	reportPath := filepath.Join(t.TempDir(), "report.json")
	ctx, err = StartRunWithOptions(context.Background(), RunOptions{
		TaskName:     "build-bazel",
		Output:       reportPath,
		ParentStepID: StepIDRoot,
		Properties:   &RunProperties{Local: true},
	})
	require.NoError(t, err)
	stageStep := getCtx(ctx).step
	require.NotEqual(t, StepIDRoot, stageStep.Id)
	require.NotEqual(t, "ignored-wrapped-step", stageStep.Id)
	require.Equal(t, StepIDRoot, stageStep.Parent)
	require.Equal(t, "build-bazel", stageStep.Name)
	var childParent string
	require.NoError(t, Do(ctx, Props("sub-step"), func(subCtx context.Context) error {
		childParent = getCtx(subCtx).step.Parent
		return nil
	}))
	require.Equal(t, stageStep.Id, childParent)
	EndRun(ctx)

	b, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	var report StepReport
	require.NoError(t, json.Unmarshal(b, &report))
	require.Equal(t, stageStep.Id, report.Id)
	require.Equal(t, StepIDRoot, report.Parent)
	require.Equal(t, "build-bazel", report.Name)
	require.Equal(t, StepResultSuccess, report.Result)
	require.Len(t, report.Steps, 1)
	require.Equal(t, "sub-step", report.Steps[0].Name)
	require.Equal(t, stageStep.Id, report.Steps[0].Parent)
	require.Equal(t, StepResultSuccess, report.Steps[0].Result)

	// ParentStepID with '#' is rejected.
	_, err = StartRunWithOptions(context.Background(), RunOptions{
		TaskName:     "build-bazel",
		ParentStepID: "bad#parent",
		Properties:   &RunProperties{Local: true},
	})
	require.EqualError(t, skerr.Unwrap(err), "Parent step ID must not contain '#'.")

	// Non-local Louhi run requires ProjectID, valid TaskID without '#', and TaskName.
	louhiProps := &RunProperties{
		LouhiExecutionID: "exec-123",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build My App",
	}
	_, err = StartRunWithOptions(context.Background(), RunOptions{
		TaskID:     "louhi-exec-123",
		TaskName:   "build-bazel",
		Properties: louhiProps,
	})
	require.EqualError(t, skerr.Unwrap(err), "Project ID is required.")
	_, err = StartRunWithOptions(context.Background(), RunOptions{
		ProjectID:  "skia-swarming-bots-internal",
		TaskName:   "build-bazel",
		Properties: louhiProps,
	})
	require.EqualError(t, skerr.Unwrap(err), "Task ID is required.")
	_, err = StartRunWithOptions(context.Background(), RunOptions{
		ProjectID:  "skia-swarming-bots-internal",
		TaskID:     "louhi-exec#123",
		TaskName:   "build-bazel",
		Properties: louhiProps,
	})
	require.EqualError(t, skerr.Unwrap(err), "Task ID must not contain '#'.")
	_, err = StartRunWithOptions(context.Background(), RunOptions{
		ProjectID:  "skia-swarming-bots-internal",
		TaskID:     "louhi-exec-123",
		Properties: louhiProps,
	})
	require.EqualError(t, skerr.Unwrap(err), "Task name is required.")
}
