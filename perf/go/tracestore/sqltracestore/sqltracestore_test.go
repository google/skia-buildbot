// Copyright 2020 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sqltracestore

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/cache/local"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/paramtools"
	"go.skia.org/infra/go/query"
	"go.skia.org/infra/go/sql/pool"
	"go.skia.org/infra/go/sql/schema"
	"go.skia.org/infra/go/vec32"
	"go.skia.org/infra/perf/go/config"
	"go.skia.org/infra/perf/go/git"
	"go.skia.org/infra/perf/go/git/gittest"
	"go.skia.org/infra/perf/go/git/provider"
	"go.skia.org/infra/perf/go/sql"
	"go.skia.org/infra/perf/go/sql/sqltest"
	"go.skia.org/infra/perf/go/tracecache"
	"go.skia.org/infra/perf/go/tracestore"
	"go.skia.org/infra/perf/go/types"
)

// Note: Tests in this file should not use t.Parallel() because they share the same Spanner database
// instance and rely on clearDatabase being called between test runs.
var (
	sharedDB         pool.Pool
	sharedDBOnce     sync.Once
	sharedGitCtx     context.Context
	sharedGitConfig  *config.InstanceConfig
	sharedGitOnce    sync.Once
	sharedGitCleanup func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedDB != nil {
		sharedDB.Close()
	}
	if sharedGitCleanup != nil {
		sharedGitCleanup()
	}
	os.Exit(code)
}

func getSharedDB(t *testing.T) pool.Pool {
	sharedDBOnce.Do(func() {
		sharedDB = sqltest.NewSpannerDBForTestsWithCleanup(t, "tracestore", false)
	})
	if sharedDB == nil {
		t.Fatalf("Failed to initialize shared database.")
	}
	return sharedDB
}

func getSharedGit(t *testing.T, db pool.Pool) (context.Context, *config.InstanceConfig) {
	sharedGitOnce.Do(func() {
		var err error
		sharedGitCtx, _, _, _, sharedGitConfig, sharedGitCleanup = gittest.NewForTestWithDBNoCleanup(t, db)
		_, err = git.New(sharedGitCtx, false, db, sharedGitConfig)
		require.NoError(t, err)
	})
	return sharedGitCtx, sharedGitConfig
}

func clearDatabase(t *testing.T, db pool.Pool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	for _, tableName := range schema.TableNames(sql.Tables{}) {
		if tableName == "commits" {
			continue
		}
		_, err := db.Exec(ctx, fmt.Sprintf("DELETE FROM %s", tableName))
		require.NoError(t, err)
	}
}

const (
	// e is a shorter more readable stand-in for the wordy vec32.MISSING_DATA_SENTINEL.
	e = vec32.MissingDataSentinel

	// testTileSize is the size of tiles we use for tests.
	testTileSize = int32(8)
)

var cfg = config.DataStoreConfig{
	TileSize:      testTileSize,
	DataStoreType: config.SpannerDataStoreType,
}

var (
	file1 = "gs://perf-bucket/2020/02/08/11/testdata.json"
	file2 = "gs://perf-bucket/2020/02/08/12/testdata.json"
	file3 = "gs://perf-bucket/2020/02/08/13/testdata.json"
	file4 = "gs://perf-bucket/2020/02/08/11/new_testdata.json"
)

func commonTestSetup(t *testing.T, populateTraces bool) (context.Context, *SQLTraceStore) {
	ctx := context.Background()
	db := getSharedDB(t)
	clearDatabase(t, db)

	traceParamStore := NewTraceParamStore(db)
	inMemoryTraceParams, err := NewInMemoryTraceParams(ctx, db, 12*60*60, false)
	require.NoError(t, err)
	store, err := New(db, cfg, traceParamStore, inMemoryTraceParams)
	require.NoError(t, err)

	if populateTraces {
		populatedTestDB(t, ctx, store)
		err := inMemoryTraceParams.Refresh(ctx)
		require.NoError(t, err)
	}

	return ctx, store
}

func commonTestSetupWithCommits(t *testing.T) (context.Context, *SQLTraceStore) {
	db := getSharedDB(t)
	clearDatabase(t, db)

	ctx, _ := getSharedGit(t, db)

	traceParamStore := NewTraceParamStore(db)
	inMemoryTraceParams, err := NewInMemoryTraceParams(ctx, db, 12*60*60, false)
	require.NoError(t, err)
	store, err := New(db, cfg, traceParamStore, inMemoryTraceParams)
	require.NoError(t, err)

	populatedTestDB(t, ctx, store)
	err = inMemoryTraceParams.Refresh(ctx)
	require.NoError(t, err)

	return ctx, store
}

func TestUpdateSourceFile(t *testing.T) {
	ctx, s := commonTestSetup(t, false)

	// Do each update twice to ensure the IDs don't change.
	id, err := s.updateSourceFile(ctx, "foo.txt")
	assert.NoError(t, err)

	id2, err := s.updateSourceFile(ctx, "foo.txt")
	assert.NoError(t, err)
	assert.Equal(t, id, id2)

	id, err = s.updateSourceFile(ctx, "bar.txt")
	assert.NoError(t, err)

	id2, err = s.updateSourceFile(ctx, "bar.txt")
	assert.NoError(t, err)
	assert.Equal(t, id, id2)
}

