// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package firestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/firestore/testutils"
	"go.skia.org/infra/go/louhi"
)

func setup(t *testing.T) (context.Context, louhi.DB, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	c, cleanup := testutils.NewClientForTesting(ctx, t)
	d := newDBWithClient(ctx, c)
	return ctx, d, func() {
		cancel()
		cleanup()
	}
}

func TestFirestoreDB_PutGet(t *testing.T) {
	ctx, db, cleanup := setup(t)
	defer cleanup()
	startTs := time.Unix(1667570100, 0).UTC()
	finishTs := time.Unix(1667570500, 0).UTC()
	fe := &louhi.FlowExecution{
		Artifacts:        []string{"artifact-1"},
		Build:            "helloworld",
		CreatedAt:        startTs,
		FinishedAt:       finishTs,
		FlowName:         "my flow",
		FlowID:           "my-flow-123",
		GeneratedCLs:     []string{"skia-review/12345"},
		GitBranch:        "main",
		GitCommit:        "abc123",
		ID:               "456",
		Images:           []string{"gcr.io/skia-public/helloworld"},
		Link:             "https://flows/456",
		LouhiExecutionID: "louhi-exec-456",
		LouhiFlowID:      "generic-louhi-uuid",
		LouhiFlowName:    "Generic buildbot",
		ModifiedAt:       finishTs,
		ProjectID:        "my-project",
		Result:           louhi.FlowResultSuccess,
		SourceCL:         "skia-review/54321",
		StartedBy:        "Louhi",
		TriggerType:      louhi.TriggerTypeCommit,
	}
	require.NoError(t, db.PutFlowExecution(ctx, fe))
	actual, err := db.GetFlowExecution(ctx, fe.ID)
	require.NoError(t, err)
	require.Equal(t, fe, actual)

	byLouhiID, err := db.GetFlowExecutionByLouhiID(ctx, fe.LouhiExecutionID)
	require.NoError(t, err)
	require.Equal(t, fe, byLouhiID)

	// Non-existent IDs return nil without error.
	missing, err := db.GetFlowExecution(ctx, "does-not-exist")
	require.NoError(t, err)
	require.Nil(t, missing)

	// GetFlowExecutionByLouhiID queries only LouhiExecutionID and does not
	// fall back to primary ID.
	pending := &louhi.FlowExecution{
		CreatedAt:   startTs,
		FlowName:    "pending flow",
		ID:          "pending-exec-789",
		ModifiedAt:  startTs,
		ProjectID:   "my-project",
		Result:      louhi.FlowResultPending,
		TriggerType: louhi.TriggerTypePubSub,
	}
	require.NoError(t, db.PutFlowExecution(ctx, pending))
	gotPending, err := db.GetFlowExecution(ctx, pending.ID)
	require.NoError(t, err)
	require.Equal(t, pending, gotPending)

	byLouhiMiss, err := db.GetFlowExecutionByLouhiID(ctx, pending.ID)
	require.NoError(t, err)
	require.Nil(t, byLouhiMiss)

	require.NoError(t, db.DeleteFlowExecution(ctx, pending.ID))
	deleted, err := db.GetFlowExecution(ctx, pending.ID)
	require.NoError(t, err)
	require.Nil(t, deleted)

	// Duplicate LouhiExecutionID returns an error.
	dup := &louhi.FlowExecution{
		CreatedAt:        startTs,
		FlowName:         "my flow",
		ID:               "dup-456",
		LouhiExecutionID: fe.LouhiExecutionID,
		ModifiedAt:       startTs,
	}
	require.NoError(t, db.PutFlowExecution(ctx, dup))
	_, err = db.GetFlowExecutionByLouhiID(ctx, fe.LouhiExecutionID)
	require.Error(t, err)
}

