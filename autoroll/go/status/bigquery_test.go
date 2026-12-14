// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package status

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/bigquery"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/modes"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/now"
)

type fakeBQStatusStore struct {
	mtx          sync.Mutex
	rows         []*StatusRow
	attempts     int
	putStatusErr error
	closed       bool
}

func (f *fakeBQStatusStore) PutStatus(_ context.Context, row *StatusRow) error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.attempts++
	if f.putStatusErr != nil {
		return f.putStatusErr
	}
	cp := *row
	f.rows = append(f.rows, &cp)
	return nil
}

func (f *fakeBQStatusStore) GetLatestStatus(_ context.Context, rollerID string) (*StatusRow, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	var best *StatusRow
	for _, r := range f.rows {
		if r.RollerID != rollerID {
			continue
		}
		if best == nil || r.Timestamp.After(best.Timestamp) || (r.Timestamp.Equal(best.Timestamp) && r.ExportedAt.After(best.ExportedAt)) {
			best = r
		}
	}
	return best, nil
}

func (f *fakeBQStatusStore) Close() error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.closed = true
	return nil
}

func TestBigQueryDB_RoundTripAndCache(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQStatusStore{}
	db := newBigQueryDB(store)

	// Empty DB returns nil, nil so Cache initializes cleanly.
	got, err := db.Get(ctx, "test-roller")
	require.NoError(t, err)
	require.Nil(t, got)

	c, err := NewCache(ctx, db, "test-roller")
	require.NoError(t, err)
	assertdeep.Equal(t, &AutoRollStatus{}, c.Get())

	want := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{
			CurrentRollRev:              "rev2",
			LastRollRev:                 "rev1",
			Mode:                        modes.ModeRunning,
			NumFailedRolls:              1,
			NumNotRolledCommits:         3,
			Timestamp:                   base,
			LastSuccessfulRollTimestamp: base.Add(-1 * time.Hour),
		},
		ParentName:     "Chromium",
		ChildName:      "Skia",
		Status:         "active",
		Error:          "transient failure",
		ThrottledUntil: base.Add(30 * time.Minute).Unix(),
		CurrentRoll: &autoroll.AutoRollIssue{
			Issue:  1002,
			Result: autoroll.ROLL_RESULT_IN_PROGRESS,
		},
		LastRoll: &autoroll.AutoRollIssue{
			Issue:  1001,
			Result: autoroll.ROLL_RESULT_SUCCESS,
		},
	}

	require.NoError(t, db.Set(ctx, "test-roller", want))
	require.Len(t, store.rows, 1)

	actual, err := db.Get(ctx, "test-roller")
	require.NoError(t, err)
	assertdeep.Equal(t, want, actual)

	require.NoError(t, c.Update(ctx))
	assertdeep.Equal(t, want, c.Get())

	require.NoError(t, db.Close())
	require.True(t, store.closed)
}

func TestBigQueryDB_MultiDBDualWriteAndBestEffort(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	primary := NewTestDB()
	store := &fakeBQStatusStore{}
	bqDB := newBigQueryDB(store)
	multi, err := NewMultiDB([]DB{primary, NewBestEffortDB(bqDB)})
	require.NoError(t, err)

	st := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{
			Mode:      modes.ModeRunning,
			Timestamp: base,
		},
		Status: "active",
	}
	require.NoError(t, multi.Set(ctx, "dual-roller", st))

	gotPrimary, err := multi.Get(ctx, "dual-roller")
	require.NoError(t, err)
	assertdeep.Equal(t, st, gotPrimary)

	gotBQ, err := bqDB.Get(ctx, "dual-roller")
	require.NoError(t, err)
	assertdeep.Equal(t, st, gotBQ)
	require.Len(t, store.rows, 1)

	// A transient BigQuery outage must NOT fail MultiDB.Set when wrapped with NewBestEffortDB.
	store.putStatusErr = errors.New("bigquery unavailable")
	st2 := st.Copy()
	st2.Status = "throttled"
	require.NoError(t, multi.Set(ctx, "dual-roller", st2))
	gotPrimary2, err := multi.Get(ctx, "dual-roller")
	require.NoError(t, err)
	require.Equal(t, "throttled", gotPrimary2.Status)
}

func TestMultiDBWithBigQuery(t *testing.T) {
	store := &fakeBQStatusStore{}
	bqDB := newBigQueryDB(store)
	primary := NewTestDB()
	multi, err := NewMultiDB([]DB{primary, NewBestEffortDB(bqDB)})
	require.NoError(t, err)

	// Exercises the shared status.DB contract test against MultiDB([primary, BigQueryDB]).
	testDB(t, multi)

	require.Len(t, store.rows, 1)
	require.Equal(t, "test-roller", store.rows[0].RollerID)
	require.Equal(t, "some-status", store.rows[0].Status)
}

