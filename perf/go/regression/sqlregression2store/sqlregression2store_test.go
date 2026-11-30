// Copyright 2024 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sqlregression2store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/perf/go/alerts"
	alerts_mock "go.skia.org/infra/perf/go/alerts/mock"
	"go.skia.org/infra/perf/go/clustering2"
	"go.skia.org/infra/perf/go/config"
	"go.skia.org/infra/perf/go/dataframe"
	"go.skia.org/infra/perf/go/notifytypes"
	"go.skia.org/infra/perf/go/regression"
	"go.skia.org/infra/perf/go/sql/sqltest"
	"go.skia.org/infra/perf/go/stepfit"
	"go.skia.org/infra/perf/go/types"
	"go.skia.org/infra/perf/go/ui/frame"
)

const (
	alertId int64 = 1111
	subName       = "my-sub"
)

func setupStore(t *testing.T, alertsProvider alerts.ConfigProvider) *SQLRegression2Store {
	db := sqltest.NewSpannerDBForTests(t, "regstore")
	instanceConfig := &config.InstanceConfig{
		AllowMultipleRegressionsPerAlertId: true,
		Experiments:                        config.Experiments{RegressionsTraceIdField: false},
	}
	store, _ := New(db, alertsProvider, instanceConfig)
	return store
}

func readSpecificRegressionFromDb(ctx context.Context, t *testing.T, store *SQLRegression2Store, commitNumber types.CommitNumber, alertIdStr string) *regression.Regression {
	regressionsFromDb, err := store.Range(ctx, commitNumber, commitNumber)
	assert.Nil(t, err)
	reg := regressionsFromDb[commitNumber].ByAlertID[alertIdStr]
	return reg
}

func generateNewRegression(subname string) *regression.Regression {
	r := regression.NewRegression()
	r.Id = uuid.NewString()
	r.CommitNumber = 12345
	r.AlertId = alertId
	r.Bugs = []types.RegressionBug{}
	r.CreationTime = time.Now()
	r.IsImprovement = false
	r.MedianBefore = 1.0
	r.MedianAfter = 2.0
	r.SubscriptionName = subname

	r.PrevCommitNumber = 12340
	df := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{Offset: 1},
				{Offset: 2},
				{Offset: 3},
			},
			TraceSet: types.TraceSet{"test_trace_id": {}},
		},
	}
	clusterSummary := &clustering2.ClusterSummary{
		StepFit: &stepfit.StepFit{
			TurningPoint: 1,
		},
		Timestamp: time.Now(),
		Centroid:  []float32{1.0, 5.0, 5.0},
	}

	r.High = clusterSummary
	r.HighStatus = regression.TriageStatus{
		Status:  regression.Untriaged,
		Message: "",
	}
	r.Frame = df
	return r
}

func generateAndStoreNewRegression(ctx context.Context, t *testing.T, store *SQLRegression2Store, subname string) *regression.Regression {
	r := generateNewRegression(subname)
	_, err := store.WriteRegression(ctx, r, nil)
	assert.Nil(t, err)
	return r
}

func assertRegression(t *testing.T, expected *regression.Regression, actual *regression.Regression) {
	assert.Equal(t, expected.AlertId, actual.AlertId)
	assert.Equal(t, expected.CommitNumber, actual.CommitNumber)
	assert.Equal(t, expected.PrevCommitNumber, actual.PrevCommitNumber)
	assert.Equal(t, expected.IsImprovement, actual.IsImprovement)
	assert.Equal(t, expected.MedianBefore, actual.MedianBefore)
	assert.Equal(t, expected.MedianAfter, actual.MedianAfter)
	assert.Equal(t, expected.Frame, actual.Frame)
}

func skipTestIfSpannerEmulatorNotSupported(t *testing.T, err error) bool {
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			if strings.Contains(pgErr.Message, "Postgres function jsonb_exists_any(jsonb, text[]) is not supported") || strings.Contains(pgErr.Message, "Postgres function jsonb_exists(jsonb, text) is not supported") {
				// TODO(ansid): this can be removed when Spanner emulator image in gcloudsdk is updated.
				// To test if it can be removed already, remove and run tests with "--config=remote".
				t.Skip("Skiped test unsupported by Spanner emulator")
				return true
			}
		}
	}
	return false
}

// TestWriteRead_Success writes a regression to the database
// and verifies if it is read back correctly.
func TestWriteRead_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	r := generateAndStoreNewRegression(ctx, t, store, subName)

	regressionsFromDb, err := store.Range(ctx, r.CommitNumber, r.CommitNumber)
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	regressionsForCommit := regressionsFromDb[r.CommitNumber]
	assert.NotNil(t, regressionsForCommit)
	regressionByAlertId := regressionsForCommit.ByAlertID[alerts.IDToString(r.AlertId)]
	assert.NotNil(t, regressionByAlertId)
	assertRegression(t, r, regressionByAlertId)
}

// TestRead_Empty reads the database when it is empty
func TestRead_Empty(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Try reading items when db is empty.
	regressionsFromDb, err := store.Range(ctx, 1, 2)
	assert.Nil(t, err)
	assert.Empty(t, regressionsFromDb)

	// Now let's add an item and try to read non-existent items.
	r := generateAndStoreNewRegression(ctx, t, store, subName)

	regressionsFromDb, err = store.Range(ctx, r.CommitNumber+1, r.CommitNumber+2)
	assert.Nil(t, err)
	assert.Empty(t, regressionsFromDb)
}

// TestGetByIDs_Success reads the database using the
// ids of the created regressions.
func TestGetByIDs_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	r := generateAndStoreNewRegression(ctx, t, store, subName)
	r2 := generateAndStoreNewRegression(ctx, t, store, subName)

	// Improvements are anomalies, and they are stored, too.
	rImprovement := generateNewRegression(subName)
	err := store.populateRegression2Fields(rImprovement)
	require.NoError(t, err)
	rImprovement.IsImprovement = true
	err = store.writeSingleRegression(ctx, rImprovement, nil)
	assert.Nil(t, err)

	tests := []struct {
		name             string
		regressionIDs    []string
		expectedLen      int
		shouldContainIDs []string
	}{
		{
			name:             "two regressions",
			regressionIDs:    []string{r.Id, r2.Id},
			expectedLen:      2,
			shouldContainIDs: []string{r.Id, r2.Id},
		},
		{
			name:             "two regressions and one improvement",
			regressionIDs:    []string{r.Id, r2.Id, rImprovement.Id},
			expectedLen:      3,
			shouldContainIDs: []string{r.Id, r2.Id, rImprovement.Id},
		},
		{
			name:             "empty ids list",
			regressionIDs:    []string{},
			expectedLen:      0,
			shouldContainIDs: []string{},
		},
		{
			name:             "just the improvement",
			regressionIDs:    []string{rImprovement.Id},
			expectedLen:      1,
			shouldContainIDs: []string{rImprovement.Id},
		},
		{
			name:             "duplicate ids are ignored",
			regressionIDs:    []string{rImprovement.Id, rImprovement.Id, rImprovement.Id, r.Id, r.Id},
			expectedLen:      2,
			shouldContainIDs: []string{rImprovement.Id, r.Id},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regressions, err := store.GetByIDs(ctx, tc.regressionIDs)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedLen, len(regressions))
			for _, r := range regressions {
				assert.Contains(t, tc.shouldContainIDs, r.Id)
			}
		})
	}
}

// TestGetByLegacyKeys_Success reads the database using the
// legacy keys of the created regressions.
func TestGetByLegacyKeys_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	rLegacy1 := generateNewRegression(subName)
	err := store.populateRegression2Fields(rLegacy1)
	require.NoError(t, err)
	rLegacy1.LegacyKey = "legacy_key_1"
	err = store.writeSingleRegression(ctx, rLegacy1, nil)
	assert.Nil(t, err)

	rLegacy2 := generateNewRegression(subName)
	err = store.populateRegression2Fields(rLegacy2)
	require.NoError(t, err)
	rLegacy2.LegacyKey = "legacy_key_2"
	err = store.writeSingleRegression(ctx, rLegacy2, nil)
	assert.Nil(t, err)

	tests := []struct {
		name             string
		legacyKeys       []string
		expectedLen      int
		shouldContainIDs []string
	}{
		{
			name:             "two legacy keys",
			legacyKeys:       []string{"legacy_key_1", "legacy_key_2"},
			expectedLen:      2,
			shouldContainIDs: []string{rLegacy1.Id, rLegacy2.Id},
		},
		{
			name:             "one legacy key",
			legacyKeys:       []string{"legacy_key_1"},
			expectedLen:      1,
			shouldContainIDs: []string{rLegacy1.Id},
		},
		{
			name:             "empty legacy keys list",
			legacyKeys:       []string{},
			expectedLen:      0,
			shouldContainIDs: []string{},
		},
		{
			name:             "non-existent legacy key",
			legacyKeys:       []string{"legacy_key_unknown"},
			expectedLen:      0,
			shouldContainIDs: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regressions, err := store.GetByLegacyKeys(ctx, tc.legacyKeys)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedLen, len(regressions))
			for _, r := range regressions {
				assert.Contains(t, tc.shouldContainIDs, r.Id)
			}
		})
	}
}

// TestGetByIDs_Success reads the database using the
// ids of the created regressions.
func TestGetByRevision_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	generateRegression := func(previousCommit int64, commit int64) (r *regression.Regression) {
		r = generateNewRegression(subName)
		err := store.populateRegression2Fields(r)
		require.NoError(t, err)
		r.PrevCommitNumber = types.CommitNumber(previousCommit)
		r.CommitNumber = types.CommitNumber(commit)
		err = store.writeSingleRegression(ctx, r, nil)
		require.NoError(t, err)
		return
	}

	r100_200 := generateRegression(100, 200)
	r101_200 := generateRegression(101, 200)
	r300_301 := generateRegression(300, 301)

	tests := []struct {
		name             string
		revision         string
		shouldContainIDs []string
	}{
		{
			name:             "revision inside two regressions",
			revision:         "102",
			shouldContainIDs: []string{r100_200.Id, r101_200.Id},
		},
		{
			name:             "inside a regression and at the beginning of another",
			revision:         "101",
			shouldContainIDs: []string{r100_200.Id},
		},
		{
			name:             "beginning of a regression and before others",
			revision:         "100",
			shouldContainIDs: []string{},
		},
		{
			name:             "before all regressions",
			revision:         "99",
			shouldContainIDs: []string{},
		},
		{
			name:             "just before the end of regressions",
			revision:         "199",
			shouldContainIDs: []string{r100_200.Id, r101_200.Id},
		},
		{
			name:             "coinciding with the commit number of two regressions",
			revision:         "200",
			shouldContainIDs: []string{r100_200.Id, r101_200.Id},
		},
		{
			name:             "right after some regressions",
			revision:         "201",
			shouldContainIDs: []string{},
		},
		{
			name:             "inside a 1-wide regression",
			revision:         "301",
			shouldContainIDs: []string{r300_301.Id},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regressions, err := store.GetByRevision(ctx, tc.revision)
			assert.NoError(t, err)
			assert.Equal(t, len(tc.shouldContainIDs), len(regressions))
			for _, r := range regressions {
				assert.Contains(t, tc.shouldContainIDs, r.Id)
			}
		})
	}
}