func TestFirestoreDB_GetRecentFlowExecutions(t *testing.T) {
	ctx, db, cleanup := setup(t)
	defer cleanup()
	startTs := time.Unix(1667570100, 0).UTC()
	finishTs := time.Unix(1667570500, 0).UTC()
	// This is an execution of a previous revision of the flow. Note that the
	// flow name is the same as the other executions, while the flow ID differs.
	fe0 := &louhi.FlowExecution{
		CreatedAt:   startTs.Add(-time.Hour),
		FinishedAt:  finishTs.Add(-time.Hour),
		FlowName:    "my flow",
		FlowID:      "my-flow-original",
		GitBranch:   "main",
		GitCommit:   "123abc",
		ID:          "123",
		Link:        "https://flows/123",
		ModifiedAt:  finishTs.Add(-time.Hour),
		ProjectID:   "my-project",
		Result:      louhi.FlowResultFailure,
		SourceCL:    "skia-review/54321",
		StartedBy:   "Louhi",
		TriggerType: louhi.TriggerTypeCommit,
	}
	// Last finished execution of the most recent revision of the flow.
	fe1 := &louhi.FlowExecution{
		Artifacts:    []string{"artifact-1"},
		CreatedAt:    startTs,
		FinishedAt:   finishTs,
		FlowName:     "my flow",
		FlowID:       "my-flow-123",
		GeneratedCLs: []string{"skia-review/12345"},
		GitBranch:    "main",
		GitCommit:    "abc123",
		ID:           "456",
		Link:         "https://flows/456",
		ModifiedAt:   finishTs,
		ProjectID:    "my-project",
		Result:       louhi.FlowResultSuccess,
		SourceCL:     "skia-review/54321",
		StartedBy:    "Louhi",
		TriggerType:  louhi.TriggerTypeCommit,
	}
	// Unfinished execution; skipped when finishedOnly is true.
	fe2 := &louhi.FlowExecution{
		CreatedAt:   startTs.Add(time.Hour),
		FinishedAt:  finishTs.Add(time.Hour),
		FlowName:    "my flow",
		FlowID:      "my-flow-123",
		GitBranch:   "main",
		GitCommit:   "def456",
		ID:          "919",
		Link:        "https://flows/919",
		ModifiedAt:  finishTs.Add(time.Hour),
		ProjectID:   "my-project",
		Result:      louhi.FlowResultUnknown,
		SourceCL:    "skia-review/54321",
		StartedBy:   "Louhi",
		TriggerType: louhi.TriggerTypeCommit,
	}
	// Pending execution triggered by skia-cd; skipped when finishedOnly is true.
	fe3 := &louhi.FlowExecution{
		CreatedAt:   startTs.Add(2 * time.Hour),
		FlowName:    "my flow",
		FlowID:      "my-flow-123",
		GitBranch:   "main",
		GitCommit:   "789ghi",
		ID:          "pending-999",
		ModifiedAt:  startTs.Add(2 * time.Hour),
		ProjectID:   "my-project",
		Result:      louhi.FlowResultPending,
		StartedBy:   louhi.FormatSkiaCDStartedBy("pending-999"),
		TriggerType: louhi.TriggerTypePubSub,
	}
	require.NoError(t, db.PutFlowExecution(ctx, fe0))
	require.NoError(t, db.PutFlowExecution(ctx, fe1))
	require.NoError(t, db.PutFlowExecution(ctx, fe2))
	require.NoError(t, db.PutFlowExecution(ctx, fe3))

	// Limit 1 with finishedOnly returns only the latest finished run.
	latest, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 1, true)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		fe1.FlowName: {fe1},
	}, latest)

	// GetRecentFlowExecutions includes pending and unfinished runs across
	// historical FlowIDs, sorted newest-first and capped by limitPerFlow.
	recent, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 3, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		fe1.FlowName: {fe3, fe2, fe1},
	}, recent)

	recentAll, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 10, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		fe1.FlowName: {fe3, fe2, fe1, fe0},
	}, recentAll)

	// since filters out executions created before the cutoff.
	recentSince, err := db.GetRecentFlowExecutions(ctx, startTs, 10, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		fe1.FlowName: {fe3, fe2, fe1},
	}, recentSince)

	recentEmpty, err := db.GetRecentFlowExecutions(ctx, startTs.Add(3*time.Hour), 10, false)
	require.NoError(t, err)
	require.Empty(t, recentEmpty)
}