func TestBigQueryDB_DeduplicatesAndDetectsFieldUpdates(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQStatusStore{}
	db := newBigQueryDB(store)

	st := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{
			Mode:      modes.ModeRunning,
			Timestamp: base,
		},
		Status: "active",
	}

	require.NoError(t, db.Set(ctx, "r1", st))
	require.Len(t, store.rows, 1)

	// Identical Set is deduplicated (zero extra BQ writes).
	require.NoError(t, db.Set(ctx, "r1", st))
	require.Len(t, store.rows, 1)

	// Updating Error even with the same Timestamp and Mode is NOT dropped.
	stSameTS := st.Copy()
	stSameTS.Error = "new error"
	require.NoError(t, db.Set(ctx, "r1", stSameTS))
	require.Len(t, store.rows, 2)
}

func TestBigQueryDB_SanitizationAndPartitionBounds(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQStatusStore{}
	db := newBigQueryDB(store)

	// Out-of-bounds status timestamp (> 9 years old) is skipped without error.
	ancient := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{
			Timestamp: base.Add(-11 * 365 * 24 * time.Hour),
		},
	}
	require.NoError(t, db.Set(ctx, "ancient-roller", ancient))
	require.Empty(t, store.rows)

	// Oversized UTF-8 error is safely truncated at a valid rune boundary.
	big := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{Timestamp: base},
		Error:              strings.Repeat("é", maxBQErrorBytes),
	}
	require.NoError(t, db.Set(ctx, "big-roller", big))
	require.Len(t, store.rows, 1)
	require.LessOrEqual(t, len(store.rows[0].Error.StringVal), maxBQErrorBytes)
	require.True(t, utf8.ValidString(store.rows[0].Error.StringVal))
}

func TestBigQueryDB_PermanentAndTransientErrors(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)

	// Permanent "invalid" row error is logged and committed (no infinite retry).
	store := &fakeBQStatusStore{
		putStatusErr: bigquery.PutMultiError{
			{
				RowIndex: 0,
				Errors:   []error{&bigquery.Error{Reason: "invalid", Message: "bad field"}},
			},
		},
	}
	db := newBigQueryDB(store)
	st := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{Timestamp: base, Mode: modes.ModeRunning},
	}
	require.NoError(t, db.Set(ctx, "r1", st))
	require.Equal(t, 1, store.attempts)
	require.NoError(t, db.Set(ctx, "r1", st))
	require.Equal(t, 1, store.attempts)

	// Transient PutMultiError (Reason != "invalid") returns an error and retries.
	storeTransient := &fakeBQStatusStore{
		putStatusErr: bigquery.PutMultiError{
			{
				RowIndex: 0,
				Errors:   []error{&bigquery.Error{Reason: "backendError", Message: "busy"}},
			},
		},
	}
	dbTransient := newBigQueryDB(storeTransient)
	require.Error(t, dbTransient.Set(ctx, "r1", st))
	storeTransient.putStatusErr = nil
	require.NoError(t, dbTransient.Set(ctx, "r1", st))
	require.Len(t, storeTransient.rows, 1)

	// Systemic transport error returns an error and retries.
	store2 := &fakeBQStatusStore{putStatusErr: errors.New("rpc unavailable")}
	db2 := newBigQueryDB(store2)
	require.Error(t, db2.Set(ctx, "r1", st))
	store2.putStatusErr = nil
	require.NoError(t, db2.Set(ctx, "r1", st))
	require.Len(t, store2.rows, 1)
}

func TestBigQueryDB_ValidationErrors(t *testing.T) {
	ctx := context.Background()
	_, err := NewBigQueryDB(ctx, "", "autoroll", nil)
	require.Error(t, err)
	_, err = NewBigQueryDB(ctx, "bad project!", "autoroll", nil)
	require.Error(t, err)
	_, err = NewBigQueryDB(ctx, "skia-infra-public", "bad-dataset!", nil)
	require.Error(t, err)

	db := newBigQueryDB(&fakeBQStatusStore{})
	require.Error(t, db.Set(ctx, "", &AutoRollStatus{}))
	require.Error(t, db.Set(ctx, "r1", nil))
	_, err = db.Get(ctx, "")
	require.Error(t, err)
}