// TestHighRegression_KMeans_Triage sets a High regression into the database, triages it
// and verifies that the data was updated correctly. The alert Algo is set to be KMeans.
func TestHighRegression_KMeans_Triage(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:  "1111",
		DisplayName: "Test Alert Config",
		Algo:        types.KMeansGrouping,
	}, nil)
	runClusterSummaryAndTriageTestNoTraceIdField(t, true, alertsProvider)
}

// TestLowRegression_KMeans_Triage sets a Low regression into the database, triages it
// and verifies that the data was updated correctly. The alert Algo is set to be KMeans.
func TestLowRegression_KMeans_Triage(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:  "1111",
		DisplayName: "Test Alert Config",
		Algo:        types.KMeansGrouping,
	}, nil)
	runClusterSummaryAndTriageTestNoTraceIdField(t, true, alertsProvider)
}

// TestHighRegression_Ind_Triage sets a High regression into the database, triages it
// and verifies that the data was updated correctly. The alert Algo is set to be
// StepFitGrouping (i.e Individual)
func TestHighRegression_Ind_Triage(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:  "1111",
		DisplayName: "Test Alert Config",
		Algo:        types.StepFitGrouping,
	}, nil)

	t.Run("no trace id field", func(t *testing.T) {
		runClusterSummaryAndTriageTestNoTraceIdField(t, true, alertsProvider)
	})
	t.Run("with trace id field", func(t *testing.T) {
		runClusterSummaryAndTriageTestWithTraceIdField(t, true, alertsProvider)
	})
}

// TestLowRegression_Ind_Triage sets a Low regression into the database, triages it
// and verifies that the data was updated correctly. The alert Algo is set to be
// StepFitGrouping (i.e Individual)
func TestLowRegression_Ind_Triage(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:  "1111",
		DisplayName: "Test Alert Config",
		Algo:        types.StepFitGrouping,
	}, nil)

	t.Run("no trace id field", func(t *testing.T) {
		runClusterSummaryAndTriageTestNoTraceIdField(t, true, alertsProvider)
	})
	t.Run("with trace id field", func(t *testing.T) {
		runClusterSummaryAndTriageTestWithTraceIdField(t, true, alertsProvider)
	})
}

func TestMixedRegressionWrite(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertIdStr := "1111"

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Add an item to the database.
	r := generateNewRegression(subName)
	r.Id = ""

	// Add another cluster summary to the same regression.
	r.Low = r.High
	_, err := store.WriteRegression(ctx, r, nil)
	assert.Nil(t, err)
	reg := readSpecificRegressionFromDb(ctx, t, store, r.CommitNumber, alertIdStr)
	assert.NotNil(t, reg)
	assert.NotNil(t, reg.High)
	assert.NotNil(t, reg.Low)
}

func TestRangeFiltered(t *testing.T) {
	const (
		traceKey1           = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test1,"
		traceKey2           = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test2,"
		nonExistentTraceKey = "non-existent-trace"
	)
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Add a regression with trace key 1.
	r1 := generateNewRegression(subName)
	r1.CommitNumber = 12345
	r1.Frame.DataFrame.TraceSet = types.TraceSet{traceKey1: {}}
	_, err := store.WriteRegression(ctx, r1, nil)
	assert.Nil(t, err)

	// Add a regression with trace key 2.
	r2 := generateNewRegression(subName)
	r2.CommitNumber = 12346
	r2.Frame.DataFrame.TraceSet = types.TraceSet{traceKey2: {}}
	_, err = store.WriteRegression(ctx, r2, nil)
	assert.Nil(t, err)

	// Filter by trace key 1.
	regressionsFromDb, err := store.RangeFiltered(ctx, r1.CommitNumber, r1.CommitNumber, []string{traceKey1})
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 1)
	assertRegression(t, r1, regressionsFromDb[0])

	// Filter by trace key 2.
	regressionsFromDb, err = store.RangeFiltered(ctx, r2.CommitNumber, r2.CommitNumber, []string{traceKey2})
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 1)
	assertRegression(t, r2, regressionsFromDb[0])

	// Filter by both trace keys.
	regressionsFromDb, err = store.RangeFiltered(ctx, r1.CommitNumber, r2.CommitNumber, []string{traceKey1, traceKey2})
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 2)

	// Filter by a non-existent trace key.
	regressionsFromDb, err = store.RangeFiltered(ctx, r1.CommitNumber, r2.CommitNumber, []string{nonExistentTraceKey})
	assert.Nil(t, err)
	assert.Empty(t, regressionsFromDb)
}

func TestRangeFiltered_Overlap(t *testing.T) {
	const (
		traceKey1 = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test1,"
	)
	alertsProvider := alerts_mock.NewConfigProvider(t)

	// Enable anomaly_bounds refiner to use the new range overlap query
	instanceConfig := &config.InstanceConfig{
		AllowMultipleRegressionsPerAlertId: true,
		Experiments:                        config.Experiments{RegressionsTraceIdField: false},
		AnomalyConfig: config.AnomalyConfig{
			DefaultRefiner: "anomaly_bounds",
		},
	}
	db := sqltest.NewSpannerDBForTests(t, "regstore")
	store, _ := New(db, alertsProvider, instanceConfig)
	ctx := context.Background()

	// Add a regression into the database with range [2, 10]
	r1 := generateNewRegression(subName)
	r1.PrevCommitNumber = 2
	r1.CommitNumber = 10
	r1.Frame.DataFrame.TraceSet = types.TraceSet{traceKey1: {}}
	_, err := store.WriteRegression(ctx, r1, nil)
	assert.Nil(t, err)

	queryPairs := []struct {
		name        string
		queryPrev   types.CommitNumber
		queryCommit types.CommitNumber
		shouldMatch bool
	}{
		{"database (2, 10] vs query (5, 15] (overlap)", 5, 15, true},
		{"database (2, 10] vs query (0, 5] (overlap)", 0, 5, true},
		{"database (2, 10] vs query (3, 8] (full enclosed)", 3, 8, true},
		{"database (2, 10] vs query (0, 15] (fully enclosing)", 0, 15, true},
		{"database (2, 10] vs query (0, 1] (no overlap, strictly before)", 0, 1, false},
		{"database (2, 10] vs query (11, 15] (no overlap, strictly after)", 11, 15, false},
		{"database (2, 10] vs query (10, 15] (boundary overlap left)", 10, 15, false},
		{"database (2, 10] vs query (0, 2] (boundary overlap right)", 0, 2, false},
		{"database (2, 10] vs query (2, 10] (exact match)", 2, 10, true},
		{"database (2, 10] vs query (5, 10] (right aligned overlap)", 5, 10, true},
		{"database (2, 10] vs query (2, 5] (left aligned overlap)", 2, 5, true},
		{"database (2, 10] vs query (Bad, 5] (overlap inside)", types.BadCommitNumber, 5, true},
		{"database (2, 10] vs query (Bad, 1] (no overlap, strictly before)", types.BadCommitNumber, 1, false},
		{"database (2, 10] vs query (Bad, 11] (no overlap, strictly after)", types.BadCommitNumber, 11, false},
		{"database (2, 10] vs query (Bad, 2] (no overlap, strictly after)", types.BadCommitNumber, 2, false},
		{"database (2, 10] vs query (Bad, 10] (no overlap, strictly after)", types.BadCommitNumber, 10, true},
	}

	for _, tc := range queryPairs {
		t.Run(tc.name, func(t *testing.T) {
			// readModifyWriteCompat exercises the query with the specific traceName.
			found := false
			commitRange := regression.AnomalyCommitRange{
				CommitNumber:        tc.queryCommit,
				PrevCommitNumber:    tc.queryPrev,
				DisplayCommitNumber: tc.queryCommit,
			}
			_, err := store.readModifyWriteCompat(ctx, commitRange, alerts.IDToString(alertId), "", traceKey1, false, func(r *regression.Regression) (bool, error) {
				// If cb is called with an existing regression (PrevCommitNumber = 2, CommitNumber = 10), then it found it.
				// If cb is called with a NewRegression (PrevCommitNumber = 0, CommitNumber = queryCommit), then it wasn't found.
				if r.PrevCommitNumber == 2 && r.CommitNumber == 10 {
					found = true
				}
				return false, nil // don't actually update it
			})

			if skipTestIfSpannerEmulatorNotSupported(t, err) {
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, tc.shouldMatch, found, "Expected overlap match: %v, but got: %v", tc.shouldMatch, found)
		})
	}
}

func runClusterSummaryAndTriageTestNoTraceIdField(t *testing.T, isHighRegression bool, alertsProvider alerts.ConfigProvider) {
	store := setupStore(t, alertsProvider)
	runClusterSummaryAndTriageTest(t, isHighRegression, alertsProvider, store)
}

func runClusterSummaryAndTriageTestWithTraceIdField(t *testing.T, isHighRegression bool, alertsProvider alerts.ConfigProvider) {
	store := setupStore(t, alertsProvider)
	store.instanceConfig.Experiments.RegressionsTraceIdField = true
	runClusterSummaryAndTriageTest(t, isHighRegression, alertsProvider, store)
}