func TestFirestoreDB_EmptyLookupAndValidation(t *testing.T) {
	ctx, db, cleanup := setup(t)
	defer cleanup()
	now := time.Unix(1667570100, 0).UTC()
	pending1 := &louhi.FlowExecution{
		CreatedAt:   now,
		FlowName:    "my flow",
		FlowID:      "my-flow-1",
		ID:          "pending-1",
		ModifiedAt:  now,
		Result:      louhi.FlowResultPending,
		StartedBy:   louhi.FormatSkiaCDStartedBy("pending-1"),
		TriggerType: louhi.TriggerTypePubSub,
	}
	pending2 := &louhi.FlowExecution{
		CreatedAt:   now.Add(time.Minute),
		FlowName:    "my flow",
		FlowID:      "my-flow-1",
		ID:          "pending-2",
		ModifiedAt:  now.Add(time.Minute),
		Result:      louhi.FlowResultPending,
		StartedBy:   louhi.FormatSkiaCDStartedBy("pending-2"),
		TriggerType: louhi.TriggerTypePubSub,
	}
	require.NoError(t, db.PutFlowExecution(ctx, pending1))
	require.NoError(t, db.PutFlowExecution(ctx, pending2))

	for _, badID := range []string{"", ".", "..", "bad/id"} {
		require.Error(t, db.PutFlowExecution(ctx, &louhi.FlowExecution{ID: badID}))
		got, err := db.GetFlowExecution(ctx, badID)
		require.NoError(t, err)
		require.Nil(t, got)
		require.Error(t, db.DeleteFlowExecution(ctx, badID))
	}

	got, err := db.GetFlowExecutionByLouhiID(ctx, "")
	require.NoError(t, err)
	require.Nil(t, got)

	_, err = db.GetRecentFlowExecutions(ctx, time.Time{}, 0, false)
	require.Error(t, err)
	_, err = db.GetRecentFlowExecutions(ctx, time.Time{}, -5, false)
	require.Error(t, err)
}

func TestFirestoreDB_CrossInstanceIsolation(t *testing.T) {
	ctx1, db1, cleanup1 := setup(t)
	defer cleanup1()
	ctx2, db2, cleanup2 := setup(t)
	defer cleanup2()

	now := time.Unix(1667570100, 0).UTC()
	fe1 := &louhi.FlowExecution{
		CreatedAt:        now,
		FlowName:         "flow-instance-1",
		FlowID:           "flow-shared",
		GitCommit:        "commit-1",
		ID:               "shared-id",
		LouhiExecutionID: "shared-louhi-id",
		ModifiedAt:       now,
		Result:           louhi.FlowResultSuccess,
	}
	fe2 := &louhi.FlowExecution{
		CreatedAt:        now,
		FlowName:         "flow-instance-2",
		FlowID:           "flow-shared",
		GitCommit:        "commit-2",
		ID:               "shared-id",
		LouhiExecutionID: "shared-louhi-id",
		ModifiedAt:       now,
		Result:           louhi.FlowResultFailure,
	}
	require.NoError(t, db1.PutFlowExecution(ctx1, fe1))
	require.NoError(t, db2.PutFlowExecution(ctx2, fe2))

	got1, err := db1.GetFlowExecution(ctx1, "shared-id")
	require.NoError(t, err)
	require.Equal(t, fe1, got1)

	got1ByLouhi, err := db1.GetFlowExecutionByLouhiID(ctx1, "shared-louhi-id")
	require.NoError(t, err)
	require.Equal(t, fe1, got1ByLouhi)

	recent1, err := db1.GetRecentFlowExecutions(ctx1, time.Time{}, 5, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		"flow-instance-1": {fe1},
	}, recent1)

	got2, err := db2.GetFlowExecution(ctx2, "shared-id")
	require.NoError(t, err)
	require.Equal(t, fe2, got2)

	got2ByLouhi, err := db2.GetFlowExecutionByLouhiID(ctx2, "shared-louhi-id")
	require.NoError(t, err)
	require.Equal(t, fe2, got2ByLouhi)

	recent2, err := db2.GetRecentFlowExecutions(ctx2, time.Time{}, 5, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		"flow-instance-2": {fe2},
	}, recent2)
}

