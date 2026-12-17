// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package strategy

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/datastore"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/ds"
	"go.skia.org/infra/go/ds/testutil"
)

// TestGetHistory verifies that we correctly track strategy history.
func TestGetHistory(t *testing.T) {
	ctx := context.Background()
	testutil.InitDatastore(t, ds.KIND_AUTOROLL_STRATEGY)

	// Create the StrategyHistory.
	rollerName := "test-roller"
	sh, err := NewDatastoreStrategyHistory(ctx, rollerName)
	require.NoError(t, err)

	// Use this function for checking expectations.
	check := func(e, a *StrategyChange) {
		require.Equal(t, e.Strategy, a.Strategy)
		require.Equal(t, e.BatchSize, a.BatchSize)
		require.Equal(t, e.Message, a.Message)
		require.Equal(t, e.Roller, a.Roller)
		require.Equal(t, e.User, a.User)
	}
	checkGetHistory := func(expect []*StrategyChange, sh StrategyHistory) {
		actual, _, err := sh.GetHistory(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, len(expect), len(actual))
		for i, e := range expect {
			check(e, actual[i])
		}
	}

	// Should be empty initially.
	require.Nil(t, sh.CurrentStrategy())

	// Set the initial strategy.
	expect := map[string][]*StrategyChange{}
	setStrategyAndCheck := func(sc *StrategyChange) {
		require.NoError(t, sh.Add(ctx, sc.BatchSize, sc.User, sc.Message))
		require.Equal(t, sc.BatchSize, sh.CurrentStrategy().BatchSize)
		require.Equal(t, sc.Strategy, sh.CurrentStrategy().Strategy)
		expect[sc.Roller] = append([]*StrategyChange{sc}, expect[sc.Roller]...)
		checkGetHistory(expect[sc.Roller], sh)
	}

	// Set the initial strategy.
	sc0 := &StrategyChange{
		Message:   "Setting initial strategy.",
		Strategy:  ROLL_STRATEGY_BATCH,
		BatchSize: 0,
		Roller:    rollerName,
		User:      "AutoRoll Bot",
	}
	setStrategyAndCheck(sc0)

	// Change the strategy to single.
	setStrategyAndCheck(&StrategyChange{
		Message:   "Stop the presses!",
		Roller:    rollerName,
		Strategy:  ROLL_STRATEGY_SINGLE,
		BatchSize: 1,
		User:      "test@google.com",
	})

	// Change to a custom batch size.
	setStrategyAndCheck(&StrategyChange{
		Message:   "Roll 20 at a time",
		Roller:    rollerName,
		Strategy:  ROLL_STRATEGY_N_BATCH,
		BatchSize: 20,
		User:      "test@google.com",
	})

	// Change back to unlimited.
	setStrategyAndCheck(&StrategyChange{
		Message:   "Resume!",
		Roller:    rollerName,
		Strategy:  ROLL_STRATEGY_BATCH,
		BatchSize: 0,
		User:      "test@google.com",
	})

	// Create a new StrategyHistory for a different roller. Ensure that we
	// don't get the two mixed up.
	rollerName2 := "test-roller-2"
	sh2, err := NewDatastoreStrategyHistory(ctx, rollerName2)
	require.NoError(t, err)

	sc0_2 := &StrategyChange{
		Message:   "Setting initial strategy.",
		Strategy:  ROLL_STRATEGY_SINGLE,
		BatchSize: 1,
		Roller:    rollerName2,
		User:      "AutoRoll Bot",
	}
	require.Nil(t, sh2.CurrentStrategy())
	require.NoError(t, sh2.Add(ctx, sc0_2.BatchSize, sc0_2.User, sc0_2.Message))
	check(sc0_2, sh2.CurrentStrategy())
	expect[rollerName2] = []*StrategyChange{sc0_2}
	checkGetHistory(expect[rollerName2], sh2)

	require.NoError(t, sh.Update(ctx))
	require.NoError(t, sh2.Update(ctx))

	checkGetHistory(expect[rollerName], sh)
	checkGetHistory(expect[rollerName2], sh2)

	// Negative batch sizes are rejected
	require.Error(t, sh.Add(ctx, -1, "test@google.com", "invalid"))

	// Add a bunch of strategy changes and check pagination.
	for i := 0; i < StrategyHistoryLength*2; i++ {
		require.NoError(t, sh.Add(ctx, 0, "test@google.com", fmt.Sprintf("Strategy change %d", i)))
	}
	history, nextOffset, err := sh.GetHistory(ctx, 0)
	require.NoError(t, err)
	require.Len(t, history, StrategyHistoryLength)
	require.Equal(t, StrategyHistoryLength, nextOffset)
	history, nextOffset, err = sh.GetHistory(ctx, nextOffset)
	require.NoError(t, err)
	require.Len(t, history, StrategyHistoryLength)
	require.Equal(t, StrategyHistoryLength*2, nextOffset)
	history, nextOffset, err = sh.GetHistory(ctx, nextOffset)
	require.NoError(t, err)
	require.Len(t, history, 4)
	require.Equal(t, 0, nextOffset)
}

