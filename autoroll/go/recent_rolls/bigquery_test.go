// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package recent_rolls

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/bigquery"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/now"
)

type fakeBQRollsStore struct {
	mtx        sync.Mutex
	rows       []*RollRow
	attempts   int
	putRollErr error
	closed     bool
}

func (f *fakeBQRollsStore) PutRoll(_ context.Context, row *RollRow) error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.attempts++
	if f.putRollErr != nil {
		return f.putRollErr
	}
	cp := *row
	f.rows = append(f.rows, &cp)
	return nil
}

func (f *fakeBQRollsStore) GetRoll(_ context.Context, rollerID string, issue int64) (*RollRow, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	var best *RollRow
	for _, r := range f.rows {
		if r.RollerID != rollerID || r.Issue != issue {
			continue
		}
		if best == nil || r.Modified.After(best.Modified) || (r.Modified.Equal(best.Modified) && r.ExportedAt.After(best.ExportedAt)) {
			best = r
		}
	}
	return best, nil
}

func (f *fakeBQRollsStore) GetRolls(_ context.Context, rollerID string, offset, limit int) ([]*RollRow, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	latestByIssue := map[int64]*RollRow{}
	for _, r := range f.rows {
		if r.RollerID != rollerID {
			continue
		}
		prev, ok := latestByIssue[r.Issue]
		if !ok || r.Modified.After(prev.Modified) || (r.Modified.Equal(prev.Modified) && r.ExportedAt.After(prev.ExportedAt)) {
			latestByIssue[r.Issue] = r
		}
	}
	rows := make([]*RollRow, 0, len(latestByIssue))
	for _, r := range latestByIssue {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		ti := rows[i].Modified
		if rows[i].Created.Valid {
			ti = rows[i].Created.Timestamp
		}
		tj := rows[j].Modified
		if rows[j].Created.Valid {
			tj = rows[j].Created.Timestamp
		}
		if ti.Equal(tj) {
			return rows[i].Issue > rows[j].Issue
		}
		return ti.After(tj)
	})
	if offset >= len(rows) {
		return nil, nil
	}
	end := offset + limit
	if end > len(rows) {
		end = len(rows)
	}
	return rows[offset:end], nil
}

func (f *fakeBQRollsStore) Close() error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.closed = true
	return nil
}

type memRollsDB struct {
	mtx   sync.Mutex
	rolls map[string]map[int64]*autoroll.AutoRollIssue
}

func newMemRollsDB() *memRollsDB {
	return &memRollsDB{rolls: map[string]map[int64]*autoroll.AutoRollIssue{}}
}

func (m *memRollsDB) Put(_ context.Context, roller string, roll *autoroll.AutoRollIssue) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if m.rolls[roller] == nil {
		m.rolls[roller] = map[int64]*autoroll.AutoRollIssue{}
	}
	m.rolls[roller][roll.Issue] = roll.Copy()
	return nil
}

func (m *memRollsDB) Get(_ context.Context, roller string, issue int64) (*autoroll.AutoRollIssue, error) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if r, ok := m.rolls[roller][issue]; ok {
		return r.Copy(), nil
	}
	return nil, fmt.Errorf("not found")
}

func (m *memRollsDB) GetRolls(_ context.Context, roller string, _ string) ([]*autoroll.AutoRollIssue, string, error) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	var rv []*autoroll.AutoRollIssue
	for _, r := range m.rolls[roller] {
		rv = append(rv, r.Copy())
	}
	sort.Slice(rv, func(i, j int) bool {
		if rv[i].Created.Equal(rv[j].Created) {
			return rv[i].Issue > rv[j].Issue
		}
		return rv[i].Created.After(rv[j].Created)
	})
	return rv, "", nil
}