func TestFirestoreDB_GetRecentFlowExecutionsEdgeCases(t *testing.T) {
	ctx, db, cleanup := setup(t)
	defer cleanup()

	ts := time.Unix(1667570100, 0).UTC()
	// Flow with only pending/unfinished executions.
	onlyPending := &louhi.FlowExecution{
		CreatedAt:  ts,
		FlowName:   "pending-only",
		FlowID:     "flow-pending-only",
		ID:         "exec-pending",
		ModifiedAt: ts,
		Result:     louhi.FlowResultPending,
	}
	// Execution with empty FlowName should be skipped by GetRecentFlowExecutions.
	unnamed := &louhi.FlowExecution{
		CreatedAt:  ts,
		FlowID:     "flow-unnamed",
		ID:         "exec-unnamed",
		ModifiedAt: ts,
		Result:     louhi.FlowResultSuccess,
	}
	// Two executions of the same flow with identical CreatedAt to verify ID tie-breaking.
	tieB := &louhi.FlowExecution{
		CreatedAt:  ts,
		FlowName:   "tie-flow",
		FlowID:     "flow-tie-2",
		ID:         "exec-b",
		ModifiedAt: ts,
		Result:     louhi.FlowResultSuccess,
	}
	tieA := &louhi.FlowExecution{
		CreatedAt:  ts,
		FlowName:   "tie-flow",
		FlowID:     "flow-tie-1",
		ID:         "exec-a",
		ModifiedAt: ts,
		Result:     louhi.FlowResultSuccess,
	}
	require.NoError(t, db.PutFlowExecution(ctx, onlyPending))
	require.NoError(t, db.PutFlowExecution(ctx, unnamed))
	require.NoError(t, db.PutFlowExecution(ctx, tieB))
	require.NoError(t, db.PutFlowExecution(ctx, tieA))

	latest, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 1, true)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		"tie-flow": {tieA},
	}, latest)

	recent, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 5, false)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		"pending-only": {onlyPending},
		"tie-flow":     {tieA, tieB},
	}, recent)
}

func TestFirestoreDB_GenericBuildsIsolatedByFlowName(t *testing.T) {
	ctx, db, cleanup := setup(t)
	defer cleanup()

	ts := time.Unix(1667570100, 0).UTC()
	statusFail := &louhi.FlowExecution{
		Build:            "status",
		CreatedAt:        ts,
		FinishedAt:       ts.Add(time.Minute),
		FlowID:           "buildbot:status",
		FlowName:         "buildbot/status",
		ID:               "exec-status-1",
		Images:           []string{"gcr.io/skia-public/status"},
		LouhiExecutionID: "louhi-1",
		LouhiFlowID:      "generic-flow-uuid",
		LouhiFlowName:    "Generic buildbot",
		ModifiedAt:       ts.Add(time.Minute),
		Result:           louhi.FlowResultFailure,
	}
	hello1 := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        ts.Add(2 * time.Minute),
		FinishedAt:       ts.Add(3 * time.Minute),
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		ID:               "exec-hello-1",
		Images:           []string{"gcr.io/skia-public/helloworld"},
		LouhiExecutionID: "louhi-2",
		LouhiFlowID:      "generic-flow-uuid",
		LouhiFlowName:    "Generic buildbot",
		ModifiedAt:       ts.Add(3 * time.Minute),
		Result:           louhi.FlowResultSuccess,
	}
	hello2 := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        ts.Add(4 * time.Minute),
		FinishedAt:       ts.Add(5 * time.Minute),
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		ID:               "exec-hello-2",
		Images:           []string{"gcr.io/skia-public/helloworld"},
		LouhiExecutionID: "louhi-3",
		LouhiFlowID:      "generic-flow-uuid",
		LouhiFlowName:    "Generic buildbot",
		ModifiedAt:       ts.Add(5 * time.Minute),
		Result:           louhi.FlowResultSuccess,
	}
	require.NoError(t, db.PutFlowExecution(ctx, statusFail))
	require.NoError(t, db.PutFlowExecution(ctx, hello1))
	require.NoError(t, db.PutFlowExecution(ctx, hello2))

	latest, err := db.GetRecentFlowExecutions(ctx, time.Time{}, 1, true)
	require.NoError(t, err)
	require.Equal(t, map[string][]*louhi.FlowExecution{
		"buildbot/status":     {statusFail},
		"buildbot/helloworld": {hello2},
	}, latest)
}