func assertCommitNumbersMatch(t *testing.T, commits []provider.Commit, commitNumbers []types.CommitNumber) {
	assert.Len(t, commits, len(commitNumbers), "Must be the same length.")
	for i, c := range commits {
		assert.Equal(t, c.CommitNumber, commitNumbers[i])
	}
}

func TestReadTraces(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ts, commits, sourceFileMap, err := s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {e, 2.3, e, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {e, 1.5, e, 2.5, e, e, e, e},
	}, ts)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	for _, c := range commits {
		assert.NotEmpty(t, c.GitHash, "GitHash should NOT be empty")
		assert.NotEmpty(t, c.Author, "Author should NOT be empty")
		assert.NotEmpty(t, c.Subject, "Subject should NOT be empty")
	}
	hasSourceFiles := false
	for _, sourceInfo := range sourceFileMap {
		if len(sourceInfo.GetAllSourceFileIds()) > 0 {
			hasSourceFiles = true
			break
		}
	}
	assert.True(t, hasSourceFiles, "sourceFileMap should contain source files")

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(1), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{8, 9, 10, 11, 12, 13, 14, 15})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {4.3, e, e, e, e, e, e, e},
		",arch=x86,config=8888,": {3.5, e, e, e, e, e, e, e},
	}, ts)
}

func TestReadTraces_InvalidKey_AreIngored(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config='); DROP TABLE TraceValues,",
		",arch=x86,config=565,",
	}

	ts, commits, _, err := s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,": {e, 2.3, e, 3.3, e, e, e, e},
	}, ts)
}

func TestReadTraces_NoResults(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=unknown,",
	}

	ts, commits, _, err := s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})

	assert.Equal(t, ts, types.TraceSet{
		",arch=unknown,": {e, e, e, e, e, e, e, e},
	})
}

func TestReadTraces_EmptyTileReturnsNoData(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	// Reading from a tile we haven't written to should succeed and return no data.
	ts, commits, _, err := s.ReadTraces(ctx, types.TileNumber(2), keys)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{16, 17, 18, 19, 20, 21, 22, 23})
	assert.Equal(t, ts, types.TraceSet{
		",arch=x86,config=565,":  {e, e, e, e, e, e, e, e},
		",arch=x86,config=8888,": {e, e, e, e, e, e, e, e},
	})
}

func TestReadTracesForCommitRange_OneCommit_Success(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ts, commits, _, err := s.ReadTracesForCommitRange(ctx, keys, types.CommitNumber(1), types.CommitNumber(1))
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{1})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {2.3},
		",arch=x86,config=8888,": {1.5},
	}, ts)
}

func TestReadTracesForCommitRange_TwoCommits_Success(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ts, commits, _, err := s.ReadTracesForCommitRange(ctx, keys, types.CommitNumber(1), types.CommitNumber(2))
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{1, 2})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {2.3, e},
		",arch=x86,config=8888,": {1.5, e},
	}, ts)
}

func TestReadTracesForCommitRange_WithLimitContextKey(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ctxWithLimit2 := context.WithValue(ctx, types.LimitContextKey, 2)
	ts2, commits2, _, err := s.ReadTracesForCommitRange(ctxWithLimit2, keys, types.CommitNumber(1), types.CommitNumber(1))
	require.NoError(t, err)
	assert.Len(t, ts2, 2)

	ctxWithLimit1 := context.WithValue(ctx, types.LimitContextKey, 1)
	ts1, _, _, err := s.ReadTracesForCommitRange(ctxWithLimit1, keys, types.CommitNumber(1), types.CommitNumber(1))
	require.NoError(t, err)
	assert.Len(t, ts1, 1)

	tsNoLimit, commitsNoLimit, _, err := s.ReadTracesForCommitRange(ctx, keys, types.CommitNumber(1), types.CommitNumber(1))
	require.NoError(t, err)
	assert.Len(t, tsNoLimit, 2)

	assert.Equal(t, tsNoLimit, ts2)
	assert.Equal(t, commitsNoLimit, commits2)
}

func TestReadTraces_SkipMetadata(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ctxSkip := git.WithSkipMetadata(ctx)
	ts, commits, sourceFileMap, err := s.ReadTraces(ctxSkip, types.TileNumber(0), keys)
	require.NoError(t, err)

	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {e, 2.3, e, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {e, 1.5, e, 2.5, e, e, e, e},
	}, ts)

	// Verify commit metadata fields (GitHash, Author, Subject, Timestamp) are empty when SkipMetadata is enabled
	for _, c := range commits {
		assert.Empty(t, c.GitHash, "GitHash should be empty when SkipMetadata is enabled")
		assert.Empty(t, c.Author, "Author should be empty when SkipMetadata is enabled")
		assert.Empty(t, c.Subject, "Subject should be empty when SkipMetadata is enabled")
		assert.Zero(t, c.Timestamp, "Timestamp should be zero when SkipMetadata is enabled")
	}

	// Verify trace source info entries do not contain file additions when SkipMetadata is enabled
	for _, sourceInfo := range sourceFileMap {
		assert.Empty(t, sourceInfo.GetAllSourceFileIds(), "sourceFileMap should be empty when SkipMetadata is enabled")
	}
}