func TestBigQueryDB_RoundTripWithRecentRolls(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQRollsStore{}
	db := newBigQueryDB(store)

	rr, err := NewRecentRolls(ctx, db, "test-roller")
	require.NoError(t, err)
	require.Empty(t, rr.GetRecentRolls())

	ari1 := &autoroll.AutoRollIssue{
		Issue:       1001,
		Created:     base.Add(-2 * time.Hour),
		Modified:    base.Add(-1 * time.Hour),
		RollingFrom: "rev0",
		RollingTo:   "rev1",
		Subject:     "Roll dep rev0..rev1",
		Result:      autoroll.ROLL_RESULT_IN_PROGRESS,
		Patchsets:   []int64{1},
		TryResults: []*autoroll.TryResult{
			{
				Builder:  "linux-rel",
				Category: "cq",
				Created:  base.Add(-90 * time.Minute),
				Result:   "SUCCESS",
				Status:   "COMPLETED",
				Url:      "https://ci.chromium.org/b/123",
			},
		},
	}
	require.NoError(t, rr.Add(ctx, ari1))
	require.Len(t, store.rows, 1)

	got, err := db.Get(ctx, "test-roller", 1001)
	require.NoError(t, err)
	assertdeep.Equal(t, ari1, got)

	// Update roll to closed + succeeded.
	ari1.Closed = true
	ari1.Committed = true
	ari1.CqFinished = true
	ari1.CqSuccess = true
	ari1.Result = autoroll.ROLL_RESULT_SUCCESS
	ari1.Modified = base.Add(-30 * time.Minute)
	require.NoError(t, rr.Update(ctx, ari1))
	require.Len(t, store.rows, 2)
	assertdeep.Equal(t, ari1, rr.LastRoll())
	require.Nil(t, rr.CurrentRoll())

	require.NoError(t, db.Close())
	require.True(t, store.closed)
}

func TestMultiDB_DualWriteAndBestEffort(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	primary := newMemRollsDB()
	store := &fakeBQRollsStore{}
	bqDB := newBigQueryDB(store)

	_, err := NewMultiDB(nil)
	require.Error(t, err)

	multi, err := NewMultiDB([]DB{primary, NewBestEffortDB(bqDB)})
	require.NoError(t, err)

	rr, err := NewRecentRolls(ctx, multi, "dual-roller")
	require.NoError(t, err)

	roll := &autoroll.AutoRollIssue{
		Issue:    777,
		Created:  base.Add(-5 * time.Minute),
		Modified: base,
		Subject:  "Roll 777",
		Result:   autoroll.ROLL_RESULT_IN_PROGRESS,
	}
	require.NoError(t, rr.Add(ctx, roll))
	require.Len(t, store.rows, 1)

	gotPrimary, err := multi.Get(ctx, "dual-roller", 777)
	require.NoError(t, err)
	assertdeep.Equal(t, roll, gotPrimary)

	gotBQ, err := bqDB.Get(ctx, "dual-roller", 777)
	require.NoError(t, err)
	assertdeep.Equal(t, roll, gotBQ)

	// Transient BigQuery failure must NOT fail MultiDB.Put when wrapped with NewBestEffortDB.
	store.putRollErr = errors.New("bigquery unavailable")
	roll.Closed = true
	roll.Result = autoroll.ROLL_RESULT_FAILURE
	require.NoError(t, rr.Update(ctx, roll))
	gotPrimary2, err := multi.Get(ctx, "dual-roller", 777)
	require.NoError(t, err)
	require.True(t, gotPrimary2.Closed)
}

func TestBigQueryDB_DeduplicatesAndEvictsCache(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQRollsStore{}
	db := newBigQueryDB(store)
	db.maxEntries = 2

	r1 := &autoroll.AutoRollIssue{Issue: 1, Modified: base, Result: autoroll.ROLL_RESULT_IN_PROGRESS}
	require.NoError(t, db.Put(ctx, "r1", r1))
	require.NoError(t, db.Put(ctx, "r1", r1))
	require.Len(t, store.rows, 1)

	// Changing a field re-writes.
	r1Updated := r1.Copy()
	r1Updated.Result = autoroll.ROLL_RESULT_SUCCESS
	require.NoError(t, db.Put(ctx, "r1", r1Updated))
	require.Len(t, store.rows, 2)

	// Adding issues 2 and 3 evicts issue 1 from the bounded dedup cache.
	require.NoError(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{Issue: 2, Modified: base}))
	require.NoError(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{Issue: 3, Modified: base}))
	require.Len(t, db.lastRollDigest, 2)
	_, has1 := db.lastRollDigest[rollKey{rollerID: "r1", issue: 1}]
	require.False(t, has1)
}

