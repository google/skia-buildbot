// Copyright 2024 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	buildbucketpb "go.chromium.org/luci/buildbucket/proto"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/swarming"
	"go.skia.org/infra/pinpoint/go/backends"
	"go.skia.org/infra/pinpoint/go/common"
	"go.skia.org/infra/pinpoint/go/run_benchmark"
	"go.skia.org/infra/pinpoint/go/workflows"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// generateTestRuns generates a test runs data
//
// It returns the expected runs, and a channel that was buffered to send to mocked workflow.
func generateTestRuns(chart string, c int, chartExpectedValues *workflows.TestResults) (trs []*workflows.TestRun, rc chan *workflows.TestRun) {
	rc = make(chan *workflows.TestRun, c)
	trs = make([]*workflows.TestRun, c)
	trs[0] = &workflows.TestRun{
		Status: run_benchmark.State(backends.RunBenchmarkFailure),
		CAS:    mockCas,
	}
	rc <- &workflows.TestRun{
		Status: run_benchmark.State(backends.RunBenchmarkFailure),
		CAS:    mockCas,
	}
	for i := 1; i < c; i++ {
		trs[i] = &workflows.TestRun{
			Status: run_benchmark.State(swarming.TASK_STATE_COMPLETED),
			CAS:    mockCas,
			Values: map[string][]float64{
				chart: chartExpectedValues.Values[chart],
			},
		}
		rc <- &workflows.TestRun{
			Status: run_benchmark.State(swarming.TASK_STATE_COMPLETED),
			CAS:    mockCas,
		}
	}

	return trs, rc
}