// TestStrategyChangePropertyLoadSaver verifies that StrategyChange ignores
// unknown datastore properties during rolling schema upgrades while preserving
// type-mismatch errors on known fields and round-tripping all struct fields
func TestStrategyChangePropertyLoadSaver(t *testing.T) {
	ctx := context.Background()
	testutil.InitDatastore(t, ds.KIND_AUTOROLL_STRATEGY)

	ts := time.Date(2026, 12, 15, 12, 34, 56, 0, time.UTC)
	putEntity := func(t *testing.T, src interface{}) *datastore.Key {
		t.Helper()
		key := ds.NewKey(ds.KIND_AUTOROLL_STRATEGY)
		key.Parent = fakeAncestor()
		key, err := ds.DS.Put(ctx, key, src)
		require.NoError(t, err)
		return key
	}

	t.Run("round_trip_all_fields", func(t *testing.T) {
		require.Equal(t, 6, reflect.TypeOf(StrategyChange{}).NumField(),
			"update StrategyChange.Load and this test when changing fields")
		// BatchSize 20 differs from N_REVISIONS so dropping batch_size in Load
		// cannot be masked by legacy Strategy backfill
		want := &StrategyChange{
			Message:   "round-trip message",
			Strategy:  ROLL_STRATEGY_N_BATCH,
			BatchSize: 20,
			Roller:    "roller-roundtrip",
			Time:      ts,
			User:      "user@google.com",
		}
		putEntity(t, want)

		sh, err := NewDatastoreStrategyHistory(ctx, want.Roller)
		require.NoError(t, err)
		require.Equal(t, want, sh.CurrentStrategy())
		hist, _, err := sh.GetHistory(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, []*StrategyChange{want}, hist)
	})

	t.Run("unknown_fields_ignored", func(t *testing.T) {
		const roller = "roller-unknown-fields"
		raw := datastore.PropertyList{
			{Name: "message", Value: "from newer binary"},
			{Name: "strategy", Value: ROLL_STRATEGY_N_BATCH},
			{Name: "batch_size", Value: int64(20)},
			{Name: "roller", Value: roller},
			{Name: "time", Value: ts},
			{Name: "user", Value: "new@google.com"},
			{Name: "future_field", Value: "ignored"},
		}
		putEntity(t, &raw)

		sh, err := NewDatastoreStrategyHistory(ctx, roller)
		require.NoError(t, err)
		want := &StrategyChange{
			Message:   "from newer binary",
			Strategy:  ROLL_STRATEGY_N_BATCH,
			BatchSize: 20,
			Roller:    roller,
			Time:      ts,
			User:      "new@google.com",
		}
		require.Equal(t, want, sh.CurrentStrategy())
		hist, _, err := sh.GetHistory(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, []*StrategyChange{want}, hist)
	})

	t.Run("missing_legacy_strategy_loaded", func(t *testing.T) {
		const roller = "roller-no-legacy-strategy"
		raw := datastore.PropertyList{
			{Name: "message", Value: "post-cleanup entity"},
			{Name: "batch_size", Value: int64(5)},
			{Name: "roller", Value: roller},
			{Name: "time", Value: ts},
			{Name: "user", Value: "new@google.com"},
			{Name: "future_field", Value: "ignored"},
		}
		putEntity(t, &raw)

		sh, err := NewDatastoreStrategyHistory(ctx, roller)
		require.NoError(t, err)
		want := &StrategyChange{
			Message:   "post-cleanup entity",
			Strategy:  "",
			BatchSize: 5,
			Roller:    roller,
			Time:      ts,
			User:      "new@google.com",
		}
		require.Equal(t, want, sh.CurrentStrategy())
		hist, _, err := sh.GetHistory(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, []*StrategyChange{want}, hist)
	})

	t.Run("known_field_type_mismatch_not_masked", func(t *testing.T) {
		const roller = "roller-type-mismatch"
		// Place unknown properties after bad known fields so a direct Load
		// call deterministically catches post-hoc error filtering
		raw := datastore.PropertyList{
			{Name: "message", Value: "corrupt strategy"},
			{Name: "strategy", Value: int64(42)},
			{Name: "batch_size", Value: int64(20)},
			{Name: "roller", Value: roller},
			{Name: "time", Value: ts},
			{Name: "user", Value: "corrupt@google.com"},
			{Name: "future_field", Value: "ignored"},
		}
		var direct StrategyChange
		err := direct.Load(raw)
		var directErr *datastore.ErrFieldMismatch
		require.ErrorAs(t, err, &directErr)
		require.Equal(t, "strategy", directErr.FieldName)
		require.Contains(t, directErr.Reason, "type mismatch")

		rawBadBatch := datastore.PropertyList{
			{Name: "message", Value: "corrupt batch_size"},
			{Name: "batch_size", Value: "twenty"},
			{Name: "roller", Value: roller},
			{Name: "time", Value: ts},
			{Name: "user", Value: "corrupt@google.com"},
			{Name: "future_field", Value: "ignored"},
		}
		var directBatch StrategyChange
		err = directBatch.Load(rawBadBatch)
		var batchErr *datastore.ErrFieldMismatch
		require.ErrorAs(t, err, &batchErr)
		require.Equal(t, "batch_size", batchErr.FieldName)
		require.Contains(t, batchErr.Reason, "type mismatch")

		key := putEntity(t, &raw)
		var got StrategyChange
		err = ds.DS.Get(ctx, key, &got)
		var fieldErr *datastore.ErrFieldMismatch
		require.ErrorAs(t, err, &fieldErr)
		require.Equal(t, "strategy", fieldErr.FieldName)
		require.Contains(t, fieldErr.Reason, "type mismatch")

		_, err = NewDatastoreStrategyHistory(ctx, roller)
		require.Error(t, err)
		require.ErrorContains(t, err, "type mismatch")
	})

	t.Run("save_writes_known_fields", func(t *testing.T) {
		const roller = "roller-dual-write-save"
		sh, err := NewDatastoreStrategyHistory(ctx, roller)
		require.NoError(t, err)
		require.NoError(t, sh.Add(ctx, 20, "user@google.com", "msg"))

		q := ds.NewQuery(ds.KIND_AUTOROLL_STRATEGY).Ancestor(fakeAncestor()).
			Filter("roller =", roller).Order("-time").Limit(1)
		var raws []datastore.PropertyList
		_, err = ds.DS.GetAll(ctx, q, &raws)
		require.NoError(t, err)
		require.Len(t, raws, 1)

		props := make(map[string]interface{}, len(raws[0]))
		names := make([]string, 0, len(raws[0]))
		for _, p := range raws[0] {
			names = append(names, p.Name)
			props[p.Name] = p.Value
		}
		wantNames := []string{"batch_size", "message", "roller", "strategy", "time", "user"}
		require.ElementsMatch(t, wantNames, names)
		require.Equal(t, int64(20), props["batch_size"])
		require.Equal(t, ROLL_STRATEGY_N_BATCH, props["strategy"])
	})
}