func TestBigQueryDB_SanitizationAndPartitionBounds(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQRollsStore{}
	db := newBigQueryDB(store)

	// Out-of-bounds roll timestamp (> 9 years old) is skipped cleanly.
	require.NoError(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{
		Issue:    10,
		Modified: base.Add(-11 * 365 * 24 * time.Hour),
	}))
	require.Empty(t, store.rows)

	patchsets := make([]int64, maxBQPatchsets+10)
	tryResults := make([]*autoroll.TryResult, maxBQTryResults+5)
	for i := range tryResults {
		tryResults[i] = &autoroll.TryResult{
			Builder: strings.Repeat("b", maxBQTryFieldBytes+20),
		}
	}
	require.NoError(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{
		Issue:      11,
		Modified:   base,
		Subject:    strings.Repeat("é", maxBQSubjectBytes),
		Patchsets:  patchsets,
		TryResults: tryResults,
	}))
	require.Len(t, store.rows, 1)
	require.LessOrEqual(t, len(store.rows[0].Subject), maxBQSubjectBytes)
	require.True(t, utf8.ValidString(store.rows[0].Subject))
	require.Len(t, store.rows[0].Patchsets, maxBQPatchsets)
	require.Len(t, store.rows[0].TryResults, maxBQTryResults)
	require.LessOrEqual(t, len(store.rows[0].TryResults[0].Builder), maxBQTryFieldBytes)
}

func TestBigQueryDB_PermanentAndTransientErrors(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)

	// Permanent invalid row error is committed once (no infinite retry).
	store := &fakeBQRollsStore{
		putRollErr: bigquery.PutMultiError{
			{RowIndex: 0, Errors: []error{&bigquery.Error{Reason: "invalid", Message: "bad row"}}},
		},
	}
	db := newBigQueryDB(store)
	r := &autoroll.AutoRollIssue{Issue: 42, Modified: base}
	require.NoError(t, db.Put(ctx, "r1", r))
	require.Equal(t, 1, store.attempts)
	require.NoError(t, db.Put(ctx, "r1", r))
	require.Equal(t, 1, store.attempts)

	// Transient error is returned and retried on the next Put.
	storeT := &fakeBQRollsStore{
		putRollErr: bigquery.PutMultiError{
			{RowIndex: 0, Errors: []error{&bigquery.Error{Reason: "backendError", Message: "busy"}}},
		},
	}
	dbT := newBigQueryDB(storeT)
	require.Error(t, dbT.Put(ctx, "r1", r))
	storeT.putRollErr = nil
	require.NoError(t, dbT.Put(ctx, "r1", r))
	require.Len(t, storeT.rows, 1)
}

func TestBigQueryDB_PaginationAndValidation(t *testing.T) {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), base)
	store := &fakeBQRollsStore{}
	db := newBigQueryDB(store)

	for i := 1; i <= loadRollsPageSize+2; i++ {
		require.NoError(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{
			Issue:    int64(i),
			Created:  base.Add(time.Duration(i) * time.Minute),
			Modified: base.Add(time.Duration(i) * time.Minute),
		}))
	}
	page1, cursor, err := db.GetRolls(ctx, "r1", "")
	require.NoError(t, err)
	require.Len(t, page1, loadRollsPageSize)
	require.NotEmpty(t, cursor)

	page2, cursor2, err := db.GetRolls(ctx, "r1", cursor)
	require.NoError(t, err)
	require.Len(t, page2, 2)
	require.Empty(t, cursor2)

	_, err = NewBigQueryDB(ctx, "", "autoroll", nil)
	require.Error(t, err)
	_, err = NewBigQueryDB(ctx, "bad project!", "autoroll", nil)
	require.Error(t, err)
	_, err = NewBigQueryDB(ctx, "skia-infra-public", "bad-dataset!", nil)
	require.Error(t, err)
	require.Error(t, db.Put(ctx, "", &autoroll.AutoRollIssue{Issue: 1}))
	require.Error(t, db.Put(ctx, "r1", nil))
	require.Error(t, db.Put(ctx, "r1", &autoroll.AutoRollIssue{Issue: 0}))
	_, _, err = db.GetRolls(ctx, "r1", "not-a-number")
	require.Error(t, err)
}