func TestQueryTracesIDOnly_EmptyQueryReturnsError(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	// Query that matches one trace.
	q, err := query.NewFromString("")
	assert.NoError(t, err)
	const emptyTileNumber = types.TileNumber(5)
	_, err = s.QueryTracesIDOnly(ctx, emptyTileNumber, q)
	assert.Error(t, err)
}

// paramSetFromParamsChan is a utility func that reads all the Params from the
// channel and returns them in a ParamSet.
func paramSetFromParamsChan(ch <-chan paramtools.Params) paramtools.ParamSet {
	ret := paramtools.NewParamSet()
	for p := range ch {
		ret.AddParams(p)
	}
	ret.Normalize()
	return ret
}

func TestQueryTracesIDOnly_MatchesOneTrace(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	// Query that matches one trace.
	q, err := query.NewFromString("config=565")
	require.NoError(t, err)
	ch, err := s.QueryTracesIDOnly(ctx, 0, q)
	require.NoError(t, err)
	expected := paramtools.ParamSet{
		"arch":   []string{"x86"},
		"config": []string{"565"},
	}
	assert.Equal(t, expected, paramSetFromParamsChan(ch))
}

func TestQueryTracesIDOnly_MatchesTwoTraces(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	// Query that matches two traces.
	q, err := query.NewFromString("arch=x86")
	assert.NoError(t, err)
	ch, err := s.QueryTracesIDOnly(ctx, 0, q)
	require.NoError(t, err)
	expected := paramtools.ParamSet{
		"arch":   []string{"x86"},
		"config": []string{"565", "8888"},
	}
	assert.Equal(t, expected, paramSetFromParamsChan(ch))
}

func TestQueryTraces_MatchesOneTrace(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query that matches one trace.
	q, err := query.NewFromString("config=565")
	assert.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 0, q, nil)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, ts, types.TraceSet{
		",arch=x86,config=565,": {e, 2.3, e, 3.3, e, e, e, e},
	})
}

func TestQueryTraces_NegativeQuery(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query with a negative match that matches one trace.
	q, err := query.NewFromString("config=!565")
	require.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 0, q, nil)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=8888,": {e, 1.5, e, 2.5, e, e, e, e},
	}, ts)
}

func TestQueryTraces_MatchesOneTraceInTheSecondTile(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query that matches one trace second tile.
	q, err := query.NewFromString("config=565")
	assert.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 1, q, nil)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{8, 9, 10, 11, 12, 13, 14, 15})
	assert.Equal(t, ts, types.TraceSet{
		",arch=x86,config=565,": {4.3, e, e, e, e, e, e, e},
	})
}

func TestQueryTraces_MatchesTwoTraces(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query that matches two traces.
	q, err := query.NewFromString("arch=x86")
	assert.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 0, q, nil)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.NoError(t, err)
	assert.Equal(t, ts, types.TraceSet{
		",arch=x86,config=565,":  {e, 2.3, e, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {e, 1.5, e, 2.5, e, e, e, e},
	})
}

func TestQueryTraces_QueryHasUnknownParamReturnsNoError(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query that has no matching params in the given tile.
	q, err := query.NewFromString("arch=unknown")
	assert.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 0, q, nil)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.NoError(t, err)
	assert.Empty(t, ts)
}

func TestQueryTraces_QueryAgainstTileWithNoDataReturnsNoError(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	// Query that has no Postings for the given tile.
	q, err := query.NewFromString("arch=unknown")
	assert.NoError(t, err)
	ts, commits, _, err := s.QueryTraces(ctx, 2, q, nil)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{16, 17, 18, 19, 20, 21, 22, 23})
	assert.Empty(t, ts)
}

func TestParamSetForTile(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	ps, err := s.paramSetForTile(ctx, 1)
	assert.NoError(t, err)
	expected := paramtools.ReadOnlyParamSet{
		"arch":   []string{"x86"},
		"config": []string{"565", "8888"},
	}
	assert.Equal(t, expected, ps)
}

func TestParamSetForTile_Empty(t *testing.T) {
	ctx, s := commonTestSetup(t, false)

	// Test the empty case where there is no data in the store.
	ps, err := s.paramSetForTile(ctx, 1)
	assert.NoError(t, err)
	assert.Equal(t, paramtools.NewReadOnlyParamSet(), ps)
}

func TestGetLatestTile(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	tileNumber, err := s.GetLatestTile(ctx)
	assert.NoError(t, err)
	assert.Equal(t, types.TileNumber(1), tileNumber)
}

func TestGetLatestTile_Empty(t *testing.T) {
	ctx, s := commonTestSetup(t, false)

	// Test the empty case where there is no data in datastore.
	tileNumber, err := s.GetLatestTile(ctx)
	assert.Error(t, err)
	assert.Equal(t, types.BadTileNumber, tileNumber)
}