// TestLegacyMigration verifies that Update backfills BatchSize in datastore for
// legacy StrategyChange entries without overwriting explicit custom batch sizes,
// and that GetHistory backfills legacy history entries
func TestLegacyMigration(t *testing.T) {
	ctx := context.Background()
	testutil.InitDatastore(t, ds.KIND_AUTOROLL_STRATEGY)

	putLegacy := func(roller, strat string, ts time.Time) {
		key := ds.NewKey(ds.KIND_AUTOROLL_STRATEGY)
		key.Parent = fakeAncestor()
		// Write a true pre-BatchSize entity with only the 5 legacy properties
		raw := datastore.PropertyList{
			{Name: "message", Value: "legacy " + strat},
			{Name: "strategy", Value: strat},
			{Name: "roller", Value: roller},
			{Name: "time", Value: ts},
			{Name: "user", Value: "legacy@google.com"},
		}
		_, err := ds.DS.Put(ctx, key, &raw)
		require.NoError(t, err)
	}
	getLatestRaw := func(roller string) *StrategyChange {
		q := ds.NewQuery(ds.KIND_AUTOROLL_STRATEGY).Ancestor(fakeAncestor()).Filter("roller =", roller).Order("-time").Limit(1)
		var out []*StrategyChange
		_, err := ds.DS.GetAll(ctx, q, &out)
		require.NoError(t, err)
		require.Len(t, out, 1)
		return out[0]
	}

	t0 := time.Now().Add(-10 * time.Minute)

	// Roller 1: older legacy entries + latest legacy "single"
	putLegacy("roller-single", ROLL_STRATEGY_BATCH, t0)
	putLegacy("roller-single", ROLL_STRATEGY_N_BATCH, t0.Add(time.Minute))
	putLegacy("roller-single", ROLL_STRATEGY_SINGLE, t0.Add(2*time.Minute))

	shSingle, err := NewDatastoreStrategyHistory(ctx, "roller-single")
	require.NoError(t, err)
	require.Equal(t, 1, shSingle.CurrentStrategy().BatchSize)
	require.Equal(t, ROLL_STRATEGY_SINGLE, shSingle.CurrentStrategy().Strategy)
	// Latest entry was persisted with BatchSize = 1
	require.Equal(t, 1, getLatestRaw("roller-single").BatchSize)

	// GetHistory backfills BatchSize for all legacy entries in memory
	hist, _, err := shSingle.GetHistory(ctx, 0)
	require.NoError(t, err)
	require.Len(t, hist, 3)
	require.Equal(t, 1, hist[0].BatchSize)
	require.Equal(t, N_REVISIONS, hist[1].BatchSize)
	require.Equal(t, 0, hist[2].BatchSize)

	// Roller 2: latest legacy "n_batch" migrates to N_REVISIONS
	putLegacy("roller-nbatch", ROLL_STRATEGY_N_BATCH, t0)
	shNBatch, err := NewDatastoreStrategyHistory(ctx, "roller-nbatch")
	require.NoError(t, err)
	require.Equal(t, N_REVISIONS, shNBatch.CurrentStrategy().BatchSize)
	require.Equal(t, N_REVISIONS, getLatestRaw("roller-nbatch").BatchSize)

	// Adding a custom BatchSize (20) sets legacyStrategyForBatchSize (n_batch),
	// and subsequent Update calls must not overwrite 20 with N_REVISIONS
	require.NoError(t, shNBatch.Add(ctx, 20, "user@google.com", "custom batch"))
	require.NoError(t, shNBatch.Update(ctx))
	require.Equal(t, 20, shNBatch.CurrentStrategy().BatchSize)
	require.Equal(t, ROLL_STRATEGY_N_BATCH, shNBatch.CurrentStrategy().Strategy)
	require.Equal(t, 20, getLatestRaw("roller-nbatch").BatchSize)
}