func runClusterSummaryAndTriageTest(t *testing.T, isHighRegression bool, alertsProvider alerts.ConfigProvider, store *SQLRegression2Store) {
	ctx := context.Background()

	// Add an item to the database.
	r := generateNewRegression(subName)

	alertIdStr := alerts.IDToString(r.AlertId)
	clusterSummary := &clustering2.ClusterSummary{
		Centroid: []float32{1.0, 2.0, 3.0},
		StepFit: &stepfit.StepFit{
			TurningPoint: 1,
		},
	}

	var success bool
	var err error
	frameResponse := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{
					Offset: 1,
				},
				{
					Offset: 2,
				},
				{
					Offset: 3,
				},
			},
			TraceSet: types.TraceSet{"test_trace_id": {}},
		},
	}
	commitRange := regression.AnomalyCommitRange{
		CommitNumber:        r.CommitNumber,
		PrevCommitNumber:    r.PrevCommitNumber,
		DisplayCommitNumber: r.CommitNumber,
	}
	if isHighRegression {
		// Set a high regression.
		success, _, err = store.SetHigh(ctx, commitRange, alertIdStr, frameResponse, clusterSummary)
	} else {
		// Set a low regression.
		success, _, err = store.SetLow(ctx, commitRange, alertIdStr, frameResponse, clusterSummary)
	}
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	assert.True(t, success)
	// Read the regression and verify that High value was set correctly.
	reg := readSpecificRegressionFromDb(ctx, t, store, r.CommitNumber, alertIdStr)
	assert.NotNil(t, reg)

	if isHighRegression {
		assert.NotNil(t, reg.High)
		assert.Nil(t, reg.Low)
		assert.Equal(t, clusterSummary, reg.High)
	} else {
		assert.NotNil(t, reg.Low)
		assert.Nil(t, reg.High)
		assert.Equal(t, clusterSummary, reg.Low)
	}

	triageStatus := regression.TriageStatus{
		Status:  regression.Negative,
		Message: "Test",
	}

	// Set the triage value in the db.
	if isHighRegression {
		err = store.TriageHigh(ctx, r.CommitNumber, alertIdStr, triageStatus)
	} else {
		err = store.TriageLow(ctx, r.CommitNumber, alertIdStr, triageStatus)
	}

	assert.Nil(t, err)

	// Now read the regression and verify that this value was applied correctly.
	reg = readSpecificRegressionFromDb(ctx, t, store, r.CommitNumber, alertIdStr)

	if isHighRegression {
		assert.Equal(t, triageStatus, reg.HighStatus)
		assert.Equal(t, regression.TriageStatus{}, reg.LowStatus)
	} else {
		assert.Equal(t, triageStatus, reg.LowStatus)
		assert.Equal(t, regression.TriageStatus{}, reg.HighStatus)
	}
}

// TestGetRegressionsBySubName tests the GetRegressionsBySubName method.
func TestGetRegressionsBySubName(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// 1. Setup: Insert two regressions to test sorting and pagination.
	r1 := generateAndStoreNewRegression(ctx, t, store, subName)
	r2 := generateAndStoreNewRegression(ctx, t, store, subName)
	rImp := generateNewRegression(subName)
	err := store.populateRegression2Fields(rImp)
	require.NoError(t, err)
	rImp.Frame.DataFrame.ParamSet = map[string][]string{
		"improvement_direction": {"down"},
	}
	if rImp.High != nil && rImp.High.StepFit != nil {
		rImp.High.StepFit.Status = stepfit.LOW
	}
	_, err = store.WriteRegression(ctx, rImp, nil)
	assert.Nil(t, err)

	// Ensure r1 is older than r2.
	olderTime := time.Now().Add(-1 * time.Hour)
	_, err = store.db.Exec(ctx, "UPDATE Regressions2 SET creation_time = $1 WHERE id = $2", olderTime, r1.Id)
	require.NoError(t, err)

	// 2. Associate all regressions with the same subscription (sub_name).
	setupAlertSubName := func(alertID int64, subName string) {
		query := `
			INSERT INTO Alerts (id, sub_name)
			VALUES ($1, $2)
			ON CONFLICT (id)
			DO UPDATE SET
				id = EXCLUDED.id,
				sub_name = EXCLUDED.sub_name`
		_, err := store.db.Exec(ctx, query, alertID, subName)
		require.NoError(t, err)
	}
	setupAlertSubName(r1.AlertId, "my-sub")
	setupAlertSubName(r2.AlertId, "my-sub")
	setupAlertSubName(rImp.AlertId, "my-sub")

	// Sorted from newest to oldest
	rIds := []string{rImp.Id, r2.Id, r1.Id}

	// 3. Test cases.
	tests := []struct {
		name         string
		subName      string
		limit        int
		offset       int
		expectedLen  int
		improvements bool
		showTriaged  bool
		// expectedIDs is used to verify the exact order of return
		expectedIDs []string
	}{
		{
			name:         "happy path - get all (newest first)",
			subName:      "my-sub",
			limit:        10,
			offset:       0,
			expectedLen:  3,
			improvements: true,
			showTriaged:  true,
			expectedIDs:  rIds,
		},
		{
			name:         "pagination - limit 1 (get newest)",
			subName:      "my-sub",
			limit:        1,
			offset:       0,
			expectedLen:  1,
			improvements: true,
			showTriaged:  true,
			expectedIDs:  []string{rImp.Id},
		},
		{
			name:         "pagination - get oldest via offset manipulation",
			subName:      "my-sub",
			limit:        10,
			offset:       len(rIds) - 1,
			expectedLen:  1,
			improvements: true,
			showTriaged:  true,
			expectedIDs:  []string{r1.Id},
		},
		{
			name:         "no regressions for sub name",
			subName:      "non-existent-sub",
			limit:        10,
			offset:       0,
			expectedLen:  0,
			improvements: true,
			showTriaged:  true,
			expectedIDs:  []string{},
		},
		{
			name:         "limit 0 returns nothing",
			subName:      "my-sub",
			limit:        0,
			offset:       0,
			expectedLen:  0,
			improvements: true,
			showTriaged:  true,
			expectedIDs:  []string{},
		},
		{
			name:         "hide improvements",
			subName:      "my-sub",
			limit:        10,
			offset:       0,
			expectedLen:  2,
			improvements: false,
			showTriaged:  true,
			expectedIDs:  []string{r2.Id, r1.Id}, // Expect r2 (newer) then r1 (older)
		},
		{
			name:         "hide triaged returns oldest first",
			subName:      "my-sub",
			limit:        10,
			offset:       0,
			expectedLen:  3,
			improvements: true,
			showTriaged:  false,
			expectedIDs:  []string{r1.Id, r2.Id, rImp.Id},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := regression.GetAnomalyListRequest{
				SubName:             tc.subName,
				PaginationOffset:    tc.offset,
				IncludeImprovements: tc.improvements,
				IncludeTriaged:      tc.showTriaged,
			}
			regs, err := store.GetRegressionsBySubName(ctx, req, tc.limit)
			require.NoError(t, err)
			assert.Len(t, regs, tc.expectedLen)

			// Verify the order
			if tc.expectedLen > 0 {
				for i, expectedID := range tc.expectedIDs {
					assert.Equal(t, expectedID, regs[i].Id, "Regression at index %d did not match expected ID", i)
				}
			}
		})
	}
}

// TestGetRegressionsBySubName tests the GetRegressionsBySubName method.
func TestGetRegressionsBySubName_ShowHideTriaged(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Untriaged anomaly
	rUntriaged := generateAndStoreNewRegression(ctx, t, store, subName)
	// Both FileBug and AssociateAlerts just executes SetBugID (consider integration testing)
	rBugAssociated := generateAndStoreNewRegression(ctx, t, store, subName)
	err := store.SetBugID(ctx, []string{rBugAssociated.Id}, 1)
	require.NoError(t, err)
	// First associate a bug, then reset
	rReset := generateAndStoreNewRegression(ctx, t, store, subName)
	err = store.SetBugID(ctx, []string{rReset.Id}, 1)
	require.NoError(t, err)
	err = store.ResetAnomalies(ctx, []string{rReset.Id})
	require.NoError(t, err)
	// Ignore anomaly
	rIgnore := generateAndStoreNewRegression(ctx, t, store, subName)
	err = store.IgnoreAnomalies(ctx, []string{rIgnore.Id})
	require.NoError(t, err)

	rIds := []string{rIgnore.Id, rReset.Id, rBugAssociated.Id, rUntriaged.Id}

	// Associate all regressions with the same subscription (sub_name).
	setupAlertSubName := func(alertID int64, subName string) {
		query := `
			INSERT INTO Alerts (id, sub_name)
			VALUES ($1, $2)
			ON CONFLICT (id)
			DO UPDATE SET
				id = EXCLUDED.id,
				sub_name = EXCLUDED.sub_name`
		_, err := store.db.Exec(ctx, query, alertID, subName)
		require.NoError(t, err)
	}
	setupAlertSubName(rUntriaged.AlertId, subName)
	setupAlertSubName(rBugAssociated.AlertId, subName)
	setupAlertSubName(rIgnore.AlertId, subName)
	setupAlertSubName(rReset.AlertId, subName)

	// 3. Test cases.
	tests := []struct {
		name        string
		showTriaged bool
		// expectedIDs is used to verify the exact order of return
		expectedIDs []string
	}{
		{
			name:        "Hide triaged",
			showTriaged: false,
			expectedIDs: []string{rReset.Id, rUntriaged.Id},
		},
		{
			name:        "Show triaged",
			showTriaged: true,
			expectedIDs: rIds,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := regression.GetAnomalyListRequest{
				SubName:             subName,
				IncludeImprovements: false,
				IncludeTriaged:      tc.showTriaged,
			}
			regs, err := store.GetRegressionsBySubName(ctx, req, 50)
			require.NoError(t, err)
			assert.Len(t, regs, len(tc.expectedIDs))

			ids := make([]string, len(regs))
			for i, r := range regs {
				ids[i] = r.Id
			}

			for _, id := range tc.expectedIDs {
				require.Contains(t, ids, id)
			}
		})
	}
}

func TestSetBugID_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	// Insert some regressions to update.
	regressions := []*regression.Regression{
		generateNewRegression(subName),
		generateNewRegression(subName),
		generateNewRegression(subName),
	}
	regIDs := []string{}
	for _, reg := range regressions {
		_, err := store.WriteRegression(ctx, reg, nil)
		require.NoError(t, err)
		regIDs = append(regIDs, reg.Id)
	}

	bugID := 12345
	idsToUpdate := []string{regIDs[0], regIDs[1]}

	err := store.SetBugID(ctx, idsToUpdate, bugID)
	require.NoError(t, err)

	// Verify that the bug_id was updated for reg1 and reg2.
	for _, id := range idsToUpdate {
		regs, err := store.GetByIDs(ctx, []string{id})
		require.NoError(t, err)
		require.Len(t, regs, 1)
		assert.Equal(t, 1, len(regs[0].Bugs))
		assert.Equal(t, fmt.Sprint(bugID), regs[0].Bugs[0].BugId)
		assert.Equal(t, regression.Negative, regs[0].HighStatus.Status)
	}

	// Verify that bug_id was not updated for reg3.
	regs, err := store.GetByIDs(ctx, []string{regIDs[2]})
	require.NoError(t, err)
	require.Len(t, regs, 1)
	assert.Equal(t, 0, len(regs[0].Bugs))
	assert.NotEqual(t, regression.Negative, regs[0].HighStatus.Status)
}