func TestGetParamSet(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	tileNumber := types.TileNumber(1)
	assert.False(t, s.orderedParamSetCache.Contains(tileNumber))

	ps, err := s.GetParamSet(ctx, tileNumber)
	assert.NoError(t, err)
	expected := paramtools.ReadOnlyParamSet{
		"arch":   []string{"x86"},
		"config": []string{"565", "8888"},
	}
	assert.Equal(t, expected, ps)

	assert.True(t, s.orderedParamSetCache.Contains(tileNumber))
}

func TestGetParamSet_CacheEntriesAreWrittenForParamSets(t *testing.T) {
	_, s := commonTestSetup(t, true)

	tileNumber := types.TileNumber(0)

	assert.True(t, s.cache.Exists(cacheKeyForParamSets(tileNumber, "arch", "x86")))
	assert.True(t, s.cache.Exists(cacheKeyForParamSets(tileNumber, "config", "565")))
	assert.True(t, s.cache.Exists(cacheKeyForParamSets(tileNumber, "config", "8888")))
}

func TestGetParamSet_ParamSetCacheIsClearedAfterTTL(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	tileNumber := types.TileNumber(0)
	assert.False(t, s.orderedParamSetCache.Contains(tileNumber))

	ps, err := s.GetParamSet(ctx, tileNumber)
	assert.NoError(t, err)
	expected := paramtools.ReadOnlyParamSet{
		"arch":   []string{"x86"},
		"config": []string{"565", "8888"},
	}
	assert.Equal(t, expected, ps)
	assert.True(t, s.orderedParamSetCache.Contains(tileNumber))

	// Add new points that will expand the ParamSet.
	traceNames := []paramtools.Params{
		{"config": "8888", "arch": "risc-v"},
		{"config": "565", "arch": "risc-v"},
	}
	err = s.WriteTraces(ctx, types.CommitNumber(1), traceNames,
		[]float32{1.5, 2.3},
		paramtools.ParamSet{
			"config": {"565", "8888"},
			"arch":   {"risc-v"},
		}, // ParamSet is empty because WriteTraces doesn't use it in this impl.
		file1,
		time.Time{}) // time is unused in this impl of TraceStore.
	require.NoError(t, err)

	// The cached version should be returned.
	ps, err = s.GetParamSet(ctx, tileNumber)
	assert.NoError(t, err)
	assert.Equal(t, expected, ps)

	// But if we query past the TTL we should get an updated OPS.
	updatedExpected := paramtools.ReadOnlyParamSet{
		"arch":   []string{"risc-v", "x86"},
		"config": []string{"565", "8888"},
	}

	// Set the time with a time past the TTL.
	ctx = context.WithValue(ctx, now.ContextKey, time.Now().Add(orderedParamSetCacheTTL*2))
	ps, err = s.GetParamSet(ctx, tileNumber)
	assert.NoError(t, err)
	assert.Equal(t, updatedExpected, ps)
}

func TestGetParamSet_Empty(t *testing.T) {
	ctx, s := commonTestSetup(t, false)

	// Test the empty case where there is no data in datastore.
	ps, err := s.GetParamSet(ctx, 1)
	assert.NoError(t, err)
	assert.Equal(t, paramtools.ReadOnlyParamSet{}, ps)
}

func TestGetSource(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	filename, err := s.GetSource(ctx, types.CommitNumber(3), ",arch=x86,config=8888,")
	require.NoError(t, err)
	assert.Equal(t, file2, filename)
}

func TestGetSource_Empty(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	// Confirm the call works with an empty tracestore.
	filename, err := s.GetSource(ctx, types.CommitNumber(5), ",arch=x86,config=8888,")
	assert.Error(t, err)
	assert.Equal(t, "", filename)
}

func TestSQLTraceStore_TileNumber(t *testing.T) {
	_, s := commonTestSetup(t, false)

	assert.Equal(t, types.TileNumber(0), s.TileNumber(types.CommitNumber(1)))
	assert.Equal(t, types.TileNumber(1), s.TileNumber(types.CommitNumber(9)))
}

func TestSQLTraceStore_TileSize(t *testing.T) {
	_, s := commonTestSetup(t, false)

	assert.Equal(t, testTileSize, s.TileSize())
}

func TestCommitNumberOfTileStart(t *testing.T) {
	s := &SQLTraceStore{
		tileSize: 8,
	}
	assert.Equal(t, types.CommitNumber(0), s.CommitNumberOfTileStart(0))
	assert.Equal(t, types.CommitNumber(0), s.CommitNumberOfTileStart(1))
	assert.Equal(t, types.CommitNumber(0), s.CommitNumberOfTileStart(7))
	assert.Equal(t, types.CommitNumber(8), s.CommitNumberOfTileStart(8))
	assert.Equal(t, types.CommitNumber(8), s.CommitNumberOfTileStart(9))
}

