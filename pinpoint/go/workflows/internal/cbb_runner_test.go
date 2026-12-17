// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"go.skia.org/infra/go/swarming"
	"go.skia.org/infra/pinpoint/go/common"
	"go.skia.org/infra/pinpoint/go/run_benchmark"
	"go.skia.org/infra/pinpoint/go/workflows"
)

func TestCbbRunnerWorkflow_SetsMaxConcurrentRunsForEveryBenchmark(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	cbb := &CbbRunnerParams{
		Commit:    common.NewCombinedCommit(common.NewChromiumCommit("abc")),
		BotConfig: "mac-m4-mini-perf-cbb",
		Browser:   "chrome",
		Channel:   "stable",
	}

	env.RegisterWorkflowWithOptions(SingleCommitRunner, workflow.RegisterOptions{Name: workflows.SingleCommitRunner})
	env.OnActivity(ReadGitFileActivity, mock.Anything, mock.Anything, mock.Anything).Return(
		[]byte(`{"browser": "chrome", "channel": "stable", "platform": "mac", "version": "1.2.3.4"}`), nil,
	).Once()
	env.OnWorkflow(workflows.SingleCommitRunner, mock.Anything, mock.Anything).Return(
		func(_ workflow.Context, p *SingleCommitRunnerParams) (*CommitRun, error) {
			assert.Equal(t, int32(cbbMaxConcurrentRuns), p.MaxConcurrentRuns, "benchmark %s", p.Benchmark)

			// Every run succeeds, so the workflow accepts the results.
			runs := make([]*workflows.TestRun, p.Iterations)
			for i := range runs {
				runs[i] = &workflows.TestRun{
					Status: run_benchmark.State(swarming.TASK_STATE_COMPLETED),
					Values: map[string][]float64{"score": {1}},
				}
			}
			return &CommitRun{
				Build: &workflows.Build{BuildParams: workflows.BuildParams{Commit: p.CombinedCommit}},
				Runs:  runs,
			}, nil
		},
	).Times(len(setupBenchmarks(cbb)))

	env.ExecuteWorkflow(CbbRunnerWorkflow, cbb)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}
