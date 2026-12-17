// Copyright 2017 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package strategy

import (
	"fmt"

	"go.skia.org/infra/autoroll/go/revision"
)

const (
	ROLL_STRATEGY_BATCH = "batch"
	// TODO(rmistry): Rename to "batch of " + N_REVISIONS ?
	ROLL_STRATEGY_N_BATCH = "n_batch"
	ROLL_STRATEGY_SINGLE  = "single"

	// The number of Revisions to use in ROLL_STRATEGY_N_BATCH.
	N_REVISIONS = 5
)

// NextRollStrategy is an interface for modules which determine what the next
// roll Revision should be.
type NextRollStrategy interface {
	// Return the next roll revision, given the list of not-yet-rolled
	// Revisions in reverse chronological order. Returning nil implies that
	// we cannot create a roll; we are up to date, or there are no valid
	// revisions to roll.
	GetNextRollRev([]*revision.Revision) *revision.Revision
}

// batchSizeForLegacyStrategy maps a legacy strategy name to its historical
// batch size (0 means unlimited)
func batchSizeForLegacyStrategy(s string) int {
	switch s {
	case ROLL_STRATEGY_SINGLE:
		return 1
	case ROLL_STRATEGY_N_BATCH:
		return N_REVISIONS
	default:
		return 0
	}
}

// legacyStrategyForBatchSize maps a batch size back to a legacy strategy name
// so older backend instances can still parse StrategyChange during rollout
func legacyStrategyForBatchSize(batchSize int) string {
	switch {
	case batchSize <= 0:
		return ROLL_STRATEGY_BATCH
	case batchSize == 1:
		return ROLL_STRATEGY_SINGLE
	default:
		return ROLL_STRATEGY_N_BATCH
	}
}

// GetNextRollStrategy returns a NextRollStrategy for the given batch size
// (0 means unlimited).
func GetNextRollStrategy(batchSize int) (NextRollStrategy, error) {
	if batchSize < 0 {
		return nil, fmt.Errorf("Invalid batch size %d; must be >= 0", batchSize)
	}
	return StrategyBatchSize(batchSize), nil
}

// batchStrategy is a NextRollStrategy which rolls at most batchSize revisions
// (or all available revisions when batchSize == 0).
type batchStrategy struct {
	batchSize int
}

// See documentation for NextRollStrategy interface.
func (s *batchStrategy) GetNextRollRev(notRolled []*revision.Revision) *revision.Revision {
	// Revisions are listed in reverse chronological order. Restrict candidates
	// strictly to the oldest batchSize revisions so invalid revisions never
	// cause the roller to silently exceed the configured batch size.
	candidates := notRolled
	if s.batchSize > 0 && len(notRolled) > s.batchSize {
		candidates = notRolled[len(notRolled)-s.batchSize:]
	}
	for _, rev := range candidates {
		if rev.InvalidReason == "" {
			return rev
		}
	}
	return nil
}

// StrategyBatchSize returns a NextRollStrategy which rolls at most batchSize
// revisions (0 means unlimited).
func StrategyBatchSize(batchSize int) NextRollStrategy {
	return &batchStrategy{batchSize: batchSize}
}

// StrategyBatch returns a NextRollStrategy which always rolls to HEAD of a given branch.
func StrategyBatch() NextRollStrategy {
	return StrategyBatchSize(0)
}

// StrategyNBatch returns a NextRollStrategy which always rolls to maximum N Revisions of a
// given branch.
func StrategyNBatch() NextRollStrategy {
	return StrategyBatchSize(N_REVISIONS)
}

// StrategySingle returns a NextRollStrategy which rolls toward HEAD of a given branch,
// one Revision at a time.
func StrategySingle() NextRollStrategy {
	return StrategyBatchSize(1)
}