func populatedTestDB(t *testing.T, ctx context.Context, store *SQLTraceStore) {
	traceNames := []paramtools.Params{
		{"config": "8888", "arch": "x86"},
		{"config": "565", "arch": "x86"},
	}
	ps := paramtools.ParamSet{
		"config": {"565", "8888"},
		"arch":   {"x86"},
	}

	err := store.WriteTraces(ctx, types.CommitNumber(1), traceNames,
		[]float32{1.5, 2.3},
		ps,
		file1,
		time.Time{}) // time is unused in this impl of TraceStore.
	require.NoError(t, err)
	err = store.WriteTraces(ctx, types.CommitNumber(3), traceNames,
		[]float32{2.5, 3.3},
		ps,
		file2,
		time.Time{}) // time is unused in this impl of TraceStore.
	require.NoError(t, err)
	err = store.WriteTraces(ctx, types.CommitNumber(8), traceNames,
		[]float32{3.5, 4.3},
		ps,
		file3,
		time.Time{}) // time is unused in this impl of TraceStore.
	require.NoError(t, err)
}

func Test_traceIDForSQLFromTraceName_Success(t *testing.T) {
	/*
	   $ python3
	   Python 3.7.3 (default, Dec 20 2019, 18:57:59)
	   [GCC 8.3.0] on linux
	   Type "help", "copyright", "credits" or "license" for more information.
	   >>> import hashlib
	   >>> hashlib.md5(b",arch=x86,config=8888,").hexdigest()
	   'fe385b159ff55dca481069805e5ff050'
	*/
	assert.Equal(t, types.TraceIDForSQL(`\xfe385b159ff55dca481069805e5ff050`), types.TraceIDForSQLFromTraceName(",arch=x86,config=8888,"))
}

func TestGetLsatNSources_MoreCommitsMatchThanAreAskedFor_Success(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	sources, err := s.GetLastNSources(ctx, ",arch=x86,config=8888,", 2)
	require.NoError(t, err)
	expected := []tracestore.Source{
		{
			Filename:     file3,
			CommitNumber: 8,
		},
		{
			Filename:     file2,
			CommitNumber: 3,
		},
	}
	require.Equal(t, expected, sources)
}

func TestGetLsatNSources_LessCommitsMatchThanAreAskedFor_Success(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	sources, err := s.GetLastNSources(ctx, ",arch=x86,config=8888,", 4)
	require.NoError(t, err)
	expected := []tracestore.Source{
		{
			Filename:     file3,
			CommitNumber: 8,
		},
		{
			Filename:     file2,
			CommitNumber: 3,
		},
		{
			Filename:     file1,
			CommitNumber: 1,
		},
	}
	require.Equal(t, expected, sources)
}

func TestGetLsatNSources_NoMatchesForTraceID_ReturnsEmptySlice(t *testing.T) {
	ctx, s := commonTestSetup(t, true)

	sources, err := s.GetLastNSources(ctx, ",this=key,does=not,match=anything,", 4)
	require.NoError(t, err)
	expected := []tracestore.Source{}
	require.Equal(t, expected, sources)
}

func TestWriteTraces_InsertDifferentValueAndFile_OverwriteExistingTraceValues(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)
	traceName1 := ",arch=x86,config=8888,"
	sourceFile, err := s.GetSource(ctx, types.CommitNumber(1), traceName1)
	assert.NoError(t, err)
	assert.Equal(t, file1, sourceFile)

	traceNameStrings := []string{traceName1}
	traceSet, commits, _, err := s.ReadTraces(ctx, types.TileNumber(0), traceNameStrings)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})

	trace, ok := traceSet[traceName1]
	assert.True(t, ok)
	assert.Equal(t, float32(1.5), trace[1])

	// Write traces with new and conflict value and file.
	traceNames := []paramtools.Params{
		{"config": "8888", "arch": "x86"},
		{"config": "565", "arch": "risc-v"},
	}
	err = s.WriteTraces(ctx, types.CommitNumber(1), traceNames,
		[]float32{1.6, 2.4},
		paramtools.ParamSet{
			"config": {"565", "8888"},
			"arch":   {"x86", "risc-v"},
		},
		file4,
		time.Time{}) // time is unused in this impl of TraceStore.
	require.NoError(t, err)

	// Verify traceName1 is updated
	sourceFile, err = s.GetSource(ctx, types.CommitNumber(1), traceName1)
	assert.NoError(t, err)
	assert.Equal(t, file4, sourceFile)

	traceSet, commits, _, err = s.ReadTraces(ctx, types.TileNumber(0), traceNameStrings)
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})

	trace, ok = traceSet[traceName1]
	assert.True(t, ok)
	assert.Equal(t, float32(1.6), trace[1])

	// Verify traceName2 is inserted
	traceName2 := ",arch=risc-v,config=565,"
	sourceFile, err = s.GetSource(ctx, types.CommitNumber(1), traceName2)
	assert.NoError(t, err)
	assert.Equal(t, file4, sourceFile)

	traceSet, commits, _, err = s.ReadTraces(ctx, types.TileNumber(0), []string{traceName2})
	assert.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	trace, ok = traceSet[traceName2]
	assert.True(t, ok)
	assert.Equal(t, float32(2.4), trace[1])
}

