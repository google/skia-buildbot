// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package td_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/task_driver/go/td"
	"go.skia.org/infra/task_driver/go/td/mocks"
)

func TestNewRunWithParent_EmittedMessages(t *testing.T) {
	var msgs []*td.Message
	rec := mocks.NewReceiver(t)
	rec.On("HandleMessage", mock.AnythingOfType("*td.Message")).Run(func(args mock.Arguments) {
		msgs = append(msgs, args.Get(0).(*td.Message))
	}).Return(nil)
	rec.On("Close").Return(nil).Once()

	ctx := td.NewRunWithParentForTest(context.Background(), rec, "louhi-exec-1", "build-bazel", td.StepIDRoot, "stage-step-1", &td.RunProperties{
		LouhiExecutionID: "exec-1",
		LouhiProjectID:   "6316342352543744",
		LouhiFlowName:    "Build My App",
	})
	require.NoError(t, td.Do(ctx, td.Props("sub-step"), func(context.Context) error { return nil }))
	td.EndRun(ctx)

	require.Len(t, msgs, 5)
	require.Equal(t, td.MsgType_RunStarted, msgs[0].Type)
	require.Empty(t, msgs[0].StepId)
	require.Equal(t, td.MsgType_StepStarted, msgs[1].Type)
	require.Equal(t, "stage-step-1", msgs[1].StepId)
	require.Equal(t, td.StepIDRoot, msgs[1].Step.Parent)
	require.Equal(t, td.MsgType_StepStarted, msgs[2].Type)
	require.Equal(t, "stage-step-1", msgs[2].Step.Parent)
	require.Equal(t, td.MsgType_StepFinished, msgs[3].Type)
	require.Equal(t, msgs[2].StepId, msgs[3].StepId)
	require.Equal(t, td.MsgType_StepFinished, msgs[4].Type)
	require.Equal(t, "stage-step-1", msgs[4].StepId)
	for _, m := range msgs {
		require.NotEqual(t, td.StepIDRoot, m.StepId)
	}
}
