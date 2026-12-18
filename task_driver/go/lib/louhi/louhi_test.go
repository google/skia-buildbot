// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package louhi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/task_driver/go/td"
)

func TestTaskID(t *testing.T) {
	id, err := TaskID("5660155978317824")
	require.NoError(t, err)
	assert.Equal(t, "louhi-5660155978317824", id)

	id, err = TaskID("  exec-123  ")
	require.NoError(t, err)
	assert.Equal(t, "louhi-exec-123", id)

	for _, invalid := range []string{"", "   ", "exec#123"} {
		_, err := TaskID(invalid)
		require.Error(t, err, "expected error for %q", invalid)
	}
}

func TestBuildStageRunOptions(t *testing.T) {
	opts, err := BuildStageRunOptions(StageRunOptions{
		ProjectID:      " skia-swarming-bots-internal ",
		ExecutionID:    " 5660155978317824 ",
		LouhiProjectID: " 6316342352543744 ",
		FlowName:       " Build Foo ",
		StageName:      " build-bazel ",
	})
	require.NoError(t, err)
	assert.Equal(t, "skia-swarming-bots-internal", opts.ProjectID)
	assert.Equal(t, "louhi-5660155978317824", opts.TaskID)
	assert.Equal(t, "build-bazel", opts.TaskName)
	assert.Empty(t, opts.Output)
	assert.Equal(t, td.StepIDRoot, opts.ParentStepID)
	assert.Equal(t, &td.RunProperties{
		LouhiExecutionID: "5660155978317824",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build Foo",
	}, opts.Properties)
	require.NoError(t, opts.Properties.Validate())

	valid := StageRunOptions{
		ProjectID:      "skia-swarming-bots-internal",
		ExecutionID:    "exec-123",
		LouhiProjectID: "6316342352543744",
		FlowName:       "Build Foo",
		StageName:      "build-bazel",
	}

	missingProject := valid
	missingProject.ProjectID = "   "
	_, err = BuildStageRunOptions(missingProject)
	require.Error(t, err)

	missingExec := valid
	missingExec.ExecutionID = ""
	_, err = BuildStageRunOptions(missingExec)
	require.Error(t, err)

	missingLouhiProject := valid
	missingLouhiProject.LouhiProjectID = ""
	_, err = BuildStageRunOptions(missingLouhiProject)
	require.Error(t, err)

	missingFlow := valid
	missingFlow.FlowName = ""
	_, err = BuildStageRunOptions(missingFlow)
	require.Error(t, err)

	missingStage := valid
	missingStage.StageName = ""
	_, err = BuildStageRunOptions(missingStage)
	require.Error(t, err)
}