func TestWriteTraces_DuplicateTraceIDsInBatch_Succeeds(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)
	// We are simulating a scenario where the ingestion process sends two values
	// for the exactly same trace in a single batch.
	traceNames := []paramtools.Params{
		{"config": "8888", "arch": "x86"}, // Entry A
		{"config": "8888", "arch": "x86"}, // Entry A (Duplicate of above)
	}
	values := []float32{1.0, 99.0}
	ps := paramtools.ParamSet{
		"config": {"8888"},
		"arch":   {"x86"},
	}

	err := s.WriteTraces(ctx, types.CommitNumber(2), traceNames, values, ps, file1, time.Time{})
	require.NoError(t, err)

	keys := []string{",arch=x86,config=8888,"}
	ts, _, _, err := s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	trace := ts[",arch=x86,config=8888,"]
	actualValue := trace[2]
	// Verify that the stored value is one of the inputs.
	// We don't care if it's 1.0 (first-write-wins) or 99.0 (last-write-wins),
	// as long as the write succeeded and data is present.
	assert.Contains(t, []float32{1.0, 99.0}, actualValue, "The stored value should be one of the input values from the batch")
}

func TestReadTraces_WithDiscontinueCommitNumbers_Succeed(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	ts, commits, _, err := s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {e, 2.3, e, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {e, 1.5, e, 2.5, e, e, e, e},
	}, ts)

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(1), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{8, 9, 10, 11, 12, 13, 14, 15})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {4.3, e, e, e, e, e, e, e},
		",arch=x86,config=8888,": {3.5, e, e, e, e, e, e, e},
	}, ts)

	err = s.deleteCommit(ctx, types.CommitNumber(2))
	require.NoError(t, err)

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{0, 1, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {e, 2.3, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {e, 1.5, 2.5, e, e, e, e},
	}, ts)

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(1), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{8, 9, 10, 11, 12, 13, 14, 15})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {4.3, e, e, e, e, e, e, e},
		",arch=x86,config=8888,": {3.5, e, e, e, e, e, e, e},
	}, ts)

	err = s.deleteCommit(ctx, types.CommitNumber(0))
	require.NoError(t, err)

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(0), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{1, 3, 4, 5, 6, 7})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {2.3, 3.3, e, e, e, e},
		",arch=x86,config=8888,": {1.5, 2.5, e, e, e, e},
	}, ts)

	ts, commits, _, err = s.ReadTraces(ctx, types.TileNumber(1), keys)
	require.NoError(t, err)
	assertCommitNumbersMatch(t, commits, []types.CommitNumber{8, 9, 10, 11, 12, 13, 14, 15})
	assert.Equal(t, types.TraceSet{
		",arch=x86,config=565,":  {4.3, e, e, e, e, e, e, e},
		",arch=x86,config=8888,": {3.5, e, e, e, e, e, e, e},
	}, ts)
}

func TestGetSourceIds_Success(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	traceIds := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}
	commitNumbers := []types.CommitNumber{0, 1, 2, 3, 4, 5, 6, 7}
	sourceInfo, err := s.GetSourceIds(ctx, commitNumbers, traceIds)
	assert.NoError(t, err)
	assert.NotNil(t, sourceInfo)
	for _, traceId := range traceIds {
		sourceIdsForTrace, ok := sourceInfo[traceId]
		assert.True(t, ok)
		assert.NotNil(t, sourceIdsForTrace)
		assert.True(t, len(sourceIdsForTrace) > 0)
	}
}

func TestGetParamSet_ShowOnlyPublicTraces_Success(t *testing.T) {
	ctx := context.Background()
	db := getSharedDB(t)
	clearDatabase(t, db)
	traceStore := NewTraceParamStore(db)

	publicTraceName := ",arch=x86,config=8888,"
	privateTraceName := ",arch=x86,config=565,"
	publicTraceID := types.TraceIDForSQLFromTraceName(publicTraceName)
	privateTraceID := types.TraceIDForSQLFromTraceName(privateTraceName)

	traceParamMap := map[string]paramtools.Params{
		string(publicTraceID): {
			"arch":   "x86",
			"config": "8888",
		},
		string(privateTraceID): {
			"arch":   "x86",
			"config": "565",
		},
	}
	err := traceStore.WriteTraceParams(ctx, traceParamMap)
	assert.NoError(t, err)

	// Since WriteTraceParams does not handle is_public, we manually execute raw SQL updates.
	publicBytes := types.TraceIDForSQLInBytesFromTraceName(publicTraceName)
	_, err = db.Exec(ctx, "UPDATE TraceParams SET is_public = TRUE WHERE trace_id = $1", publicBytes[:])
	assert.NoError(t, err)

	// Let's insert the ParamSets records
	insertIntoParamSets := `
	INSERT INTO
		ParamSets (tile_number, param_key, param_value)
	VALUES
			( 176, 'arch', 'x86' ),
			( 176, 'config', '8888' ),
			( 176, 'config', '565' )
	ON CONFLICT (tile_number, param_key, param_value)
	DO NOTHING`
	_, err = db.Exec(ctx, insertIntoParamSets)
	assert.NoError(t, err)

	// Instantiate in showOnlyPublicTraces mode:
	inMemoryTraceParams, err := NewInMemoryTraceParams(ctx, db, 12*60*60, true)
	assert.NoError(t, err)

	store, err := New(db, cfg, traceStore, inMemoryTraceParams)
	assert.NoError(t, err)

	// GetParamSet should return only the public trace parameter options!
	ps, err := store.GetParamSet(ctx, 176)
	assert.NoError(t, err)
	expected := paramtools.ReadOnlyParamSet{
		"arch":   []string{"x86"},
		"config": []string{"8888"},
	}
	assert.Equal(t, expected, ps)
}

