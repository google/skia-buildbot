// Copyright 2024 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/swarming"
	"go.skia.org/infra/pinpoint/go/backends"
	"go.skia.org/infra/pinpoint/go/run_benchmark"
	"go.skia.org/infra/pinpoint/go/workflows"

	"github.com/stretchr/testify/require"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"
	"go.temporal.io/sdk/testsuite"
)

var mockCas = &apipb.CASReference{
	CasInstance: "fake-instance",
	Digest: &apipb.Digest{
		Hash:      "fake-hash",
		SizeBytes: 123,
	},
}

func TestRunBenchmark_GivenSuccessfulRun_ShouldReturnCas(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const fakeTaskID = "fake-task"
	const state = run_benchmark.State(swarming.TASK_STATE_COMPLETED)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, fakeTaskID).Return(mockCas, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID,
		Status: state,
		CAS:    mockCas,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmark_GivenUnsuccessfulRun_ShouldNotReturnCas(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const fakeTaskID = "fake-task"
	const state = run_benchmark.State(swarming.TASK_STATE_BOT_DIED)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID,
		Status: state,
		CAS:    nil,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmark_ReturnsNoResource_TriesAgain(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const (
		fakeTaskID1       = "fake-task"
		fakeTaskID2       = "fake-task2"
		state_no_resource = run_benchmark.State(swarming.TASK_STATE_NO_RESOURCE)
		state_completed   = run_benchmark.State(swarming.TASK_STATE_COMPLETED)
	)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID1, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID1).Return(state_no_resource, nil).Once()
	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID2, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID2).Return(state_completed, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID2).Return(state_completed, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, fakeTaskID2).Return(mockCas, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID2,
		Status: state_completed,
		CAS:    mockCas,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmark_ReturnsNoResourceTooManyTimes_ErrorsOut(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const (
		fakeTaskID        = "fake-task"
		state_no_resource = run_benchmark.State(swarming.TASK_STATE_NO_RESOURCE)
	)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID, nil).Times(maxRetry)
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID).Return(state_no_resource, nil).Times(maxRetry)
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID).Return(state_no_resource, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID,
		Status: state_no_resource,
		CAS:    nil,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmarkPairwise_HappyPath_ReturnsCAS(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	p1 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	p2 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	mockTaskID1, mockTaskID2 := "fake-task1", "fake-task2"
	state := run_benchmark.State(swarming.TASK_STATE_COMPLETED)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(mockTaskID1, nil).Once()
	env.OnActivity(rba.WaitTaskAcceptedActivity, mock.Anything, mockTaskID1).Return(state, nil).Once()
	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(mockTaskID2, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, mockTaskID1).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, mockTaskID2).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, mockTaskID1).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, mockTaskID2).Return(state, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, mockTaskID1).Return(mockCas, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, mockTaskID2).Return(mockCas, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkPairwiseWorkflow, p1, p2, workflows.LeftThenRight)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.PairwiseTestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	assert.EqualExportedValues(t, workflows.PairwiseTestRun{
		FirstTestRun: &workflows.TestRun{
			TaskID: mockTaskID1,
			Status: state,
			CAS:    mockCas,
		},
		SecondTestRun: &workflows.TestRun{
			TaskID: mockTaskID2,
			Status: state,
			CAS:    mockCas,
		},
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmarkPairwise_NoResources_ReturnsError(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	p1 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	p2 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	mockTaskID1 := "fake-task1"
	noResourceState := run_benchmark.State(swarming.TASK_STATE_NO_RESOURCE)
	expectedErr := skerr.Fmt("Failed to wait for task %s to be accepted", mockTaskID1)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(mockTaskID1, nil).Once()
	env.OnActivity(rba.WaitTaskAcceptedActivity, mock.Anything, mockTaskID1).Return(noResourceState, expectedErr).Times(int(runBenchmarkPendingActivityOption.RetryPolicy.MaximumAttempts))

	env.ExecuteWorkflow(RunBenchmarkPairwiseWorkflow, p1, p2, workflows.RightThenLeft)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	var result *workflows.PairwiseTestRun
	require.Error(t, env.GetWorkflowResult(&result))
	assert.Nil(t, result)
	env.AssertExpectations(t)
}

func TestRunBenchmark_GivenBenchmarkFailure_ShouldReturnCas(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const fakeTaskID = "fake-task"
	const state = run_benchmark.State(backends.RunBenchmarkFailure)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, fakeTaskID).Return(mockCas, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID,
		Status: state,
		CAS:    mockCas,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmarkPairwise_Failure_ReturnsCAS(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	p1 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	p2 := &RunBenchmarkParams{Dimensions: map[string]string{"value": "bot-123"}}
	mockTaskID1, mockTaskID2 := "fake-task1", "fake-task2"
	stateCompleted := run_benchmark.State(swarming.TASK_STATE_COMPLETED)
	stateFailure := run_benchmark.State(backends.RunBenchmarkFailure)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(mockTaskID1, nil).Once()
	env.OnActivity(rba.WaitTaskAcceptedActivity, mock.Anything, mockTaskID1).Return(stateCompleted, nil).Once()
	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(mockTaskID2, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, mockTaskID1).Return(stateCompleted, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, mockTaskID2).Return(stateFailure, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, mockTaskID1).Return(stateCompleted, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, mockTaskID2).Return(stateFailure, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, mockTaskID1).Return(mockCas, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, mockTaskID2).Return(mockCas, nil).Once()

	env.ExecuteWorkflow(RunBenchmarkPairwiseWorkflow, p1, p2, workflows.LeftThenRight)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.PairwiseTestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	assert.EqualExportedValues(t, workflows.PairwiseTestRun{
		FirstTestRun: &workflows.TestRun{
			TaskID: mockTaskID1,
			Status: stateCompleted,
			CAS:    mockCas,
		},
		SecondTestRun: &workflows.TestRun{
			TaskID: mockTaskID2,
			Status: stateFailure,
			CAS:    mockCas,
		},
		Permutation: workflows.LeftThenRight,
	}, *result)
	env.AssertExpectations(t)
}

func TestRunBenchmark_GivenBenchmarkFailureAndCasError_ShouldReturnNilCas(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var rba *RunBenchmarkActivity
	const fakeTaskID = "fake-task"
	const state = run_benchmark.State(backends.RunBenchmarkFailure)

	env.OnActivity(rba.ScheduleTaskActivity, mock.Anything, mock.Anything).Return(fakeTaskID, nil).Once()
	env.OnActivity(rba.WaitTaskPendingActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.WaitTaskFinishedActivity, mock.Anything, fakeTaskID).Return(state, nil).Once()
	env.OnActivity(rba.RetrieveTestCASActivity, mock.Anything, fakeTaskID).Return(nil, skerr.Fmt("retrieve cas failed"))

	env.ExecuteWorkflow(RunBenchmarkWorkflow, &RunBenchmarkParams{})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result *workflows.TestRun
	require.NoError(t, env.GetWorkflowResult(&result))
	require.EqualExportedValues(t, workflows.TestRun{
		TaskID: fakeTaskID,
		Status: state,
		CAS:    nil,
	}, *result)
	env.AssertExpectations(t)
}

func TestPendingPollInterval_DoublesUpToMax(t *testing.T) {
	assert.Equal(t, 15*time.Second, pendingPollInterval(0))
	assert.Equal(t, 30*time.Second, pendingPollInterval(1))
	assert.Equal(t, 60*time.Second, pendingPollInterval(2))
	assert.Equal(t, 60*time.Second, pendingPollInterval(1000))
}

func TestPendingPollInterval_LongestWait_StaysUnderHeartbeatTimeout(t *testing.T) {
	// WaitTaskPendingActivity only heartbeats between polls.
	longestWait := pendingPollMaxInterval + pendingPollMaxInterval/10
	assert.Less(t, longestWait, runBenchmarkPendingActivityOption.HeartbeatTimeout)
}

func TestWithJitter_StaysWithinTenPercent(t *testing.T) {
	for i := 0; i < 1000; i++ {
		d := withJitter(time.Minute)
		assert.GreaterOrEqual(t, d, 54*time.Second)
		assert.LessOrEqual(t, d, 66*time.Second)
	}
}

func TestSleepCtx_ContextCanceled_ReturnsEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := sleepCtx(ctx, time.Hour)

	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), time.Second)
}

func TestSleepCtx_ContextActive_WaitsFullDuration(t *testing.T) {
	start := time.Now()
	err := sleepCtx(context.Background(), 10*time.Millisecond)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 10*time.Millisecond)
}