func TestSetBugID_NoIDs(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	err := store.SetBugID(ctx, []string{}, 12345)
	require.NoError(t, err)
}

func TestResetAnomalies_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	// Insert some regressions to update.
	regressions := []*regression.Regression{
		generateNewRegression(subName),
		generateNewRegression(subName),
		generateNewRegression(subName),
	}

	bugIdDefault := int64(1)
	statusDefault := regression.Negative
	messageDefault := "foo"

	regIDs := []string{}
	for _, reg := range regressions {
		// set the following fields to see if reset works.
		reg.Bugs = []types.RegressionBug{{BugId: fmt.Sprint(bugIdDefault), Type: types.ManualTriage}}
		reg.HighStatus.Status = statusDefault
		reg.HighStatus.Message = messageDefault
		_, err := store.WriteRegression(ctx, reg, nil)
		require.NoError(t, err)
		regIDs = append(regIDs, reg.Id)
	}

	idsToUpdate := []string{regIDs[0], regIDs[1]}

	err := store.ResetAnomalies(ctx, idsToUpdate)
	require.NoError(t, err)

	// Verify that the bug_id and triage status were updated for reg1 and reg2.
	for _, id := range idsToUpdate {
		regs, err := store.GetByIDs(ctx, []string{id})
		require.NoError(t, err)
		require.Len(t, regs, 1)
		assert.Equal(t, 0, len(regs[0].Bugs))
		// generateNewRegression sets High, so we expect HighStatus to be updated.
		assert.Equal(t, regression.Untriaged, regs[0].HighStatus.Status)
		assert.Equal(t, regression.ResetMessage, regs[0].HighStatus.Message)
	}

	// Verify that nothing was updated for reg3.
	regs, err := store.GetByIDs(ctx, []string{regIDs[2]})
	require.NoError(t, err)
	require.Len(t, regs, 1)
	assert.Equal(t, 1, len(regs[0].Bugs))
	assert.Equal(t, fmt.Sprint(1), regs[0].Bugs[0].BugId)
	assert.NotEqual(t, regression.Untriaged, regs[0].HighStatus.Status)
	assert.Equal(t, statusDefault, regs[0].HighStatus.Status)
	assert.Equal(t, messageDefault, regs[0].HighStatus.Message)
}

func TestIgnoreAnomalies_Success(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	// Insert some regressions to update.
	regressions := []*regression.Regression{
		generateNewRegression(subName),
		generateNewRegression(subName),
		generateNewRegression(subName),
	}
	regIDs := []string{}
	for _, reg := range regressions {
		_, err := store.WriteRegression(ctx, reg, nil)
		require.NoError(t, err)
		regIDs = append(regIDs, reg.Id)
	}

	idsToUpdate := []string{regIDs[0], regIDs[1]}

	err := store.IgnoreAnomalies(ctx, idsToUpdate)
	require.NoError(t, err)

	// Verify that the triage status was updated for reg1 and reg2.
	for _, id := range idsToUpdate {
		regs, err := store.GetByIDs(ctx, []string{id})
		require.NoError(t, err)
		require.Len(t, regs, 1)
		// generateNewRegression sets High, so we expect HighStatus to be updated.
		assert.Equal(t, regression.Ignored, regs[0].HighStatus.Status)
		assert.Equal(t, regression.IgnoredMessage, regs[0].HighStatus.Message)
	}

	// Verify that nothing was updated for reg3.
	regs, err := store.GetByIDs(ctx, []string{regIDs[2]})
	require.NoError(t, err)
	require.Len(t, regs, 1)
	assert.NotEqual(t, regression.Ignored, regs[0].HighStatus.Status)
}

func TestNudgeAndResetAnomalies_ResetsStatus(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()
	// Insert some regressions to update.
	regressions := []*regression.Regression{
		generateNewRegression(subName),
		generateNewRegression(subName),
		generateNewRegression(subName),
	}
	// store.TriageHigh sets status and message on all regressions with the same commit number and alert id.
	// That's why we change this regression to be on a different commit number.
	regressions[2].CommitNumber = regressions[2].CommitNumber + 1
	bugIdDefault := int64(1)
	statusDefault := regression.Negative
	messageDefault := "foo"

	regIDs := []string{}
	for _, reg := range regressions {
		reg.Bugs = []types.RegressionBug{{BugId: fmt.Sprint(bugIdDefault), Type: types.ManualTriage}}
		reg.HighStatus = regression.TriageStatus{
			Status:  statusDefault,
			Message: messageDefault,
		}
		_, err := store.WriteRegression(ctx, reg, nil)
		require.NoError(t, err)
		regIDs = append(regIDs, reg.Id)
	}

	// Set a bug ID and triage status for the first regression to verify it gets reset.
	err := store.SetBugID(ctx, []string{regIDs[0]}, 12345)
	require.NoError(t, err)
	err = store.TriageHigh(ctx, regressions[0].CommitNumber, alerts.IDToString(regressions[0].AlertId), regression.TriageStatus{Status: regression.Positive, Message: "foo"})
	require.NoError(t, err)

	idsToUpdate := []string{regIDs[0], regIDs[1]}
	validDisplayCommitNumber := types.CommitNumber(12342)

	err = store.NudgeAndResetAnomalies(ctx, idsToUpdate, validDisplayCommitNumber)
	require.NoError(t, err)

	// Verify that the bug_id and triage status were updated for reg1 and reg2.
	for _, id := range idsToUpdate {
		regs, err := store.GetByIDs(ctx, []string{id})
		require.NoError(t, err)
		require.Len(t, regs, 1)
		assert.Equal(t, 0, len(regs[0].Bugs))
		// CommitNumber and PrevCommitNumber should NOT change.
		assert.Equal(t, types.CommitNumber(12345), regs[0].CommitNumber)
		assert.Equal(t, types.CommitNumber(12340), regs[0].PrevCommitNumber)
		// DisplayCommitNumber should be updated.
		assert.Equal(t, validDisplayCommitNumber, regs[0].DisplayCommitNumber)
		// generateNewRegression sets High, so we expect HighStatus to be updated.
		assert.Equal(t, regression.Untriaged, regs[0].HighStatus.Status)
		assert.Equal(t, regression.NudgedMessage, regs[0].HighStatus.Message)
	}
	// Verify that nothing was updated for reg3.
	regs, err := store.GetByIDs(ctx, []string{regIDs[2]})
	require.NoError(t, err)
	require.Len(t, regs, 1)
	assert.Equal(t, 1, len(regs[0].Bugs))
	assert.Equal(t, fmt.Sprint(bugIdDefault), regs[0].Bugs[0].BugId)
	assert.Equal(t, statusDefault, regs[0].HighStatus.Status)
	assert.Equal(t, messageDefault, regs[0].HighStatus.Message)
}

func TestNudgeAndResetAnomalies_OutOfRange(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	r := generateNewRegression(subName)
	_, err := store.WriteRegression(ctx, r, nil)
	require.NoError(t, err)

	// Range is (12340, 12345]
	// Try to nudge to 12346 (above range)
	err = store.NudgeAndResetAnomalies(ctx, []string{r.Id}, 12346)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")

	// Try to nudge to 12340 (equal to prev, exclusive)
	err = store.NudgeAndResetAnomalies(ctx, []string{r.Id}, 12340)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestGetSubscriptionsForRegressions(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Anomalies imported from legacy don't have an alert.
	alertMissingBecauseLegacyRegression := int64(-1)

	alertId2 := int64(2)
	alertId3 := int64(3)
	alertId4 := int64(4)
	component1 := "123456"
	component2 := "123467"

	// 1. Setup: Insert regressions, alerts, and subscriptions.
	reg1 := generateNewRegression("sub1")
	reg1.AlertId = alertMissingBecauseLegacyRegression
	_, err := store.WriteRegression(ctx, reg1, nil)
	assert.Nil(t, err)

	reg2 := generateNewRegression("sub2")
	reg2.AlertId = alertId2
	_, err = store.WriteRegression(ctx, reg2, nil)
	assert.Nil(t, err)

	reg3WithoutSubscription := generateNewRegression("sub-without-subscription")
	reg3WithoutSubscription.AlertId = alertId3
	_, err = store.WriteRegression(ctx, reg3WithoutSubscription, nil)
	assert.Nil(t, err)

	reg4inactiveSub := generateNewRegression("sub_inactive")
	reg4inactiveSub.AlertId = alertId4
	_, err = store.WriteRegression(ctx, reg4inactiveSub, nil)
	assert.Nil(t, err)

	// Setup Alerts
	setupAlert := func(alertID int64, subName string, subRevision string) {
		query := `
			INSERT INTO Alerts (id, sub_name, sub_revision)
			VALUES ($1, $2, $3)
			ON CONFLICT (id)
			DO UPDATE SET
				id = EXCLUDED.id,
				sub_name = EXCLUDED.sub_name,
				sub_revision = EXCLUDED.sub_revision`
		_, err := store.db.Exec(ctx, query, alertID, subName, subRevision)
		require.NoError(t, err)
	}
	setupAlert(reg1.AlertId, "sub1", "1")
	setupAlert(reg2.AlertId, "sub2", "1")
	setupAlert(reg3WithoutSubscription.AlertId, "sub-without-subscription", "1")
	setupAlert(reg4inactiveSub.AlertId, "sub_inactive", "1")

	// Setup Subscriptions
	setupSubscription := func(name string, revision string, component string, active bool) {
		query := `
			INSERT INTO Subscriptions (name, revision, bug_component, is_active)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (name, revision)
			DO UPDATE SET
				name = EXCLUDED.name,
				revision = EXCLUDED.revision,
				bug_component = EXCLUDED.bug_component,
				is_active = EXCLUDED.is_active`
		_, err := store.db.Exec(ctx, query, name, revision, component, active)
		require.NoError(t, err)
	}
	setupSubscription("sub1", "1", component1, true)
	setupSubscription("sub2", "1", component2, true)
	setupSubscription("sub_inactive", "1", component2, false)

	// 2. Test Cases
	tests := []struct {
		name                  string
		regressionIDs         []string
		expectedRegressionIDs []string
		expectedBugComponents []string
		expectError           bool
		expectedErrorContains string
	}{
		{
			name:                  "happy path - get multiple subscriptions",
			regressionIDs:         []string{reg1.Id, reg2.Id},
			expectedRegressionIDs: []string{reg1.Id, reg2.Id},
			expectedBugComponents: []string{component1, component2},
		},
		{
			name:                  "single regression",
			regressionIDs:         []string{reg1.Id},
			expectedRegressionIDs: []string{reg1.Id},
			expectedBugComponents: []string{component1},
		},
		{
			name:                  "regression without subscription",
			regressionIDs:         []string{reg3WithoutSubscription.Id},
			expectedRegressionIDs: nil,
			expectedBugComponents: nil,
		},
		{
			name:                  "non-existent regression ID",
			regressionIDs:         []string{"non-existent-id"},
			expectedRegressionIDs: nil,
			expectedBugComponents: nil,
		},
		{
			name:                  "empty regression IDs",
			regressionIDs:         []string{},
			expectedRegressionIDs: nil,
			expectedBugComponents: nil,
		},
		{
			name:                  "mixed existent and non-existent",
			regressionIDs:         []string{reg1.Id, "non-existent-id"},
			expectedRegressionIDs: []string{reg1.Id},
			expectedBugComponents: []string{component1},
		},
		{
			name:                  "inactive sub",
			regressionIDs:         []string{reg4inactiveSub.Id},
			expectedRegressionIDs: []string{},
			expectedBugComponents: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regressionIDs, subs, err := store.GetSubscriptionsForRegressions(ctx, tc.regressionIDs)

			if tc.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedErrorContains)
				return
			}

			require.NoError(t, err)
			assert.ElementsMatch(t, tc.expectedRegressionIDs, regressionIDs)

			if len(tc.expectedBugComponents) > 0 {
				bugComponents := []string{}
				for _, sub := range subs {
					bugComponents = append(bugComponents, sub.BugComponent)
				}
				assert.ElementsMatch(t, tc.expectedBugComponents, bugComponents)
			} else {
				assert.Empty(t, subs)
			}
		})
	}
}