func TestVisibilityDirectLookup_ShowOnlyPublicTraces_BypassesBlocked(t *testing.T) {
	ctx := context.Background()
	db := getSharedDB(t)
	clearDatabase(t, db)
	traceStore := NewTraceParamStore(db)

	publicTraceName := ",arch=x86,config=8888,"
	privateTraceName := ",arch=x86,config=565,"
	publicTraceID := types.TraceIDForSQLFromTraceName(publicTraceName)
	privateTraceID := types.TraceIDForSQLFromTraceName(privateTraceName)

	traceParamMap := map[string]paramtools.Params{
		string(publicTraceID): {
			"arch":   "x86",
			"config": "8888",
		},
		string(privateTraceID): {
			"arch":   "x86",
			"config": "565",
		},
	}
	err := traceStore.WriteTraceParams(ctx, traceParamMap)
	assert.NoError(t, err)

	// Let's insert the ParamSets records so that Refresh does not short-circuit
	insertIntoParamSets := `
	INSERT INTO
		ParamSets (tile_number, param_key, param_value)
	VALUES
			( 176, 'arch', 'x86' ),
			( 176, 'config', '8888' ),
			( 176, 'config', '565' )
	ON CONFLICT (tile_number, param_key, param_value)
	DO NOTHING`
	_, err = db.Exec(ctx, insertIntoParamSets)
	assert.NoError(t, err)

	// Since WriteTraceParams does not handle is_public, we manually execute raw SQL updates.
	publicBytes := types.TraceIDForSQLInBytesFromTraceName(publicTraceName)
	_, err = db.Exec(ctx, "UPDATE TraceParams SET is_public = TRUE WHERE trace_id = $1", publicBytes[:])
	assert.NoError(t, err)

	// Instantiate in showOnlyPublicTraces mode:
	inMemoryTraceParams, err := NewInMemoryTraceParams(ctx, db, 12*60*60, true)
	assert.NoError(t, err)

	store, err := New(db, cfg, traceStore, inMemoryTraceParams)
	assert.NoError(t, err)

	// 1. GetSource should return an error for the private trace name!
	_, err = store.GetSource(ctx, types.CommitNumber(1), privateTraceName)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized or invalid trace key")

	// 2. GetSources should return an error for the private trace name!
	_, err = store.GetSources(ctx, privateTraceName, []types.CommitNumber{1})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized or invalid trace key")

	// 3. GetLastNSources should return an error for the private trace name!
	_, err = store.GetLastNSources(ctx, privateTraceName, 1)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Unauthorized or invalid trace key")

	// 4. They should succeed/not return unauthorized errors for the public trace name
	_, err = store.GetSource(ctx, types.CommitNumber(1), publicTraceName)
	if err != nil {
		assert.NotContains(t, err.Error(), "Unauthorized or invalid trace key")
	}
}

func TestQueryLastNPoints(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	keys := []string{
		",arch=x86,config=8888,",
		",arch=x86,config=565,",
	}

	t.Run("Query last 2 points ending at commit 8.", func(t *testing.T) {
		traces, commits, err := s.QueryLastNPoints(ctx, keys, 2, 8)
		require.NoError(t, err)
		assert.Equal(t, map[string]types.Trace{
			",arch=x86,config=8888,": {2.5, 3.5},
			",arch=x86,config=565,":  {3.3, 4.3},
		}, traces)
		assert.Equal(t, map[string][]types.CommitNumber{
			",arch=x86,config=8888,": {3, 8},
			",arch=x86,config=565,":  {3, 8},
		}, commits)
	})

	t.Run("Query last 2 points ending at commit 7 (should exclude commit 8).", func(t *testing.T) {
		traces, commits, err := s.QueryLastNPoints(ctx, keys, 2, 7)
		require.NoError(t, err)
		assert.Equal(t, map[string]types.Trace{
			",arch=x86,config=8888,": {1.5, 2.5},
			",arch=x86,config=565,":  {2.3, 3.3},
		}, traces)
		assert.Equal(t, map[string][]types.CommitNumber{
			",arch=x86,config=8888,": {1, 3},
			",arch=x86,config=565,":  {1, 3},
		}, commits)
	})

	t.Run("Query last 5 points ending at commit 8 (only 3 points exist).", func(t *testing.T) {
		traces, commits, err := s.QueryLastNPoints(ctx, keys, 5, 8)
		require.NoError(t, err)
		assert.Equal(t, map[string]types.Trace{
			",arch=x86,config=8888,": {1.5, 2.5, 3.5},
			",arch=x86,config=565,":  {2.3, 3.3, 4.3},
		}, traces)
		assert.Equal(t, map[string][]types.CommitNumber{
			",arch=x86,config=8888,": {1, 3, 8},
			",arch=x86,config=565,":  {1, 3, 8},
		}, commits)
	})

	t.Run("Query last 0 points.", func(t *testing.T) {
		traces, commits, err := s.QueryLastNPoints(ctx, keys, 0, 8)
		require.NoError(t, err)
		assert.Equal(t, map[string]types.Trace{
			",arch=x86,config=8888,": {},
			",arch=x86,config=565,":  {},
		}, traces)
		assert.Equal(t, map[string][]types.CommitNumber{
			",arch=x86,config=8888,": {},
			",arch=x86,config=565,":  {},
		}, commits)
	})
}

