// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"

	"go.skia.org/infra/go/swarming"
	"go.skia.org/infra/pinpoint/go/backends/mocks"
	"go.skia.org/infra/pinpoint/go/workflows"
)

func TestGetAllSampleValues_ClosesClientOnSuccessAndError(t *testing.T) {
	casRef := &apipb.CASReference{
		CasInstance: "projects/chrome-swarming/instances/default_instance",
		Digest:      &apipb.Digest{Hash: "abc", SizeBytes: 12},
	}

	t.Run("success closes client", func(t *testing.T) {
		sc := mocks.NewSwarmingClient(t)
		sc.On("GetStatus", mock.Anything, "task-1").Return(swarming.TASK_STATE_COMPLETED, nil).Once()
		sc.On("GetCASOutput", mock.Anything, "task-1").Return(casRef, nil).Once()

		fakeCAS := &fakePerfValuesClient{
			res: &workflows.TestResults{
				Values: map[string][]float64{
					"chartA": {1.0, 2.0},
				},
			},
		}
		var dialedInstance string

		task := &TestResult{WorkflowID: "wf-1", SwarmingTaskID: "task-1", Benchmark: "speedometer3"}
		got, err := getAllSampleValues(context.Background(), "speedometer3", task, sc, func(_ context.Context, instance string) (perfValuesClient, error) {
			dialedInstance = instance
			return fakeCAS, nil
		})

		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "chartA", got[0].Chart)
		assert.Equal(t, []float64{1.0, 2.0}, got[0].SampleValues)
		assert.Equal(t, casRef.CasInstance, dialedInstance)
		assert.Equal(t, 1, fakeCAS.closeCount)
	})

	t.Run("read error closes client", func(t *testing.T) {
		sc := mocks.NewSwarmingClient(t)
		sc.On("GetStatus", mock.Anything, "task-2").Return(swarming.TASK_STATE_COMPLETED, nil).Once()
		sc.On("GetCASOutput", mock.Anything, "task-2").Return(casRef, nil).Once()

		readErr := errors.New("cas read failed")
		fakeCAS := &fakePerfValuesClient{err: readErr}

		task := &TestResult{WorkflowID: "wf-1", SwarmingTaskID: "task-2", Benchmark: "speedometer3"}
		got, err := getAllSampleValues(context.Background(), "speedometer3", task, sc, func(_ context.Context, _ string) (perfValuesClient, error) {
			return fakeCAS, nil
		})

		require.ErrorIs(t, err, readErr)
		assert.Nil(t, got)
		assert.Equal(t, 1, fakeCAS.closeCount)
	})
}