func TestGetBugIdsForRegressions(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Test case 1: No bugs.
	t.Run("No bugs", func(t *testing.T) {
		r := generateAndStoreNewRegression(ctx, t, store, subName)
		regressions, err := store.GetBugIdsForRegressions(ctx, []*regression.Regression{r})
		require.NoError(t, err)
		require.Len(t, regressions, 1)
		assert.Empty(t, regressions[0].Bugs)
		assert.True(t, regressions[0].AllBugsFetched)
	})

	// Test case 2: Manual bug only.
	t.Run("Manual bug only", func(t *testing.T) {
		r := generateNewRegression(subName)
		manualBug := types.RegressionBug{BugId: "12345", Type: types.ManualTriage}
		r.Bugs = []types.RegressionBug{manualBug}
		_, err := store.WriteRegression(ctx, r, nil)
		require.NoError(t, err)

		// Get the regression from DB to make sure manual bug is loaded.
		regressionsFromDB, err := store.GetByIDs(ctx, []string{r.Id})
		require.NoError(t, err)
		require.Len(t, regressionsFromDB, 1)

		regressions, err := store.GetBugIdsForRegressions(ctx, regressionsFromDB)
		require.NoError(t, err)
		require.Len(t, regressions, 1)
		assert.ElementsMatch(t, []types.RegressionBug{manualBug}, regressions[0].Bugs)
		assert.True(t, regressions[0].AllBugsFetched)
	})

	// Test case 3: Auto-triaged bug.
	t.Run("Auto-triaged bug", func(t *testing.T) {
		r := generateAndStoreNewRegression(ctx, t, store, subName)
		agID := uuid.NewString()
		reportedIssueID := "123456"
		_, err := store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber, reportedIssueID)
		require.NoError(t, err)

		regressions, err := store.GetBugIdsForRegressions(ctx, []*regression.Regression{r})
		require.NoError(t, err)
		require.Len(t, regressions, 1)
		expectedBugs := []types.RegressionBug{
			{BugId: reportedIssueID, Type: types.AutoTriage},
		}
		assert.ElementsMatch(t, expectedBugs, regressions[0].Bugs)
		assert.True(t, regressions[0].AllBugsFetched)
	})

	// Test case 4: Auto-triaged bug with invalid (start > end) groups.
	// We have to filter out groups with start > end revisions as they are incorrect.
	t.Run("Auto-triaged bug with invalid groups", func(t *testing.T) {
		r := generateAndStoreNewRegression(ctx, t, store, subName)
		agID := uuid.NewString()
		reportedIssueID := "123456"
		_, err := store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber, reportedIssueID)
		require.NoError(t, err)

		agID2 := uuid.NewString()
		reportedIssueID2 := "67"
		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID2, []string{r.Id}, r.CommitNumber+1, r.CommitNumber, reportedIssueID2)
		require.NoError(t, err)

		regressions, err := store.GetBugIdsForRegressions(ctx, []*regression.Regression{r})
		require.NoError(t, err)
		require.Len(t, regressions, 1)
		expectedBugs := []types.RegressionBug{
			{BugId: reportedIssueID, Type: types.AutoTriage},
		}
		assert.ElementsMatch(t, expectedBugs, regressions[0].Bugs)
		assert.True(t, regressions[0].AllBugsFetched)
	})

	// Test case 5: Auto-bisect bug from culprit (group_issue_map).
	t.Run("Auto-bisect bug from group_issue_map", func(t *testing.T) {
		r := generateAndStoreNewRegression(ctx, t, store, subName)
		r2 := generateAndStoreNewRegression(ctx, t, store, subName)
		agID := uuid.NewString()
		agID2 := uuid.NewString()
		culpritID := uuid.NewString()
		bisectIssueID := "1234567"
		bisectIssueID2 := "12345672"
		groupIssueMap := fmt.Sprintf(`{"%s": "%s", "%s": "%s"}`, agID, bisectIssueID, agID2, bisectIssueID2)

		_, err := store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end)
			VALUES ($1, $2, $3, $4)`,
			agID, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber)
		require.NoError(t, err)

		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end)
			VALUES ($1, $2, $3, $4)`,
			agID2, []string{r2.Id}, r2.PrevCommitNumber, r2.CommitNumber)
		require.NoError(t, err)

		_, err = store.db.Exec(ctx, `
			INSERT INTO Culprits (id, host, project, ref, revision, anomaly_group_ids, group_issue_map, issue_ids)
			VALUES ($1, 'host', 'project', 'ref', 'rev', $2, $3, $4)`,
			culpritID, []string{agID, agID2}, groupIssueMap, []string{bisectIssueID, bisectIssueID2})
		require.NoError(t, err)

		regressions, err := store.GetBugIdsForRegressions(ctx, []*regression.Regression{r})
		require.NoError(t, err)
		require.Len(t, regressions, 1)
		expectedBugs := []types.RegressionBug{
			{BugId: bisectIssueID, Type: types.AutoBisect},
		}
		assert.ElementsMatch(t, expectedBugs, regressions[0].Bugs)
	})

	// Test case 6: All bug types together.
	t.Run("All bug types together", func(t *testing.T) {
		r := generateNewRegression(subName)
		manualBug := types.RegressionBug{BugId: "123", Type: types.ManualTriage}
		r.Bugs = []types.RegressionBug{manualBug}
		_, err := store.WriteRegression(ctx, r, nil)
		require.NoError(t, err)

		// Auto-triage bug
		agID1 := uuid.NewString()
		reportedIssueID := "456"
		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID1, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber, reportedIssueID)
		require.NoError(t, err)

		// Auto-bisect bug
		agID2 := uuid.NewString()
		culpritID := uuid.NewString()
		bisectIssueID := "789"
		groupIssueMap := fmt.Sprintf(`{"%s": "%s"}`, agID2, bisectIssueID)
		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end)
			VALUES ($1, $2, $3, $4)`,
			agID2, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber)
		require.NoError(t, err)
		_, err = store.db.Exec(ctx, `
			INSERT INTO Culprits (id, host, project, ref, revision, anomaly_group_ids, group_issue_map, issue_ids)
			VALUES ($1, 'host', 'project', 'ref', 'rev', $2, $3, $4)`,
			culpritID, []string{agID2}, groupIssueMap, []string{bisectIssueID})
		require.NoError(t, err)

		// Fetch the manual bug first.
		regressionsFromDB, err := store.GetByIDs(ctx, []string{r.Id})
		require.NoError(t, err)
		require.Len(t, regressionsFromDB, 1)

		regressions, err := store.GetBugIdsForRegressions(ctx, regressionsFromDB)
		require.NoError(t, err)
		require.Len(t, regressions, 1)

		expectedBugs := []types.RegressionBug{
			manualBug,
			{BugId: reportedIssueID, Type: types.AutoTriage},
			{BugId: bisectIssueID, Type: types.AutoBisect},
		}
		assert.ElementsMatch(t, expectedBugs, regressions[0].Bugs)
	})

	// Test case 7: Sorting order of bugs (manual, autotriage, autobisect, then by ID).
	t.Run("Bug sorting order", func(t *testing.T) {
		r := generateNewRegression(subName)
		r1 := generateNewRegression(subName)
		if r.Id > r1.Id {
			r.Id, r1.Id = r1.Id, r.Id
		}
		assert.True(t, r.Id < r1.Id)
		_, err := store.WriteRegression(ctx, r, nil)
		require.NoError(t, err)
		_, err = store.WriteRegression(ctx, r1, nil)
		require.NoError(t, err)

		// Initialize with a mixed order to ensure sorting works

		manualBug1 := types.RegressionBug{BugId: "100", Type: types.ManualTriage}
		err = store.SetBugID(ctx, []string{r.Id}, 100)
		require.NoError(t, err)

		manualBug2 := types.RegressionBug{BugId: "399", Type: types.ManualTriage}
		err = store.SetBugID(ctx, []string{r1.Id}, 399)
		require.NoError(t, err)

		autoTriageBug1 := types.RegressionBug{BugId: "250", Type: types.AutoTriage}
		autoTriageBug2 := types.RegressionBug{BugId: "200", Type: types.AutoTriage}
		autoBisectBug1 := types.RegressionBug{BugId: "301", Type: types.AutoBisect}
		autoBisectBug2 := types.RegressionBug{BugId: "99", Type: types.AutoBisect} // For tie-breaking

		// Auto-triage bug
		agID1 := uuid.NewString()
		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID1, []string{r.Id, r1.Id}, r.PrevCommitNumber, r.CommitNumber, autoTriageBug1.BugId)
		require.NoError(t, err)

		// Auto-triage bug
		agID4 := uuid.NewString()
		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end, reported_issue_id)
			VALUES ($1, $2, $3, $4, $5)`,
			agID4, []string{r1.Id}, r.PrevCommitNumber, r.CommitNumber, autoTriageBug2.BugId)
		require.NoError(t, err)

		// Auto-bisect bugs
		agID2 := uuid.NewString()
		agID3 := uuid.NewString() // For the second auto-bisect bug
		culpritID := uuid.NewString()
		groupIssueMap := fmt.Sprintf(`{"%s": "%s", "%s": "%s"}`, agID2, autoBisectBug1.BugId, agID3, autoBisectBug2.BugId)

		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end)
			VALUES ($1, $2, $3, $4)`,
			agID2, []string{r.Id, r1.Id}, r.PrevCommitNumber, r.CommitNumber)
		require.NoError(t, err)

		_, err = store.db.Exec(ctx, `
			INSERT INTO AnomalyGroups (id, anomaly_ids, common_rev_start, common_rev_end)
			VALUES ($1, $2, $3, $4)`,
			agID3, []string{r.Id}, r.PrevCommitNumber, r.CommitNumber)
		require.NoError(t, err)

		_, err = store.db.Exec(ctx, `
			INSERT INTO Culprits (id, host, project, ref, revision, anomaly_group_ids, group_issue_map, issue_ids)
			VALUES ($1, 'host', 'project', 'ref', 'rev', $2, $3, $4)`,
			culpritID, []string{agID2, agID3}, groupIssueMap, []string{autoBisectBug1.BugId, autoBisectBug2.BugId})
		require.NoError(t, err)

		regressionsFromDB, err := store.GetByIDs(ctx, []string{r.Id, r1.Id})
		require.NoError(t, err)
		require.Len(t, regressionsFromDB, 2)

		regressions, err := store.GetBugIdsForRegressions(ctx, regressionsFromDB)
		require.NoError(t, err)
		require.Len(t, regressions, len(regressionsFromDB))

		expectedBugs := []types.RegressionBug{
			manualBug1,
			autoTriageBug1,
			autoBisectBug2,
			autoBisectBug1,
		}
		expectedBugs1 := []types.RegressionBug{
			manualBug2,
			autoTriageBug2,
			autoTriageBug1,
			autoBisectBug1,
		}
		assert.Equal(t, regressions[0].Id, r.Id)
		assert.Equal(t, expectedBugs, regressions[0].Bugs)
		assert.Equal(t, expectedBugs1, regressions[1].Bugs)
		assert.True(t, regressions[0].AllBugsFetched)
		assert.True(t, regressions[1].AllBugsFetched)
	})
}

// TestGetIdsByManualTriageBugID tests the GetIdsByManualTriageBugID method.
func TestGetIdsByManualTriageBugID(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// 1. Setup: Insert some regressions and assign manual triage bug IDs.
	r1 := generateAndStoreNewRegression(ctx, t, store, subName)
	r2 := generateAndStoreNewRegression(ctx, t, store, subName)
	r3 := generateAndStoreNewRegression(ctx, t, store, subName)

	bugID1 := 10001
	bugID2 := 10002

	err := store.SetBugID(ctx, []string{r1.Id, r2.Id}, bugID1)
	require.NoError(t, err)

	err = store.SetBugID(ctx, []string{r3.Id}, bugID2)
	require.NoError(t, err)

	tests := []struct {
		name          string
		bugID         int
		expectedCount int
		expectedIDs   []string
	}{
		{
			name:          "find two regressions with bugID1",
			bugID:         bugID1,
			expectedCount: 2,
			expectedIDs:   []string{r1.Id, r2.Id},
		},
		{
			name:          "find one regression with bugID2",
			bugID:         bugID2,
			expectedCount: 1,
			expectedIDs:   []string{r3.Id},
		},
		{
			name:          "no regressions found for non-existent bug ID",
			bugID:         99999,
			expectedCount: 0,
			expectedIDs:   []string{},
		},
		{
			name:          "zero bug ID returns nothing",
			bugID:         0,
			expectedCount: 0,
			expectedIDs:   []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regIds, err := store.GetIdsByManualTriageBugID(ctx, tc.bugID)
			require.NoError(t, err)
			assert.Len(t, regIds, tc.expectedCount)

			actualIDs := []string{}
			for _, regId := range regIds {
				actualIDs = append(actualIDs, regId)
			}
			assert.ElementsMatch(t, tc.expectedIDs, actualIDs)
		})
	}
}

func TestAllowMultipleRegressionsPerAlertId(t *testing.T) {
	const (
		commitNumber = types.CommitNumber(12345)
		traceKey1    = ",test=trace1,"
		traceKey2    = ",test=trace2,"
	)
	alertIdStr := alerts.IDToString(alertId)
	clusterSummary1 := &clustering2.ClusterSummary{
		Centroid: []float32{1.0, 2.0, 3.0},
		StepFit: &stepfit.StepFit{
			TurningPoint: 1,
		},
	}
	clusterSummary2 := &clustering2.ClusterSummary{
		Centroid: []float32{4.0, 5.0, 6.0},
		StepFit: &stepfit.StepFit{
			TurningPoint: 1,
		},
	}
	frameResponse1 := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{Offset: 1}, {Offset: 2}, {Offset: 3},
			},
			TraceSet: types.TraceSet{traceKey1: {}},
		},
	}
	frameResponse2 := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{Offset: 1}, {Offset: 2}, {Offset: 3},
			},
			TraceSet: types.TraceSet{traceKey2: {}},
		},
	}

	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:  alertIdStr,
		DisplayName: "Test Alert Config",
		Algo:        types.StepFitGrouping,
	}, nil)

	ctx := context.Background()

	t.Run("AllowMultipleRegressionsPerAlertId is true", func(t *testing.T) {
		db := sqltest.NewSpannerDBForTests(t, "regstore_multi_true")
		instanceConfig := &config.InstanceConfig{
			AllowMultipleRegressionsPerAlertId: true,
		}
		store, err := New(db, alertsProvider, instanceConfig)
		require.NoError(t, err)

		// Set first regression.
		success, _, err := store.SetHigh(ctx, regression.AnomalyCommitRange{CommitNumber: commitNumber, PrevCommitNumber: commitNumber - 1, DisplayCommitNumber: commitNumber}, alertIdStr, frameResponse1, clusterSummary1)
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		assert.NoError(t, err)
		assert.True(t, success)

		// Set second regression for the same alert id but different trace.
		success, _, err = store.SetHigh(ctx, regression.AnomalyCommitRange{CommitNumber: commitNumber, PrevCommitNumber: commitNumber - 1, DisplayCommitNumber: commitNumber}, alertIdStr, frameResponse2, clusterSummary2)
		assert.NoError(t, err)
		assert.True(t, success)

		// Verify both regressions are stored.
		regressionsFromDb, err := store.RangeFiltered(ctx, commitNumber, commitNumber, []string{traceKey1, traceKey2})
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		assert.NoError(t, err)
		assert.Len(t, regressionsFromDb, 2)

		// Check that we have one for each trace.
		var foundTrace1, foundTrace2 bool
		for _, reg := range regressionsFromDb {
			if _, ok := reg.Frame.DataFrame.TraceSet[traceKey1]; ok {
				foundTrace1 = true
			}
			if _, ok := reg.Frame.DataFrame.TraceSet[traceKey2]; ok {
				foundTrace2 = true
			}
		}
		assert.True(t, foundTrace1, "Did not find regression for trace1")
		assert.True(t, foundTrace2, "Did not find regression for trace2")
	})

	t.Run("AllowMultipleRegressionsPerAlertId is false", func(t *testing.T) {
		db := sqltest.NewSpannerDBForTests(t, "regstore_multi_false")
		instanceConfig := &config.InstanceConfig{
			AllowMultipleRegressionsPerAlertId: false,
		}
		store, err := New(db, alertsProvider, instanceConfig)
		require.NoError(t, err)

		// Set first regression.
		success, _, err := store.SetHigh(ctx, regression.AnomalyCommitRange{CommitNumber: commitNumber, PrevCommitNumber: commitNumber - 1, DisplayCommitNumber: commitNumber}, alertIdStr, frameResponse1, clusterSummary1)
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		assert.NoError(t, err)
		assert.True(t, success)

		// Set second regression for the same alert id should fail to add a new one.
		success, _, err = store.SetHigh(ctx, regression.AnomalyCommitRange{CommitNumber: commitNumber, PrevCommitNumber: commitNumber - 1, DisplayCommitNumber: commitNumber}, alertIdStr, frameResponse2, clusterSummary2)
		assert.NoError(t, err)
		assert.False(t, success, "A new regression should not have been created.")

		// Verify only one regression is stored.
		regressionsFromDb, err := store.RangeFiltered(ctx, commitNumber, commitNumber, []string{traceKey1, traceKey2})
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		assert.NoError(t, err)
		assert.Len(t, regressionsFromDb, 1)

		_, ok := regressionsFromDb[0].Frame.DataFrame.TraceSet[traceKey1]
		assert.True(t, ok)
		assert.Equal(t, clusterSummary1, regressionsFromDb[0].High)
	})
}

// TestUpdateBasedOnAlertAlgo_WithSubscriptionName verifies that when an alert has an associated
// subscription name, any new regressions created for that alert will also have the same
// subscription name.
func TestUpdateBasedOnAlertAlgo_WithSubscriptionName(t *testing.T) {
	const subName = "test-subscription"
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:       fmt.Sprintf("%d", alertId),
		DisplayName:      "Test Alert Config",
		Algo:             types.KMeansGrouping,
		SubscriptionName: subName,
	}, nil)

	store := setupStore(t, alertsProvider)
	ctx := context.Background()

	// Add an item to the database.
	r := generateNewRegression(subName)

	alertIdStr := alerts.IDToString(r.AlertId)
	clusterSummary := &clustering2.ClusterSummary{
		Centroid: []float32{1.0, 2.0, 3.0},
		StepFit: &stepfit.StepFit{
			TurningPoint: 1,
		},
	}
	frameResponse := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{Offset: 1}, {Offset: 2}, {Offset: 3},
			},
			TraceSet: types.TraceSet{"a": {}},
		},
	}

	// Set a high regression.
	success, _, err := store.SetHigh(ctx, regression.AnomalyCommitRange{CommitNumber: r.CommitNumber, PrevCommitNumber: r.PrevCommitNumber, DisplayCommitNumber: r.CommitNumber}, alertIdStr, frameResponse, clusterSummary)
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	assert.True(t, success)

	// Read the regression and verify that SubscriptionName was set correctly.
	reg := readSpecificRegressionFromDb(ctx, t, store, r.CommitNumber, alertIdStr)
	assert.NotNil(t, reg)
	assert.Equal(t, subName, reg.SubscriptionName)
}

func TestPopulateRegression2Fields_RegressionsTraceIdField(t *testing.T) {
	// Equal to frame->'dataframe'->traceset.key for this test.
	const testTraceID = "test_trace_id"
	testTraceIDMd5 := string(types.TraceIDForSQLFromTraceName(testTraceID))

	alertsProvider := alerts_mock.NewConfigProvider(t)

	tests := []struct {
		name                 string
		regressionsTraceId   bool
		initialRegression    *regression.Regression
		expectedTraceID      string
		expectedTraceIDError string
	}{
		{
			name:               "RegressionsTraceIdField true, initial TraceID empty",
			regressionsTraceId: true,
			initialRegression: func() *regression.Regression {
				r := generateNewRegression(subName)
				r.TraceID = "" // Ensure it's empty
				return r
			}(),
			expectedTraceID: testTraceIDMd5,
		},
		{
			name:               "RegressionsTraceIdField true, initial TraceID matches",
			regressionsTraceId: true,
			initialRegression: func() *regression.Regression {
				r := generateNewRegression(subName)
				r.TraceID = testTraceIDMd5 // Already set and matches
				return r
			}(),
			expectedTraceID: testTraceIDMd5,
		},
		{
			name:               "RegressionsTraceIdField true, initial TraceID mismatch",
			regressionsTraceId: true,
			initialRegression: func() *regression.Regression {
				r := generateNewRegression(subName)
				r.TraceID = "mismatched_trace_id" // Already set and does not match
				return r
			}(),
			expectedTraceID: "mismatched_trace_id", // Should not be overwritten
		},
		{
			name:               "RegressionsTraceIdField false, initial TraceID empty",
			regressionsTraceId: false,
			initialRegression: func() *regression.Regression {
				r := generateNewRegression(subName)
				r.TraceID = ""
				return r
			}(),
			expectedTraceID: testTraceIDMd5, // Populate it anyway.
		},
		{
			name:               "RegressionsTraceIdField false, initial TraceID set",
			regressionsTraceId: false,
			initialRegression: func() *regression.Regression {
				r := generateNewRegression(subName)
				r.TraceID = testTraceID
				return r
			}(),
			expectedTraceID: testTraceID,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := setupStore(t, alertsProvider)
			store.instanceConfig.Experiments.RegressionsTraceIdField = tc.regressionsTraceId

			// The generateNewRegression function already sets a traceset
			// which will result in 'test_trace_id' if RegressionsTraceIdField is true.
			// We'll directly modify the traceset for cases where we want a different generated ID.
			if tc.initialRegression.Frame != nil && tc.initialRegression.Frame.DataFrame != nil {
				tc.initialRegression.Frame.DataFrame.TraceSet = types.TraceSet{testTraceID: {}}
			}

			err := store.populateRegression2Fields(tc.initialRegression)
			require.NoError(t, err)

			assert.Equal(t, tc.expectedTraceID, tc.initialRegression.TraceID)
		})
	}
}

func TestPopulateRegression2Fields_RegressionsTraceIdField_MultipleTracesSelectsOneTrace(t *testing.T) {
	alertsProvider := alerts_mock.NewConfigProvider(t)
	store := setupStore(t, alertsProvider)
	store.instanceConfig.Experiments.RegressionsTraceIdField = true
	r := generateNewRegression(subName)
	r.Frame.DataFrame.TraceSet = types.TraceSet{"a": {}, "b": {}}
	hashA := string(types.TraceIDForSQLFromTraceName("a"))
	hashB := string(types.TraceIDForSQLFromTraceName("b"))

	err := store.populateRegression2Fields(r)
	require.NoError(t, err)
	assert.True(t, r.TraceID == hashA || r.TraceID == hashB)
}

func TestRangeFilteredByTraceId(t *testing.T) {
	const (
		traceKey1           = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test1,"
		traceKey2           = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test2,"
		nonExistentTraceKey = "non-existent-trace"
	)
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	store.instanceConfig.Experiments.RegressionsTraceIdField = true

	ctx := context.Background()

	// Add a regression with trace key 1.
	r1 := generateNewRegression(subName)
	r1.CommitNumber = 12345
	r1.Frame.DataFrame.TraceSet = types.TraceSet{traceKey1: {}}
	_, err := store.WriteRegression(ctx, r1, nil)
	assert.Nil(t, err)

	// Add a regression with trace key 2.
	r2 := generateNewRegression(subName)
	r2.CommitNumber = 12346
	r2.Frame.DataFrame.TraceSet = types.TraceSet{traceKey2: {}}
	_, err = store.WriteRegression(ctx, r2, nil)
	assert.Nil(t, err)

	// Filter by trace key 1.
	regressionsFromDb, err := store.RangeFiltered(ctx, r1.CommitNumber, r1.CommitNumber, []string{traceKey1})
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 1)
	assertRegression(t, r1, regressionsFromDb[0])

	// Filter by trace key 2.
	regressionsFromDb, err = store.RangeFiltered(ctx, r2.CommitNumber, r2.CommitNumber, []string{traceKey2})
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 1)
	assertRegression(t, r2, regressionsFromDb[0])

	// Filter by both trace keys.
	regressionsFromDb, err = store.RangeFiltered(ctx, r1.CommitNumber, r2.CommitNumber, []string{traceKey1, traceKey2})
	assert.Nil(t, err)
	assert.NotNil(t, regressionsFromDb)
	assert.Len(t, regressionsFromDb, 2)

	// Filter by a non-existent trace key.
	regressionsFromDb, err = store.RangeFiltered(ctx, r1.CommitNumber, r2.CommitNumber, []string{nonExistentTraceKey})
	assert.Nil(t, err)
	assert.Empty(t, regressionsFromDb)
}

func TestGetBatchRegressionsBefore(t *testing.T) {
	const (
		traceKey1 = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test1,"
		traceKey2 = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test2,"
	)
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	store.instanceConfig.Experiments.RegressionsTraceIdField = true

	ctx := context.Background()

	// Add a regression with trace key 1 at commit 12345.
	r1 := generateNewRegression(subName)
	r1.CommitNumber = 12345
	r1.PrevCommitNumber = 12340
	r1.Frame.DataFrame.TraceSet = types.TraceSet{traceKey1: {}}
	_, err := store.WriteRegression(ctx, r1, nil)
	assert.Nil(t, err)

	// Add a regression with trace key 2 at commit 12346.
	r2 := generateNewRegression(subName)
	r2.CommitNumber = 12346
	r2.PrevCommitNumber = 12341
	r2.Frame.DataFrame.TraceSet = types.TraceSet{traceKey2: {}}
	_, err = store.WriteRegression(ctx, r2, nil)
	assert.Nil(t, err)

	// Test batch query for commit > 12345 and > 12346.
	batch, err := store.GetBatchRegressionsBefore(ctx, []string{traceKey1, traceKey2}, []types.CommitNumber{12350, 12350}, subName)
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	assert.NotNil(t, batch)
	assert.Len(t, batch, 2)

	assert.NotNil(t, batch[traceKey1][12350])
	assert.Equal(t, r1.Id, batch[traceKey1][12350].Id)
	assert.Equal(t, r1.CommitNumber, batch[traceKey1][12350].CommitNumber)

	assert.NotNil(t, batch[traceKey2][12350])
	assert.Equal(t, r2.Id, batch[traceKey2][12350].Id)
	assert.Equal(t, r2.CommitNumber, batch[traceKey2][12350].CommitNumber)

	// Test batch query when no regressions exist.
	emptyBatch, err := store.GetBatchRegressionsBefore(ctx, []string{"non-existent"}, []types.CommitNumber{100}, subName)
	assert.Nil(t, err)
	assert.Empty(t, emptyBatch)
}

func TestGetBatchRegressionsBefore_MultipleCommits(t *testing.T) {
	const traceKey = ",benchmark=Blazor,bot=MacM1,master=ChromiumPerf,test=test1,"
	alertsProvider := alerts_mock.NewConfigProvider(t)

	store := setupStore(t, alertsProvider)
	store.instanceConfig.Experiments.RegressionsTraceIdField = true

	ctx := context.Background()

	// Write regressions at commit 1, 51, and 101.
	for _, c := range []types.CommitNumber{1, 51, 101} {
		r := generateNewRegression(subName)
		r.CommitNumber = c
		r.PrevCommitNumber = c - 1
		r.Frame.DataFrame.TraceSet = types.TraceSet{traceKey: {}}
		_, err := store.WriteRegression(ctx, r, nil)
		require.Nil(t, err)
	}

	// Query batch for candidate commits: 31, 41, 61.
	batch, err := store.GetBatchRegressionsBefore(ctx, []string{traceKey, traceKey, traceKey}, []types.CommitNumber{31, 41, 61}, subName)
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	assert.Nil(t, err)
	require.NotNil(t, batch[traceKey])

	// 31 -> 1
	assert.NotNil(t, batch[traceKey][31])
	assert.Equal(t, types.CommitNumber(1), batch[traceKey][31].CommitNumber)

	// 41 -> 1
	assert.NotNil(t, batch[traceKey][41])
	assert.Equal(t, types.CommitNumber(1), batch[traceKey][41].CommitNumber)

	// 61 -> 51
	assert.NotNil(t, batch[traceKey][61])
	assert.Equal(t, types.CommitNumber(51), batch[traceKey][61].CommitNumber)
}

func TestSetHighAndSetLow_InitialStatusBasedOnAnomalyGrouping(t *testing.T) {
	ctx := context.Background()
	alertIdStr := fmt.Sprintf("%d", alertId)

	clusterSummary := &clustering2.ClusterSummary{
		StepFit: &stepfit.StepFit{
			Status: stepfit.HIGH,
		},
		Centroid: []float32{1.0, 2.0},
	}
	frameResponse := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header: []*dataframe.ColumnHeader{
				{Offset: 1},
				{Offset: 2},
				{Offset: 3},
			},
			TraceSet: types.TraceSet{"test_trace_id": {}},
		},
	}

	t.Run("Anomaly grouping enabled sets initial state to Pending", func(t *testing.T) {
		alertsProvider := alerts_mock.NewConfigProvider(t)
		alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
			IDAsString:  alertIdStr,
			DisplayName: "Test Alert Config",
			Algo:        types.StepFitGrouping,
		}, nil).Maybe()
		store := setupStore(t, alertsProvider)
		store.instanceConfig.NotifyConfig.Notifications = notifytypes.AnomalyGrouper

		commitRangeHigh := regression.AnomalyCommitRange{
			CommitNumber:        types.CommitNumber(100),
			PrevCommitNumber:    types.CommitNumber(99),
			DisplayCommitNumber: types.CommitNumber(100),
		}
		success, _, err := store.SetHigh(ctx, commitRangeHigh, alertIdStr, frameResponse, clusterSummary)
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		require.NoError(t, err)
		assert.True(t, success)

		regHigh := readSpecificRegressionFromDb(ctx, t, store, types.CommitNumber(100), alertIdStr)
		require.NotNil(t, regHigh)
		assert.Equal(t, regression.Pending, regHigh.HighStatus.Status)

		commitRangeLow := regression.AnomalyCommitRange{
			CommitNumber:        types.CommitNumber(200),
			PrevCommitNumber:    types.CommitNumber(199),
			DisplayCommitNumber: types.CommitNumber(200),
		}
		success, _, err = store.SetLow(ctx, commitRangeLow, alertIdStr, frameResponse, clusterSummary)
		require.NoError(t, err)
		assert.True(t, success)

		regLow := readSpecificRegressionFromDb(ctx, t, store, types.CommitNumber(200), alertIdStr)
		require.NotNil(t, regLow)
		assert.Equal(t, regression.Pending, regLow.LowStatus.Status)
	})

	t.Run("Anomaly grouping disabled sets initial state to Untriaged", func(t *testing.T) {
		alertsProvider := alerts_mock.NewConfigProvider(t)
		alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
			IDAsString:  alertIdStr,
			DisplayName: "Test Alert Config",
			Algo:        types.StepFitGrouping,
		}, nil).Maybe()
		store := setupStore(t, alertsProvider)
		store.instanceConfig.NotifyConfig.Notifications = notifytypes.None

		commitRangeHigh := regression.AnomalyCommitRange{
			CommitNumber:        types.CommitNumber(300),
			PrevCommitNumber:    types.CommitNumber(299),
			DisplayCommitNumber: types.CommitNumber(300),
		}
		success, _, err := store.SetHigh(ctx, commitRangeHigh, alertIdStr, frameResponse, clusterSummary)
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		require.NoError(t, err)
		assert.True(t, success)

		regHigh := readSpecificRegressionFromDb(ctx, t, store, types.CommitNumber(300), alertIdStr)
		require.NotNil(t, regHigh)
		assert.Equal(t, regression.Untriaged, regHigh.HighStatus.Status)
	})

	t.Run("Existing regression state is not overwritten", func(t *testing.T) {
		alertsProvider := alerts_mock.NewConfigProvider(t)
		alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
			IDAsString:  alertIdStr,
			DisplayName: "Test Alert Config",
			Algo:        types.StepFitGrouping,
		}, nil).Maybe()
		store := setupStore(t, alertsProvider)
		store.instanceConfig.NotifyConfig.Notifications = notifytypes.AnomalyGrouper

		commitRange := regression.AnomalyCommitRange{
			CommitNumber:        types.CommitNumber(400),
			PrevCommitNumber:    types.CommitNumber(399),
			DisplayCommitNumber: types.CommitNumber(400),
		}
		success, _, err := store.SetHigh(ctx, commitRange, alertIdStr, frameResponse, clusterSummary)
		if skipTestIfSpannerEmulatorNotSupported(t, err) {
			return
		}
		require.NoError(t, err)
		assert.True(t, success)

		// Triage to Negative
		err = store.TriageHigh(ctx, types.CommitNumber(400), alertIdStr, regression.TriageStatus{Status: regression.Negative})
		require.NoError(t, err)

		// Call SetHigh again (e.g. updating notification ID or cluster)
		_, _, err = store.SetHigh(ctx, commitRange, alertIdStr, frameResponse, clusterSummary)
		require.NoError(t, err)

		reg := readSpecificRegressionFromDb(ctx, t, store, types.CommitNumber(400), alertIdStr)
		require.NotNil(t, reg)
		assert.Equal(t, regression.Negative, reg.HighStatus.Status)
	})
}

func TestSetHighSetLow_RegressionFoundCounter_CountsOnlySuccessfulWrites(t *testing.T) {
	ctx := context.Background()
	const metricsSubName = "store-found-metric-sub"
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", alertId).Return(&alerts.Alert{
		IDAsString:       "1111",
		DisplayName:      "Test Alert Config",
		Algo:             types.StepFitGrouping,
		SubscriptionName: metricsSubName,
	}, nil)
	const missingAlertId int64 = 2222
	// Maybe(): if the test is skipped on an older emulator before reaching the
	// failing write, the unmet expectation must not fail the skipped test.
	alertsProvider.On("GetAlertConfig", missingAlertId).Return(nil, errors.New("no such alert")).Maybe()
	store := setupStore(t, alertsProvider)

	frameResponse := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header:   []*dataframe.ColumnHeader{{Offset: 1}, {Offset: 2}, {Offset: 3}},
			TraceSet: types.TraceSet{",arch=x86,config=8888,": {}},
		},
	}
	clusterSummary := &clustering2.ClusterSummary{
		Centroid: []float32{1.0, 2.0, 3.0},
		StepFit:  &stepfit.StepFit{TurningPoint: 1},
	}
	commitRange := regression.AnomalyCommitRange{CommitNumber: 500, PrevCommitNumber: 495, DisplayCommitNumber: 500}
	high := regressionFoundCounter("high", metricsSubName)
	low := regressionFoundCounter("low", metricsSubName)
	lowNoSub := regressionFoundCounter("low", "")
	highBefore, lowBefore, lowNoSubBefore := high.Get(), low.Get(), lowNoSub.Get()

	// A new stepfit regression is written and counted once.
	isNew, _, err := store.SetHigh(ctx, commitRange, "1111", frameResponse, clusterSummary)
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	require.NoError(t, err)
	require.True(t, isNew)
	assert.Equal(t, int64(1), high.Get()-highBefore)

	// Stepfit regressions that already exist aren't rewritten, so they aren't
	// counted again.
	_, _, err = store.SetHigh(ctx, commitRange, "1111", frameResponse, clusterSummary)
	require.NoError(t, err)
	assert.Equal(t, int64(1), high.Get()-highBefore)

	// A failed write isn't counted.
	_, _, err = store.SetLow(ctx, commitRange, "2222", frameResponse, clusterSummary)
	require.Error(t, err)
	assert.Equal(t, int64(0), low.Get()-lowBefore)
	assert.Equal(t, int64(0), lowNoSub.Get()-lowNoSubBefore)

	// A new low regression on another commit is counted under direction=low.
	otherRange := regression.AnomalyCommitRange{CommitNumber: 600, PrevCommitNumber: 595, DisplayCommitNumber: 600}
	_, _, err = store.SetLow(ctx, otherRange, "1111", frameResponse, clusterSummary)
	require.NoError(t, err)
	assert.Equal(t, int64(1), low.Get()-lowBefore)
}

func TestSetHigh_RegressionFoundCounter_KMeansCountsEveryUpdateButNotFailedWrites(t *testing.T) {
	ctx := context.Background()
	const kmeansSubName = "store-found-kmeans-sub"
	const kmeansAlertId int64 = 3333
	alertsProvider := alerts_mock.NewConfigProvider(t)
	alertsProvider.On("GetAlertConfig", kmeansAlertId).Return(&alerts.Alert{
		IDAsString:       "3333",
		DisplayName:      "KMeans Alert Config",
		Algo:             types.KMeansGrouping,
		SubscriptionName: kmeansSubName,
	}, nil)
	store := setupStore(t, alertsProvider)

	clusterSummary := &clustering2.ClusterSummary{
		Centroid: []float32{1.0, 2.0, 3.0},
		StepFit:  &stepfit.StepFit{TurningPoint: 1},
	}
	frameWithTrace := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header:   []*dataframe.ColumnHeader{{Offset: 1}, {Offset: 2}, {Offset: 3}},
			TraceSet: types.TraceSet{",arch=x86,config=8888,": {}},
		},
	}
	high := regressionFoundCounter("high", kmeansSubName)
	before := high.Get()

	// KMeans regressions are updated in place as more data arrives; every
	// successful write is counted.
	commitRange := regression.AnomalyCommitRange{CommitNumber: 700, PrevCommitNumber: 695, DisplayCommitNumber: 700}
	_, _, err := store.SetHigh(ctx, commitRange, "3333", frameWithTrace, clusterSummary)
	if skipTestIfSpannerEmulatorNotSupported(t, err) {
		return
	}
	require.NoError(t, err)
	_, _, err = store.SetHigh(ctx, commitRange, "3333", frameWithTrace, clusterSummary)
	require.NoError(t, err)
	assert.Equal(t, int64(2), high.Get()-before)

	// A write that fails after the update callback ran (an empty traceset makes
	// populateRegression2Fields fail) isn't counted.
	emptyFrame := &frame.FrameResponse{
		DataFrame: &dataframe.DataFrame{
			Header:   []*dataframe.ColumnHeader{{Offset: 1}, {Offset: 2}, {Offset: 3}},
			TraceSet: types.TraceSet{},
		},
	}
	otherRange := regression.AnomalyCommitRange{CommitNumber: 800, PrevCommitNumber: 795, DisplayCommitNumber: 800}
	_, _, err = store.SetHigh(ctx, otherRange, "3333", emptyFrame, clusterSummary)
	require.Error(t, err)
	assert.Equal(t, int64(2), high.Get()-before)
}