func TestReadTracesForCommitRanges_Success(t *testing.T) {
	ctx, s := commonTestSetupWithCommits(t)

	requests := map[string]tracestore.TraceRangeRequest{
		",arch=x86,config=8888,": {
			BeginCommit: 1,
			EndCommit:   3,
		},
		",arch=x86,config=565,": {
			BeginCommit: 3,
			EndCommit:   8,
		},
	}

	traces, commits, err := s.ReadTracesForCommitRanges(ctx, requests)
	require.NoError(t, err)

	assert.Equal(t, map[string]types.Trace{
		",arch=x86,config=8888,": {1.5, 2.5},
		",arch=x86,config=565,":  {3.3, 4.3},
	}, traces)

	assert.Equal(t, map[string][]types.CommitNumber{
		",arch=x86,config=8888,": {1, 3},
		",arch=x86,config=565,":  {3, 8},
	}, commits)
}

func TestGetTraceIdChannelFromCache_ContextCancelClosesChannel(t *testing.T) {
	c, err := local.New(10)
	require.NoError(t, err)
	tc := tracecache.New(c)

	q, err := query.New(url.Values{"config": []string{"8888"}})
	require.NoError(t, err)

	// Populate more trace IDs than the channel buffer so sending blocks if unread.
	traceIDs := make([]paramtools.Params, queryTracesIDOnlyByIndexChannelSize+10)
	for i := range traceIDs {
		traceIDs[i] = paramtools.Params{"config": "8888", "id": fmt.Sprintf("%d", i)}
	}
	require.NoError(t, tc.CacheTraceIds(context.Background(), 1, q, traceIDs))

	ctx, cancel := context.WithCancel(context.Background())
	s := &SQLTraceStore{}
	ch, err := s.getTraceIdChannelFromCache(ctx, tc, 1, q)
	require.NoError(t, err)

	// Wait until the channel buffer is full so the producer is blocked on send.
	require.Eventually(t, func() bool {
		return len(ch) == cap(ch)
	}, 2*time.Second, time.Millisecond)

	// Cancel before draining; the producer must exit early and close ch.
	cancel()
	received := 0
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				require.Equal(t, cap(ch), received)
				require.Less(t, received, len(traceIDs))
				return
			}
			received++
		case <-deadline:
			t.Fatal("timed out waiting for traceIdsChannel to close after context cancellation")
		}
	}
}

func TestBridgeTraceIDsToNames_DrainsAndSkipsCacheOnCancel(t *testing.T) {
	c, err := local.New(10)
	require.NoError(t, err)
	tc := tracecache.New(c)

	q, err := query.New(url.Values{"config": []string{"8888"}})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	pChan := make(chan paramtools.Params)
	traceNames := make(chan string) // unbuffered so send blocks until canceled
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer close(pChan)
		for i := 0; i < 5; i++ {
			pChan <- paramtools.Params{"config": "8888", "id": fmt.Sprintf("%d", i)}
		}
	}()

	bridgeDone := make(chan struct{})
	go func() {
		defer close(bridgeDone)
		bridgeTraceIDsToNames(ctx, pChan, traceNames, tc, 1, q, true)
	}()

	// Cancel without reading traceNames; bridge must close traceNames, drain pChan, and skip caching.
	cancel()
	select {
	case <-bridgeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bridgeTraceIDsToNames to exit")
	}
	select {
	case <-producerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pChan producer to drain")
	}
	_, ok := <-traceNames
	require.False(t, ok)

	cached, err := tc.GetTraceIds(context.Background(), 1, q)
	require.NoError(t, err)
	require.Nil(t, cached)
}

func TestBridgeTraceIDsToNames_CachesAfterDrainEvenIfCanceledAfterClose(t *testing.T) {
	c, err := local.New(10)
	require.NoError(t, err)
	tc := tracecache.New(c)

	q, err := query.New(url.Values{"config": []string{"8888"}})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	pChan := make(chan paramtools.Params, 2)
	want := []paramtools.Params{
		{"config": "8888", "id": "0"},
		{"config": "8888", "id": "1"},
	}
	for _, p := range want {
		pChan <- p
	}
	close(pChan)

	traceNames := make(chan string, 2)
	bridgeDone := make(chan struct{})
	go func() {
		defer close(bridgeDone)
		bridgeTraceIDsToNames(ctx, pChan, traceNames, tc, 1, q, true)
	}()

	var got []string
	for name := range traceNames {
		got = append(got, name)
	}
	// Simulate QueryTraces returning and running defer cancel() as soon as traceNames closes.
	cancel()
	require.Len(t, got, 2)

	select {
	case <-bridgeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bridgeTraceIDsToNames to exit")
	}

	cached, err := tc.GetTraceIds(context.Background(), 1, q)
	require.NoError(t, err)
	require.Equal(t, want, cached)
}
