// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cd_metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/louhi"
	louhi_mocks "go.skia.org/infra/go/louhi/mocks"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/testutils"
)

func TestLouhiFlowCache_IncrementalAndResync(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ttc := now.TimeTravelingContext(context.Background(), t0)
	cache := newLouhiFlowCache()

	flowOld := &louhi.FlowExecution{
		ID:         "exec-old",
		FlowName:   "flow-old",
		CreatedAt:  t0.Add(-10 * 24 * time.Hour),
		FinishedAt: t0.Add(-10 * 24 * time.Hour),
		Result:     louhi.FlowResultSuccess,
	}
	flowExpiring := &louhi.FlowExecution{
		ID:         "exec-expiring",
		FlowName:   "flow-expiring",
		CreatedAt:  t0.Add(-flowExpiration + 5*time.Minute),
		FinishedAt: t0.Add(-flowExpiration + 5*time.Minute),
		Result:     louhi.FlowResultFailure,
	}
	flowExpired := &louhi.FlowExecution{
		ID:         "exec-expired",
		FlowName:   "flow-expired",
		CreatedAt:  t0.Add(-flowExpiration - time.Hour),
		FinishedAt: t0.Add(-flowExpiration - time.Minute),
		Result:     louhi.FlowResultFailure,
	}

	// 1. Initial seed queries full flowExpiration + overlapDuration window and
	// drops already-expired entries.
	db := &louhi_mocks.DB{}
	db.On("GetRecentFlowExecutions", testutils.AnyContext, t0.Add(-flowExpiration-overlapDuration), 1, true).Return(map[string][]*louhi.FlowExecution{
		"flow-old":      {flowOld},
		"flow-expiring": {flowExpiring},
		"flow-expired":  {flowExpired},
	}, nil).Once()

	got, err := cache.update(ttc, db)
	require.NoError(t, err)
	require.Equal(t, map[string]*louhi.FlowExecution{
		"flow-old":      flowOld,
		"flow-expiring": flowExpiring,
	}, got)
	db.AssertExpectations(t)

	// 2. Transient DB error leaves cache and poll timestamps untouched.
	ttc.SetTime(t0.Add(10 * time.Minute))
	db.On("GetRecentFlowExecutions", testutils.AnyContext, t0.Add(-overlapDuration), 1, true).Return(nil, errors.New("boom")).Once()
	_, err = cache.update(ttc, db)
	require.Error(t, err)
	db.AssertExpectations(t)

	// 3. Incremental tick queries since lastPoll - overlapDuration, merges
	// newer executions, keeps older valid entries, and prunes newly expired
	// entries.
	t1 := t0.Add(10 * time.Minute)
	flowNew := &louhi.FlowExecution{
		ID:         "exec-new",
		FlowName:   "flow-new",
		CreatedAt:  t1.Add(-time.Minute),
		FinishedAt: t1,
		Result:     louhi.FlowResultFailure,
	}
	flowOldUpdated := &louhi.FlowExecution{
		ID:         "exec-old-2",
		FlowName:   "flow-old",
		CreatedAt:  t1.Add(-2 * time.Minute),
		FinishedAt: t1.Add(-time.Minute),
		Result:     louhi.FlowResultFailure,
	}
	db.On("GetRecentFlowExecutions", testutils.AnyContext, t0.Add(-overlapDuration), 1, true).Return(map[string][]*louhi.FlowExecution{
		"flow-new": {flowNew},
		"flow-old": {flowOldUpdated},
	}, nil).Once()

	got, err = cache.update(ttc, db)
	require.NoError(t, err)
	require.Equal(t, map[string]*louhi.FlowExecution{
		"flow-old": flowOldUpdated,
		"flow-new": flowNew,
	}, got)
	db.AssertExpectations(t)

	// 4. After louhiFullResyncInterval, cache performs a full resync, replacing
	// stale/deleted entries.
	t2 := t0.Add(louhiFullResyncInterval)
	ttc.SetTime(t2)
	db.On("GetRecentFlowExecutions", testutils.AnyContext, t2.Add(-flowExpiration-overlapDuration), 1, true).Return(map[string][]*louhi.FlowExecution{
		"flow-new": {flowNew},
	}, nil).Once()

	got, err = cache.update(ttc, db)
	require.NoError(t, err)
	require.Equal(t, map[string]*louhi.FlowExecution{
		"flow-new": flowNew,
	}, got)
	db.AssertExpectations(t)
}
