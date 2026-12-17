// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package strategy

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/revision"
)

func TestStrategyBatch(t *testing.T) {

	s := StrategyBatch()

	// No revisions to roll.
	require.Nil(t, s.GetNextRollRev(nil))
	require.Nil(t, s.GetNextRollRev([]*revision.Revision{}))

	// More than one revision available. We should choose the most recent.
	// Revisions are passed in reverse chronological order.
	testRevs := []*revision.Revision{
		{
			Id: "D",
		},
		{
			Id: "C",
		},
		{
			Id: "B",
		},
		{
			Id: "A",
		},
	}
	require.Equal(t, testRevs[0], s.GetNextRollRev(testRevs))

	// The most recent is not valid; we should choose the most recent valid
	// revision.
	testRevs[0].InvalidReason = "flu"
	require.Equal(t, testRevs[1], s.GetNextRollRev(testRevs))

	// No revisions are valid. We can't roll.
	for _, rev := range testRevs {
		rev.InvalidReason = "flu"
	}
	require.Nil(t, s.GetNextRollRev(testRevs))
}

func TestStrategyNBatch(t *testing.T) {

	s := StrategyNBatch()

	// No revisions to roll.
	require.Nil(t, s.GetNextRollRev(nil))
	require.Nil(t, s.GetNextRollRev([]*revision.Revision{}))

	// More than one revision available. We should choose the Nth (from the
	// end of the slice, since Revisions are passed in reverse chronological
	// order).
	testRevs := make([]*revision.Revision, 0, N_REVISIONS+2)
	for i := 0; i < N_REVISIONS+2; i++ {
		testRevs = append(testRevs, &revision.Revision{
			Id: fmt.Sprintf("%d", N_REVISIONS+2-i),
		})
	}
	nthIdx := len(testRevs) - N_REVISIONS
	require.Equal(t, testRevs[nthIdx], s.GetNextRollRev(testRevs))

	// The above Revision is not valid; we should choose the most recent
	// valid Revision *before* it.
	testRevs[nthIdx].InvalidReason = "flu"
	require.Equal(t, testRevs[nthIdx+1], s.GetNextRollRev(testRevs))

	// All N_REVISIONS oldest revisions are invalid while newer revisions are
	// valid. We must not exceed the batch size, so return nil.
	for i := nthIdx; i < len(testRevs); i++ {
		testRevs[i].InvalidReason = "flu"
	}
	require.Nil(t, s.GetNextRollRev(testRevs))

	// No revisions are valid. We can't roll.
	for _, rev := range testRevs {
		rev.InvalidReason = "flu"
	}
	require.Nil(t, s.GetNextRollRev(testRevs))
}

func TestStrategySingle(t *testing.T) {

	s := StrategySingle()

	// No revisions to roll.
	require.Nil(t, s.GetNextRollRev(nil))
	require.Nil(t, s.GetNextRollRev([]*revision.Revision{}))

	// More than one revision available. We should choose the oldest.
	// Revisions are passed in reverse chronological order.
	testRevs := []*revision.Revision{
		{
			Id: "D",
		},
		{
			Id: "C",
		},
		{
			Id: "B",
		},
		{
			Id: "A",
		},
	}
	require.Equal(t, testRevs[len(testRevs)-1], s.GetNextRollRev(testRevs))

	// The oldest revision is invalid. Do not skip past the batch size of 1 to
	// roll multiple commits at once.
	testRevs[len(testRevs)-1].InvalidReason = "flu"
	require.Nil(t, s.GetNextRollRev(testRevs))

	// No revisions are valid. We can't roll.
	for _, rev := range testRevs {
		rev.InvalidReason = "flu"
	}
	require.Nil(t, s.GetNextRollRev(testRevs))
}

func TestStrategyBatchSize(t *testing.T) {
	_, err := GetNextRollStrategy(-1)
	require.Error(t, err)

	makeRevs := func() []*revision.Revision {
		return []*revision.Revision{
			{Id: "E"},
			{Id: "D"},
			{Id: "C"},
			{Id: "B"},
			{Id: "A"},
		}
	}

	// Unlimited (0) selects newest valid revision.
	unlimited, err := GetNextRollStrategy(0)
	require.NoError(t, err)
	revs := makeRevs()
	require.Equal(t, revs[0], unlimited.GetNextRollRev(revs))

	// Custom batch size larger than not-rolled list selects newest valid.
	large, err := GetNextRollStrategy(10)
	require.NoError(t, err)
	require.Equal(t, revs[0], large.GetNextRollRev(revs))

	// Custom batch size of 3 restricts candidates to [C, B, A].
	s, err := GetNextRollStrategy(3)
	require.NoError(t, err)
	require.Equal(t, revs[2], s.GetNextRollRev(revs))

	revs[2].InvalidReason = "broken"
	require.Equal(t, revs[3], s.GetNextRollRev(revs))

	revs[3].InvalidReason = "broken"
	revs[4].InvalidReason = "broken"
	// E and D are valid, but outside the batch size window of 3.
	require.Nil(t, s.GetNextRollRev(revs))
}

func TestLegacyStrategyConversion(t *testing.T) {
	require.Equal(t, 0, batchSizeForLegacyStrategy(ROLL_STRATEGY_BATCH))
	require.Equal(t, N_REVISIONS, batchSizeForLegacyStrategy(ROLL_STRATEGY_N_BATCH))
	require.Equal(t, 1, batchSizeForLegacyStrategy(ROLL_STRATEGY_SINGLE))
	require.Equal(t, 0, batchSizeForLegacyStrategy(""))

	require.Equal(t, ROLL_STRATEGY_BATCH, legacyStrategyForBatchSize(0))
	require.Equal(t, ROLL_STRATEGY_SINGLE, legacyStrategyForBatchSize(1))
	require.Equal(t, ROLL_STRATEGY_N_BATCH, legacyStrategyForBatchSize(2))
	require.Equal(t, ROLL_STRATEGY_N_BATCH, legacyStrategyForBatchSize(N_REVISIONS))
	require.Equal(t, ROLL_STRATEGY_N_BATCH, legacyStrategyForBatchSize(20))
}