func TestSingleCommitRunner_GivenValidInput_ShouldReturnValues(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	b := &workflows.Build{
		ID:     int64(1234),
		Status: buildbucketpb.Status_SUCCESS,
	}
	const iterations, chart = 5, "fake-chart"
	fakeChartValues := &workflows.TestResults{
		Values: map[string][]float64{
			chart: {1, 2, 3, 4},
		},
	}
	trs, rc := generateTestRuns(chart, iterations, fakeChartValues)

	env.RegisterWorkflowWithOptions(BuildWorkflow, workflow.RegisterOptions{Name: workflows.BuildChrome})
	env.RegisterWorkflowWithOptions(RunBenchmarkWorkflow, workflow.RegisterOptions{Name: workflows.RunBenchmark})

	env.OnWorkflow(workflows.BuildChrome, mock.Anything, mock.Anything).Return(b, nil).Once()
	env.OnWorkflow(workflows.RunBenchmark, mock.Anything, mock.Anything).Return(func(ctx workflow.Context, b *RunBenchmarkParams) (*workflows.TestRun, error) {
		return <-rc, nil
	}).Times(iterations)
	// TestRun with RunBenchmarkFailure status will not collect data
	env.OnActivity(CollectValuesActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(fakeChartValues, nil).Times(iterations - 1)

	env.ExecuteWorkflow(SingleCommitRunner, &SingleCommitRunnerParams{
		BotConfig:      "linux-perf",
		Iterations:     int32(iterations),
		Chart:          chart,
		CombinedCommit: &common.CombinedCommit{},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var cr *CommitRun
	require.NoError(t, env.GetWorkflowResult(&cr))
	require.NotNil(t, cr)
	require.Equal(t, *b, *cr.Build)
	require.Equal(t, trs, cr.Runs)
	env.AssertExpectations(t)
}

func TestSingleCommitRunner_WithExtraArgs_ShouldPassToRunBenchmark(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	b := &workflows.Build{
		ID:     int64(1234),
		Status: buildbucketpb.Status_SUCCESS,
	}
	const iterations, chart = 2, "fake-chart"
	fakeChartValues := &workflows.TestResults{
		Values: map[string][]float64{
			chart: {1, 2},
		},
	}
	_, rc := generateTestRuns(chart, iterations, fakeChartValues)

	env.RegisterWorkflowWithOptions(BuildWorkflow, workflow.RegisterOptions{Name: workflows.BuildChrome})
	env.RegisterWorkflowWithOptions(RunBenchmarkWorkflow, workflow.RegisterOptions{Name: workflows.RunBenchmark})

	env.OnWorkflow(workflows.BuildChrome, mock.Anything, mock.Anything).Return(b, nil).Once()

	// Assert that the mock RunBenchmark child workflow is called with the expected ExtraArgs
	env.OnWorkflow(workflows.RunBenchmark, mock.Anything, mock.MatchedBy(func(params *RunBenchmarkParams) bool {
		return len(params.ExtraArgs) == 2 && params.ExtraArgs[0] == "--custom-arg" && params.ExtraArgs[1] == "value"
	})).Return(func(ctx workflow.Context, b *RunBenchmarkParams) (*workflows.TestRun, error) {
		return <-rc, nil
	}).Times(iterations)

	env.OnActivity(CollectValuesActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(fakeChartValues, nil).Times(iterations - 1)

	env.ExecuteWorkflow(SingleCommitRunner, &SingleCommitRunnerParams{
		BotConfig:      "linux-perf",
		Iterations:     int32(iterations),
		Chart:          chart,
		CombinedCommit: &common.CombinedCommit{},
		ExtraArgs:      []string{"--custom-arg", "value"},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}

func TestAllValues_GivenNilValues_ReturnsNonNilValues(t *testing.T) {
	const chart = "chart"
	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{
				Values: map[string][]float64{
					chart: {1.0, 2.0, 3.0},
				},
			},
			{},
			{
				Values: map[string][]float64{
					chart: {4.0, 5.0, 6.0},
				},
			},
		},
	}
	actual := cr.AllValues(chart)
	assert.Equal(t, []float64{1.0, 2.0, 3.0, 4.0, 5.0, 6.0}, actual)
}

func TestGetBotDimensions_GivenValidInput_ShouldReturnBotDimensions(t *testing.T) {
	freeBots := []string{
		"build-h1-device0",
		"build-h1-device1",
		"build-h1-device2",
		"build-h1-device3",
		"build-h1-device4",
	}

	type args struct {
		finishedIteration int32
		iteration         int32
	}

	wantDevice1 := map[string]string{
		"key":   "id",
		"value": "build-h1-device1",
	}

	wantDevice2 := map[string]string{
		"key":   "id",
		"value": "build-h1-device2",
	}

	wantDevice4 := map[string]string{
		"key":   "id",
		"value": "build-h1-device4",
	}

	tests := []struct {
		name string
		args args
		want map[string]string
	}{
		{
			name: "The first round of commit run with no finished iteration",
			args: args{0, 1},
			want: wantDevice1,
		},
		{
			name: "Commit run total iteration number smaller than bot number",
			args: args{1, 3},
			want: wantDevice4,
		},
		{
			name: "Commit run total iteration number larger than bot number",
			args: args{4, 8},
			want: wantDevice2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getBotDimension(tt.args.finishedIteration, tt.args.iteration, freeBots)
			assert.Equal(t, tt.want, got, "Test case %s failed!", tt.name)
		})
	}
}

func TestGetBotDimensions_GivenInValidInput_ShouldNotReturnBotDimensions(t *testing.T) {
	gotBotDimensionsWithNilBotList := getBotDimension(1, 2, nil)
	assert.Nil(t, gotBotDimensionsWithNilBotList)

	gotBotDimensionsWithEmptyBotList := getBotDimension(1, 2, make([]string, 0))
	assert.Nil(t, gotBotDimensionsWithEmptyBotList)
}

func TestGetSwarmingStatus_GivenNilRuns_ReturnsEmpty(t *testing.T) {
	test := func(name string, cr CommitRun) {
		t.Run(name, func(t *testing.T) {
			status := cr.GetSwarmingStatus()
			assert.Empty(t, status)
		})
	}
	var cr CommitRun
	test("CommitRun is nil", cr)

	cr = CommitRun{
		Runs: nil,
	}
	test("CommitRun.Runs is nil", cr)

	cr = CommitRun{
		Runs: []*workflows.TestRun{},
	}
	test("CommitRun.Runs is empty", cr)
}

func TestSingleCommitRunner_MissingCAS_SkipsValueCollection(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	b := &workflows.Build{
		ID:     int64(1234),
		Status: buildbucketpb.Status_SUCCESS,
	}
	expectedRun := &workflows.TestRun{
		TaskID: "task-completed-no-cas",
		Status: run_benchmark.State(swarming.TASK_STATE_COMPLETED),
		CAS:    nil,
	}

	env.RegisterWorkflowWithOptions(BuildWorkflow, workflow.RegisterOptions{Name: workflows.BuildChrome})
	env.RegisterWorkflowWithOptions(RunBenchmarkWorkflow, workflow.RegisterOptions{Name: workflows.RunBenchmark})

	env.OnWorkflow(workflows.BuildChrome, mock.Anything, mock.Anything).Return(b, nil).Once()
	env.OnWorkflow(workflows.RunBenchmark, mock.Anything, mock.Anything).Return(expectedRun, nil).Once()

	env.ExecuteWorkflow(SingleCommitRunner, &SingleCommitRunnerParams{
		BotConfig:      "linux-perf",
		Iterations:     1,
		Chart:          "fake-chart",
		CombinedCommit: &common.CombinedCommit{},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var cr *CommitRun
	require.NoError(t, env.GetWorkflowResult(&cr))
	require.NotNil(t, cr)
	require.Equal(t, []*workflows.TestRun{expectedRun}, cr.Runs)
	env.AssertExpectations(t)
}

type fakePerfValuesClient struct {
	res        *workflows.TestResults
	err        error
	closeCount int
}

func (f *fakePerfValuesClient) Close() error {
	f.closeCount++
	return nil
}

func (f *fakePerfValuesClient) ReadValuesByChart(context.Context, string, string, []*apipb.CASReference, string) (*workflows.TestResults, error) {
	return f.res, f.err
}

func (f *fakePerfValuesClient) ReadValuesForAllCharts(context.Context, string, []*apipb.CASReference, string) (*workflows.TestResults, error) {
	return f.res, f.err
}

func TestCollectValues_ClosesClientOnSuccessAndError(t *testing.T) {
	run := &workflows.TestRun{
		CAS: &apipb.CASReference{
			CasInstance: "projects/chrome-swarming/instances/default_instance",
		},
	}

	t.Run("success closes client", func(t *testing.T) {
		expected := &workflows.TestResults{Values: map[string][]float64{"chart": {1.5}}}
		fake := &fakePerfValuesClient{res: expected}
		var dialedInstance string

		got, err := collectValues(context.Background(), run, "bench", "chart", "", func(_ context.Context, instance string) (perfValuesClient, error) {
			dialedInstance = instance
			return fake, nil
		})

		require.NoError(t, err)
		assert.Equal(t, expected, got)
		assert.Equal(t, run.CAS.CasInstance, dialedInstance)
		assert.Equal(t, 1, fake.closeCount)
	})

	t.Run("read error closes client", func(t *testing.T) {
		readErr := errors.New("read failed")
		fake := &fakePerfValuesClient{err: readErr}

		got, err := collectValues(context.Background(), run, "bench", "chart", "", func(_ context.Context, _ string) (perfValuesClient, error) {
			return fake, nil
		})

		require.ErrorIs(t, err, readErr)
		assert.Nil(t, got)
		assert.Equal(t, 1, fake.closeCount)
	})

	t.Run("dial error returns wrapped error", func(t *testing.T) {
		dialErr := errors.New("dial failed")

		got, err := collectValues(context.Background(), run, "bench", "chart", "", func(_ context.Context, _ string) (perfValuesClient, error) {
			return nil, skerr.Wrap(dialErr)
		})

		require.ErrorIs(t, err, dialErr)
		assert.Nil(t, got)
	})

	t.Run("nil run or nil CAS returns error without dialing", func(t *testing.T) {
		dialCalls := 0
		dial := func(_ context.Context, _ string) (perfValuesClient, error) {
			dialCalls++
			return nil, nil
		}

		got, err := collectValues(context.Background(), nil, "bench", "chart", "", dial)
		require.ErrorContains(t, err, "no CAS reference")
		assert.Nil(t, got)

		got, err = collectValues(context.Background(), &workflows.TestRun{}, "bench", "chart", "", dial)
		require.ErrorContains(t, err, "no CAS reference")
		assert.Nil(t, got)
		assert.Zero(t, dialCalls)
	})
}

func TestCollectAllValues_ClosesClientOnSuccessAndError(t *testing.T) {
	run := &workflows.TestRun{
		CAS: &apipb.CASReference{
			CasInstance: "projects/chrome-swarming/instances/default_instance",
		},
	}

	t.Run("success closes client", func(t *testing.T) {
		expected := &workflows.TestResults{Values: map[string][]float64{"chart": {2.5}}}
		fake := &fakePerfValuesClient{res: expected}

		got, err := collectAllValues(context.Background(), run, "bench", "", func(_ context.Context, _ string) (perfValuesClient, error) {
			return fake, nil
		})

		require.NoError(t, err)
		assert.Equal(t, expected, got)
		assert.Equal(t, 1, fake.closeCount)
	})

	t.Run("read error closes client", func(t *testing.T) {
		readErr := errors.New("read failed")
		fake := &fakePerfValuesClient{err: readErr}

		got, err := collectAllValues(context.Background(), run, "bench", "", func(_ context.Context, _ string) (perfValuesClient, error) {
			return fake, nil
		})

		require.ErrorIs(t, err, readErr)
		assert.Nil(t, got)
		assert.Equal(t, 1, fake.closeCount)
	})

	t.Run("nil run or nil CAS returns error without dialing", func(t *testing.T) {
		dialCalls := 0
		dial := func(_ context.Context, _ string) (perfValuesClient, error) {
			dialCalls++
			return nil, nil
		}

		got, err := collectAllValues(context.Background(), nil, "bench", "", dial)
		require.ErrorContains(t, err, "no CAS reference")
		assert.Nil(t, got)

		got, err = collectAllValues(context.Background(), &workflows.TestRun{}, "bench", "", dial)
		require.ErrorContains(t, err, "no CAS reference")
		assert.Nil(t, got)
		assert.Zero(t, dialCalls)
	})
}

// runSingleCommitRunnerAndGetPeakRuns runs SingleCommitRunner with mocked
// benchmark runs that each take a minute, and returns the highest number of runs
// that were in flight at the same time.
func runSingleCommitRunnerAndGetPeakRuns(t *testing.T, iterations, maxConcurrentRuns int32) int32 {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	b := &workflows.Build{
		ID:     int64(1234),
		Status: buildbucketpb.Status_SUCCESS,
	}
	var inFlight, peak atomic.Int32

	env.RegisterWorkflowWithOptions(BuildWorkflow, workflow.RegisterOptions{Name: workflows.BuildChrome})
	env.RegisterWorkflowWithOptions(RunBenchmarkWorkflow, workflow.RegisterOptions{Name: workflows.RunBenchmark})

	env.OnWorkflow(workflows.BuildChrome, mock.Anything, mock.Anything).Return(b, nil).Once()
	env.OnWorkflow(workflows.RunBenchmark, mock.Anything, mock.Anything).Return(func(ctx workflow.Context, _ *RunBenchmarkParams) (*workflows.TestRun, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		if err := workflow.Sleep(ctx, time.Minute); err != nil {
			return nil, skerr.Wrap(err)
		}
		// No CAS output, so SingleCommitRunner skips value collection.
		return &workflows.TestRun{Status: run_benchmark.State(swarming.TASK_STATE_COMPLETED)}, nil
	}).Times(int(iterations))

	env.ExecuteWorkflow(SingleCommitRunner, &SingleCommitRunnerParams{
		BotConfig:         "linux-perf",
		Iterations:        iterations,
		MaxConcurrentRuns: maxConcurrentRuns,
		CombinedCommit:    &common.CombinedCommit{},
	})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var cr *CommitRun
	require.NoError(t, env.GetWorkflowResult(&cr))
	require.Len(t, cr.Runs, int(iterations))
	env.AssertExpectations(t)
	return peak.Load()
}

func TestSingleCommitRunner_WithMaxConcurrentRuns_CapsRunsInFlight(t *testing.T) {
	assert.Equal(t, int32(3), runSingleCommitRunnerAndGetPeakRuns(t, 10, 3))
}

func TestSingleCommitRunner_WithoutMaxConcurrentRuns_StartsAllRunsAtOnce(t *testing.T) {
	assert.Equal(t, int32(10), runSingleCommitRunnerAndGetPeakRuns(t, 10, 0))
}
