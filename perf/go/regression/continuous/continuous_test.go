// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package continuous

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/paramtools"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/perf/go/alerts"
	alertconfigmocks "go.skia.org/infra/perf/go/alerts/mock"
	"go.skia.org/infra/perf/go/clustering2"
	"go.skia.org/infra/perf/go/config"
	"go.skia.org/infra/perf/go/dataframe"
	"go.skia.org/infra/perf/go/dataframe/mocks"
	gitmocks "go.skia.org/infra/perf/go/git/mocks"
	"go.skia.org/infra/perf/go/git/provider"
	"go.skia.org/infra/perf/go/ingestevents"
	notifymocks "go.skia.org/infra/perf/go/notify/mocks"
	"go.skia.org/infra/perf/go/regression"
	regressionmocks "go.skia.org/infra/perf/go/regression/mocks"
	shortcutmocks "go.skia.org/infra/perf/go/shortcut/mocks"
	"go.skia.org/infra/perf/go/stepfit"
	"go.skia.org/infra/perf/go/types"
	"go.skia.org/infra/perf/go/ui/frame"
	"go.skia.org/infra/perf/go/urlprovider"
	"golang.org/x/exp/slices"
)

func TestBuildConfigsAndParamSet(t *testing.T) {
	mockConfigProvider := alertconfigmocks.NewConfigProvider(t)
	mockConfigProvider.On("GetAllAlertConfigs", testutils.AnyContext, false).Return(
		[]*alerts.Alert{
			{
				IDAsString: "1",
			},
			{
				IDAsString: "3",
			},
		}, nil)
	c := Continuous{
		provider: mockConfigProvider,
		paramsProvider: func() paramtools.ReadOnlyParamSet {
			return paramtools.ReadOnlyParamSet{
				"config": []string{"8888", "565"},
			}
		},
		pollingDelay: time.Nanosecond,
		instanceConfig: &config.InstanceConfig{
			DataStoreConfig: config.DataStoreConfig{},
			GitRepoConfig:   config.GitRepoConfig{},
			IngestionConfig: config.IngestionConfig{},
		},
		flags: &config.FrontendFlags{},
	}

	// Build channel.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := c.buildConfigAndParamsetChannel(ctx)

	// Read value.
	cnp := <-ch

	// Confirm it conforms to expectations.
	assert.Equal(t, c.paramsProvider(), cnp.paramset)
	assert.Len(t, cnp.configs, 2)
	ids := []string{}
	for _, cfg := range cnp.configs {
		ids = append(ids, cfg.IDAsString)
	}
	assert.Subset(t, []string{"1", "3"}, ids)

	// Confirm we continue to get items from the channel.
	cnp = <-ch
	assert.Equal(t, c.paramsProvider(), cnp.paramset)
}

func TestMatchingConfigsFromTraceIDs_TraceIDSliceIsEmpty_ReturnsEmptySlice(t *testing.T) {
	config := alerts.NewConfig()
	config.Query = "foo=bar"
	traceIDs := []string{}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config})
	require.Empty(t, matchingConfigs)
}

func TestMatchingConfigsFromTraceIDs_OneConfigThatMatchesZeroTraces_ReturnsEmptySlice(t *testing.T) {
	config := alerts.NewConfig()
	config.Query = "arch=some-unknown-arch"
	traceIDs := []string{
		",arch=x86,config=8888,",
		",arch=arm,config=8888,",
	}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config})
	require.Empty(t, matchingConfigs)
}

func TestMatchingConfigsFromTraceIDs_OneConfigThatMatchesOneTrace_ReturnsTheOneConfig(t *testing.T) {
	config := alerts.NewConfig()
	config.Query = "arch=x86"
	traceIDs := []string{
		",arch=x86,config=8888,",
		",arch=arm,config=8888,",
	}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config})
	require.Len(t, matchingConfigs, 1)
}

func TestMatchingConfigsFromTraceIDs_TwoConfigsThatMatchesOneTrace_ReturnsBothConfigs(t *testing.T) {
	config1 := alerts.NewConfig()
	config1.Query = "arch=x86"
	config2 := alerts.NewConfig()
	config2.Query = "arch=arm"
	traceIDs := []string{
		",arch=x86,config=8888,",
		",arch=arm,config=8888,",
	}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config1, config2})
	require.Len(t, matchingConfigs, 2)
}

func TestMatchingConfigsFromTraceIDs_GroupByMatchesTrace_ReturnsConfigWithRestrictedQuery(t *testing.T) {
	config1 := alerts.NewConfig()
	config1.Query = "arch=x86"
	config1.SetIDFromInt64(123)
	config1.GroupBy = "config"
	traceIDs := []string{
		",arch=x86,config=8888,",
		",arch=arm,config=8888,",
	}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config1})
	require.Len(t, matchingConfigs, 1)

	for config, traces := range matchingConfigs {
		assert.Equal(t, config1.IDAsString, config.IDAsString)
		assert.Equal(t, config1.GroupBy, config.GroupBy)

		// Ensure that the query is updated inside the alert config
		assert.NotEqual(t, config1.Query, config.Query)
		assert.Equal(t, "arch=x86&config=8888", config.Query)

		assert.Equal(t, traceIDs[0], traces[0])
	}
}

func TestMatchingConfigsFromTraceIDs_MultipleGroupByPartsMatchTrace_ReturnsConfigWithRestrictedQueryUsingAllMatchingGroupByKeys(t *testing.T) {
	config := alerts.NewConfig()
	config.Query = "arch=x86"
	config.GroupBy = "config,device"
	traceIDs := []string{
		",arch=x86,config=8888,device=Pixel4,",
		",arch=arm,config=8888,device=Pixel4,",
	}
	matchingConfigs := matchingConfigsFromTraceIDs(traceIDs, []*alerts.Alert{config})
	require.Len(t, matchingConfigs, 1)
	for config := range matchingConfigs {
		assert.Equal(t, "arch=x86&config=8888&device=Pixel4", config.Query)
		_, err := url.ParseQuery(config.Query)
		require.NoError(t, err)
	}
}

func TestMatchingConfigsFromTraceIDs_MixedPositiveAndNegativeRegex(t *testing.T) {
	// Setup a config that mimics the bug report:
	// 1. benchmark: Matches regex ~v8\.browsing_.*
	// 2. master: Exact match ChromiumPerf
	// 3. test: Negative Regex (Must NOT end in _avg, _min, etc)
	// 4. test: Positive Regex (Must contain 'v8')
	config := alerts.NewConfig()
	config.Query = "benchmark=~v8\\.browsing_.*&master=ChromiumPerf&test=!~.*(_avg|_min|_max|_sum|_count|_std)$&test=~.*v8.*"

	t.Run("Matches_WhenTraceSatisfiesBothRegexes", func(t *testing.T) {
		// Trace contains 'v8' (satisfies positive) and does NOT end in _avg (satisfies negative)
		trace := ",benchmark=v8.browsing_mobile,master=ChromiumPerf,test=memory:unknown_browser:renderer_processes:reported_by_chrome:v8:shared:allocated_objects_size,"

		matchingConfigs := matchingConfigsFromTraceIDs([]string{trace}, []*alerts.Alert{config})

		require.Len(t, matchingConfigs, 1)
		for _, traces := range matchingConfigs {
			require.Equal(t, trace, traces[0])
		}
	})

	t.Run("Fails_WhenPositiveRegexIsMissing", func(t *testing.T) {
		// Trace is missing 'v8' (fails positive match), even though it satisfies the negative match (no _avg)
		// We replaced 'v8' with 'native'
		trace := ",benchmark=v8.browsing_mobile,master=ChromiumPerf,test=memory:unknown_browser:renderer_processes:reported_by_chrome:native:shared:allocated_objects_size,"

		matchingConfigs := matchingConfigsFromTraceIDs([]string{trace}, []*alerts.Alert{config})

		require.Empty(t, matchingConfigs, "Should fail because the 'test' key does not contain 'v8'")
	})

	t.Run("Fails_WhenNegativeRegexIsPresent", func(t *testing.T) {
		// Trace ends in '_avg' (fails negative match), even though it satisfies the positive match (has 'v8')
		trace := ",benchmark=v8.browsing_mobile,master=ChromiumPerf,test=memory:unknown_browser:renderer_processes:reported_by_chrome:v8:shared:allocated_objects_size_avg,"

		matchingConfigs := matchingConfigsFromTraceIDs([]string{trace}, []*alerts.Alert{config})

		require.Empty(t, matchingConfigs, "Should fail because the 'test' key ends in '_avg'")
	})
}

type allMocks struct {
	perfGit          *gitmocks.Git
	shortcutStore    *shortcutmocks.Store
	regressionStore  *regressionmocks.Store
	notifier         *notifymocks.Notifier
	dataFrameBuilder *mocks.DataFrameBuilder
	configProvider   *alertconfigmocks.ConfigProvider
}

func createArgsForReportRegressions(t *testing.T) (*Continuous, *regression.RegressionDetectionRequest, []*regression.ConfirmedRegression, *alerts.Alert, allMocks) {
	pg := gitmocks.NewGit(t)
	ss := shortcutmocks.NewStore(t)
	rs := regressionmocks.NewStore(t)
	cp := alertconfigmocks.NewConfigProvider(t)
	n := notifymocks.NewNotifier(t)
	pp := func() paramtools.ReadOnlyParamSet {
		return nil
	}
	dfb := mocks.NewDataFrameBuilder(t)
	i := &config.InstanceConfig{}
	f := &config.FrontendFlags{}

	req := &regression.RegressionDetectionRequest{}
	resp := []*regression.ConfirmedRegression{}
	cfg := &alerts.Alert{}

	c := &Continuous{
		perfGit:           pg,
		shortcutStore:     ss,
		store:             rs,
		provider:          cp,
		notifier:          n,
		paramsProvider:    pp,
		dfBuilder:         dfb,
		pollingDelay:      time.Microsecond,
		instanceConfig:    i,
		flags:             f,
		current:           &alerts.Alert{},
		regressionCounter: metrics2.GetCounter("continuous_regression_found_total"),
		urlProvider:       *urlprovider.New(pg),
	}

	allMocks := allMocks{
		perfGit:          pg,
		shortcutStore:    ss,
		regressionStore:  rs,
		notifier:         n,
		dataFrameBuilder: dfb,
		configProvider:   cp,
	}

	return c, req, resp, cfg, allMocks

}

func TestReportRegressions_EmptyRegressionDetectionResponse_NoRegressionsReported(t *testing.T) {
	c, req, resp, cfg, _ := createArgsForReportRegressions(t)
	// We know this works since we didn't need to supply any implementations for any of the mocks.
	err := c.reportRegressions(context.Background(), req, resp, cfg, false)
	require.NoError(t, err)
}

func TestReportRegressions_OneNewStepDownRegressionFound_OneRegressionStoredAndNotified(t *testing.T) {
	ctx := context.Background()
	c, req, resp, cfg, allMocks := createArgsForReportRegressions(t)

	const regressionCommitNumber = types.CommitNumber(2)
	resp = append(resp, &regression.ConfirmedRegression{
		Frame: &frame.FrameResponse{
			DataFrame: &dataframe.DataFrame{
				Header: []*dataframe.ColumnHeader{
					{Offset: 1},
					{Offset: regressionCommitNumber},
				},
				ParamSet: paramtools.ReadOnlyParamSet{
					"device_name": []string{"sailfish", "sargo", "wembley"},
				},
			},
		},
		Summary: &clustering2.ClusterSummaries{
			Clusters: []*clustering2.ClusterSummary{
				{
					Keys: []string{
						",device_name=sailfish",
						",device_name=sargo",
						",device_name=wembley",
					},
					Shortcut: "some-shortcut-id",
					StepFit: &stepfit.StepFit{
						Status: stepfit.LOW,
					},
					StepPoint: &dataframe.ColumnHeader{
						Offset: regressionCommitNumber,
					},
				},
			},
		},
		CommitNumber:        regressionCommitNumber,
		PrevCommitNumber:    types.CommitNumber(1),
		DisplayCommitNumber: regressionCommitNumber,
	})

	commitAtStep := provider.Commit{
		Subject:      "The subject of the commit where a regression occurred.",
		CommitNumber: regressionCommitNumber,
	}
	previousCommit := provider.Commit{
		Subject:      "The subject of the commit right before where a regression occurred.",
		CommitNumber: types.CommitNumber(1),
	}

	const notificationID = "some-notification-id"

	// First call to CommitFromCommitNumber.
	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(2)).Return(commitAtStep, nil)

	// First call to CommitFromCommitNumber is for the previous commit.
	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(1)).Return(previousCommit, nil)
	cfg.DirectionAsString = alerts.DOWN

	// Returns true to indicate that this is a newly found regression. Note that
	// this is called twice, first to store the regression since it's new, then
	// called again to store the notification ID.
	allMocks.regressionStore.On("GetRegression", testutils.AnyContext, regressionCommitNumber, cfg.IDAsString).Return(nil, nil)
	allMocks.regressionStore.On("SetLow", testutils.AnyContext, regression.AnomalyCommitRange{CommitNumber: regressionCommitNumber, PrevCommitNumber: types.CommitNumber(1), DisplayCommitNumber: regressionCommitNumber}, cfg.IDAsString, resp[0].Frame, resp[0].Summary.Clusters[0]).Return(true, "", nil).Twice()
	allMocks.notifier.On("RegressionFound", testutils.AnyContext, commitAtStep, previousCommit, cfg, resp[0].Summary.Clusters[0], resp[0].Frame, mock.Anything).Return(notificationID, nil)

	err := c.reportRegressions(ctx, req, resp, cfg, false)
	require.NoError(t, err)

	require.Equal(t, notificationID, resp[0].Summary.Clusters[0].NotificationID)
}

func TestReportRegressions_SkipNotifications_NoNotification(t *testing.T) {
	ctx := context.Background()
	c, req, resp, cfg, allMocks := createArgsForReportRegressions(t)

	const regressionCommitNumber = types.CommitNumber(2)
	resp = append(resp, &regression.ConfirmedRegression{
		Frame: &frame.FrameResponse{
			DataFrame: &dataframe.DataFrame{
				Header: []*dataframe.ColumnHeader{
					{Offset: 1},
					{Offset: regressionCommitNumber},
				},
				ParamSet: paramtools.ReadOnlyParamSet{
					"device_name": []string{"sailfish", "sargo", "wembley"},
				},
			},
		},
		Summary: &clustering2.ClusterSummaries{
			Clusters: []*clustering2.ClusterSummary{
				{
					Keys: []string{
						",device_name=sailfish",
						",device_name=sargo",
						",device_name=wembley",
					},
					Shortcut: "some-shortcut-id",
					StepFit: &stepfit.StepFit{
						Status: stepfit.LOW,
					},
					StepPoint: &dataframe.ColumnHeader{
						Offset: regressionCommitNumber,
					},
				},
			},
		},
		CommitNumber:        regressionCommitNumber,
		PrevCommitNumber:    types.CommitNumber(1),
		DisplayCommitNumber: regressionCommitNumber,
	})

	commitAtStep := provider.Commit{
		Subject:      "The subject of the commit where a regression occurred.",
		CommitNumber: regressionCommitNumber,
	}
	previousCommit := provider.Commit{
		Subject:      "The subject of the commit right before where a regression occurred.",
		CommitNumber: types.CommitNumber(1),
	}

	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(2)).Return(commitAtStep, nil)
	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(1)).Return(previousCommit, nil)
	cfg.DirectionAsString = alerts.DOWN

	allMocks.regressionStore.On("GetRegression", testutils.AnyContext, regressionCommitNumber, cfg.IDAsString).Return(nil, nil)
	allMocks.regressionStore.On("SetLow", testutils.AnyContext, regression.AnomalyCommitRange{CommitNumber: regressionCommitNumber, PrevCommitNumber: types.CommitNumber(1), DisplayCommitNumber: regressionCommitNumber}, cfg.IDAsString, resp[0].Frame, resp[0].Summary.Clusters[0]).Return(true, "", nil).Once()

	err := c.reportRegressions(ctx, req, resp, cfg, true) // true means skip notifications
	require.NoError(t, err)

	allMocks.notifier.AssertNotCalled(t, "RegressionFound", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestTraceIdForIngestEvent_Matching(t *testing.T) {
	c, _, _, _, allMocks := createArgsForReportRegressions(t)

	allConfigs := []*alerts.Alert{
		{
			IDAsString: "1",
			Query:      "&id=trace1&id=trace3",
		},
		{
			IDAsString: "3",
			Query:      "&id=trace3",
		},
	}
	allMocks.configProvider.On("GetAllAlertConfigs", testutils.AnyContext, false).Return(
		allConfigs, nil)
	ctx := context.Background()
	ie := &ingestevents.IngestEvent{
		TraceIDs: []string{",id=trace1,", ",id=trace2,"},
	}
	configTracesMap, err := c.getTraceIdConfigsForIngestEvent(ctx, ie)
	assert.Nil(t, err)
	assert.NotNil(t, configTracesMap)
	for _, traces := range configTracesMap {
		assert.Equal(t, ie.TraceIDs[0], traces[0], "Expect the first config to match first trace.")
		assert.False(t, slices.Contains(traces, ie.TraceIDs[1]), "No match expected for second trace.")
	}

}

func TestTraceIdForIngestEvent_MultipleConfigs_Matching(t *testing.T) {
	c, _, _, _, allMocks := createArgsForReportRegressions(t)

	allConfigs := []*alerts.Alert{
		{
			IDAsString: "1",
			Query:      "&id=trace1&id=trace3",
		},
		{
			IDAsString: "3",
			Query:      "&id=trace3",
		},
	}
	allMocks.configProvider.On("GetAllAlertConfigs", testutils.AnyContext, false).Return(
		allConfigs, nil)
	ctx := context.Background()
	ie := &ingestevents.IngestEvent{
		TraceIDs: []string{",id=trace3,"},
	}
	configTracesMap, err := c.getTraceIdConfigsForIngestEvent(ctx, ie)
	assert.Nil(t, err)
	assert.NotNil(t, configTracesMap)
	assert.Equal(t, 2, len(configTracesMap))
}

func TestReportRegressions_OneNewStepDownRegressionFound_OneHighRegressionFoundAndNotified(t *testing.T) {
	ctx := context.Background()
	c, req, resp, cfg, allMocks := createArgsForReportRegressions(t)

	const regressionCommitNumber = types.CommitNumber(2)
	resp = append(resp, &regression.ConfirmedRegression{
		Frame: &frame.FrameResponse{
			DataFrame: &dataframe.DataFrame{
				Header: []*dataframe.ColumnHeader{
					{Offset: 1},
					{Offset: regressionCommitNumber},
				},
				ParamSet: paramtools.ReadOnlyParamSet{
					"device_name": []string{"sailfish", "sargo", "wembley"},
				},
			},
		},
		Summary: &clustering2.ClusterSummaries{
			Clusters: []*clustering2.ClusterSummary{
				{
					Keys: []string{
						",device_name=sailfish",
						",device_name=sargo",
						",device_name=wembley",
					},
					Shortcut: "some-shortcut-id",
					StepFit: &stepfit.StepFit{
						Status: stepfit.LOW,
					},
					StepPoint: &dataframe.ColumnHeader{
						Offset: regressionCommitNumber,
					},
				},
			},
		},
		CommitNumber:        regressionCommitNumber,
		PrevCommitNumber:    types.CommitNumber(1),
		DisplayCommitNumber: regressionCommitNumber,
	}, &regression.ConfirmedRegression{
		Frame: &frame.FrameResponse{
			DataFrame: &dataframe.DataFrame{
				Header: []*dataframe.ColumnHeader{
					{Offset: 1},
					{Offset: regressionCommitNumber},
				},
				ParamSet: paramtools.ReadOnlyParamSet{
					"device_name": []string{"sailfish", "sargo", "wembley"},
				},
			},
		},
		Summary: &clustering2.ClusterSummaries{
			Clusters: []*clustering2.ClusterSummary{
				{
					Keys: []string{
						",device_name=sailfish",
						",device_name=sargo",
						",device_name=wembley",
					},
					Shortcut: "some-shortcut-id2",
					StepFit: &stepfit.StepFit{
						Status: stepfit.HIGH,
					},
					StepPoint: &dataframe.ColumnHeader{
						Offset: regressionCommitNumber,
					},
				},
			},
		},
		CommitNumber:        regressionCommitNumber,
		PrevCommitNumber:    types.CommitNumber(1),
		DisplayCommitNumber: regressionCommitNumber,
	})

	commitAtStep := provider.Commit{
		Subject:      "The subject of the commit where a regression occurred.",
		CommitNumber: regressionCommitNumber,
	}
	previousCommit := provider.Commit{
		Subject:      "The subject of the commit right before where a regression occurred.",
		CommitNumber: types.CommitNumber(1),
	}

	const notificationID = "some-notification-id"

	// First call to CommitFromCommitNumber.
	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(2)).Return(commitAtStep, nil)

	// First call to CommitFromCommitNumber is for the previous commit.
	allMocks.perfGit.On("CommitFromCommitNumber", testutils.AnyContext, types.CommitNumber(1)).Return(previousCommit, nil)
	cfg.DirectionAsString = alerts.BOTH

	// Returns true to indicate that this is a newly found regression. Note that
	// this is called twice, first to store the regression since it's new, then
	// called again to store the notification ID.
	allMocks.regressionStore.On("GetRegression", testutils.AnyContext, regressionCommitNumber, cfg.IDAsString).Return(nil, nil).Once()
	allMocks.regressionStore.On("SetLow", testutils.AnyContext, regression.AnomalyCommitRange{CommitNumber: regressionCommitNumber, PrevCommitNumber: types.CommitNumber(1), DisplayCommitNumber: regressionCommitNumber}, cfg.IDAsString, resp[0].Frame, resp[0].Summary.Clusters[0]).Return(true, "", nil).Twice()
	allMocks.notifier.On("RegressionFound", testutils.AnyContext, commitAtStep, previousCommit, cfg, resp[0].Summary.Clusters[0], resp[0].Frame, mock.Anything).Return(notificationID, nil)

	allMocks.regressionStore.On("GetRegression", testutils.AnyContext, regressionCommitNumber, cfg.IDAsString).Return(nil, nil).Once()
	allMocks.regressionStore.On("SetHigh", testutils.AnyContext, regression.AnomalyCommitRange{CommitNumber: regressionCommitNumber, PrevCommitNumber: types.CommitNumber(1), DisplayCommitNumber: regressionCommitNumber}, cfg.IDAsString, resp[1].Frame, resp[1].Summary.Clusters[0]).Return(false, "", nil)
	allMocks.notifier.On("RegressionFound", testutils.AnyContext, commitAtStep, previousCommit, cfg, resp[0].Summary.Clusters[0], resp[0].Frame, mock.Anything).Return(notificationID, nil)

	err := c.reportRegressions(ctx, req, resp, cfg, false)
	require.NoError(t, err)

	require.Equal(t, notificationID, resp[0].Summary.Clusters[0].NotificationID)
}

func TestGetQueryWithDefaultsIfNeeded(t *testing.T) {
	// Backup original config.
	originalConfig := config.Config
	defer func() { config.Config = originalConfig }()

	// Test case 1: With defaults.
	config.Config = &config.InstanceConfig{
		QueryConfig: config.QueryConfig{
			DefaultParamSelections: map[string][]string{
				"stat": {"value"},
			},
		},
	}
	q, err := getQueryWithDefaultsIfNeeded("test=1")
	require.NoError(t, err)
	assert.Equal(t, "stat=[value]test=[1]", q.KeyValueString())

	// Test case 2: Without defaults.
	config.Config = &config.InstanceConfig{
		QueryConfig: config.QueryConfig{
			DefaultParamSelections: nil,
		},
	}
	q, err = getQueryWithDefaultsIfNeeded("test=1")
	require.NoError(t, err)
	assert.Equal(t, "test=[1]", q.KeyValueString())

	// Test case 3: Query containing some params that are present in default.
	config.Config = &config.InstanceConfig{
		QueryConfig: config.QueryConfig{
			DefaultParamSelections: map[string][]string{
				"stat": {"value"},
				"type": {"canvas"},
			},
		},
	}
	q, err = getQueryWithDefaultsIfNeeded("test=1&stat=other")
	require.NoError(t, err)
	assert.Equal(t, "stat=[other]test=[1]type=[canvas]", q.KeyValueString())
}

func TestProcessAlertConfigForTraces_GroupTracesFlag(t *testing.T) {
	originalConfig := config.Config
	config.Config = &config.InstanceConfig{}
	defer func() { config.Config = originalConfig }()

	c, _, _, _, allMocks := createArgsForReportRegressions(t)
	c.instanceConfig.AnomalyConfig.UseRecursiveLoader = true
	c.flags.NumContinuous = 10

	alertConfig := alerts.Alert{
		DisplayName: "test-alert",
		IDAsString:  "123",
	}
	traceIds := []string{",arch=x86,config=8888,"}

	allMocks.dataFrameBuilder.On("NewNFromKeysRecursive", testutils.AnyContext, mock.Anything, traceIds, int32(10), mock.Anything, true).Return(dataframe.NewEmpty(), nil).Once()

	err := c.ProcessAlertConfigForTraces(context.Background(), alertConfig, traceIds, nil, nil, false, false)
	require.NoError(t, err)

	c.instanceConfig.AnomalyConfig.UseRecursiveLoader = false
	allMocks.dataFrameBuilder.On("NumMatches", testutils.AnyContext, mock.Anything).Return(int64(1), nil).Maybe()
	allMocks.dataFrameBuilder.On("NewNFromQuery", testutils.AnyContext, mock.Anything, mock.Anything, int32(10), mock.Anything).Return(dataframe.NewEmpty(), nil).Maybe()

	_ = c.ProcessAlertConfigForTraces(context.Background(), alertConfig, traceIds, nil, nil, false, false)
}

func TestProcessAlertConfig_LatencyTimerTags(t *testing.T) {
	originalConfig := config.Config
	config.Config = &config.InstanceConfig{}
	defer func() { config.Config = originalConfig }()

	c, _, _, _, allMocks := createArgsForReportRegressions(t)
	c.flags.NumContinuous = 100
	c.flags.Radius = 10

	alertConfig := alerts.Alert{
		DisplayName: "stepfit-large-n",
		IDAsString:  "456",
		Algo:        types.StepFitGrouping,
		Step:        types.OriginalStep,
		Radius:      15,
		K:           0,
	}

	domain := &types.Domain{
		N:   250,
		End: time.Time{},
	}

	allMocks.dataFrameBuilder.On("NumMatches", testutils.AnyContext, mock.Anything).Return(int64(0), nil).Maybe()
	allMocks.dataFrameBuilder.On("NewNFromQuery", testutils.AnyContext, mock.Anything, mock.Anything, int32(250), mock.Anything).Return(dataframe.NewEmpty(), nil).Maybe()

	err := c.ProcessAlertConfig(context.Background(), &alertConfig, "", nil, domain, false)
	require.NoError(t, err)

	// Verify that the Prometheus summary metric was properly emitted with all expected algorithmic labels.
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)

	var found bool
	for _, mf := range mfs {
		if mf.GetName() == "timer_perf_alertconfig_clustering_latency_ns" {
			for _, m := range mf.GetMetric() {
				labels := map[string]string{}
				for _, lp := range m.GetLabel() {
					labels[lp.GetName()] = lp.GetValue()
				}
				if labels["configName"] == "stepfit-large-n" {
					found = true
					assert.Equal(t, "stepfit", labels["algo"])
					assert.Equal(t, "original", labels["step"])
					assert.Equal(t, "15", labels["radius"])
					assert.Equal(t, "0", labels["kClusterCount"])
					assert.Equal(t, "250", labels["commitCount"])
					summary := m.GetSummary()
					require.NotNil(t, summary)
					assert.GreaterOrEqual(t, summary.GetSampleCount(), uint64(1))
					assert.Greater(t, summary.GetSampleSum(), float64(0))
				}
			}
		}
	}
	assert.True(t, found, "Expected timer_perf_alertconfig_clustering_latency_ns to be recorded with configName=stepfit-large-n")
}

func TestRunContinuousClusteringIteration_ConfigsCounterIsCumulative(t *testing.T) {
	originalConfig := config.Config
	config.Config = &config.InstanceConfig{}
	defer func() { config.Config = originalConfig }()

	c, _, _, _, allMocks := createArgsForReportRegressions(t)
	c.flags.NumContinuous = 10
	allMocks.dataFrameBuilder.On("NumMatches", testutils.AnyContext, mock.Anything).Return(int64(0), nil).Maybe()
	allMocks.dataFrameBuilder.On("NewNFromQuery", testutils.AnyContext, mock.Anything, mock.Anything, int32(10), mock.Anything).Return(dataframe.NewEmpty(), nil).Maybe()

	configs := []*alerts.Alert{
		{DisplayName: "iteration-test-a", IDAsString: "9001", Algo: types.StepFitGrouping},
		{DisplayName: "iteration-test-b", IDAsString: "9002", Algo: types.StepFitGrouping},
	}
	configsCounter := metrics2.GetCounter("perf_clustering_configs_total", nil)
	iterationsCounter := metrics2.GetCounter("perf_clustering_iterations_total", nil)
	runsCounter := metrics2.GetCounter("perf_clustering_runs_total", map[string]string{"alert": "iteration-test-a", "alert_id": "9001"})
	configsBefore := configsCounter.Get()
	iterationsBefore := iterationsCounter.Get()
	runsBefore := runsCounter.Get()

	c.runContinuousClusteringIteration(context.Background(), configs)
	c.runContinuousClusteringIteration(context.Background(), configs)

	// The counter must keep growing across passes so that rate()/increase()
	// work; it used to be reset to 0 after every pass.
	assert.Equal(t, int64(4), configsCounter.Get()-configsBefore)
	assert.Equal(t, int64(2), iterationsCounter.Get()-iterationsBefore)
	assert.Equal(t, int64(2), runsCounter.Get()-runsBefore)
}

// findTimerSampleCount returns the number of observations of the given timer
// summary with all the given labels, and whether it was found.
func findTimerSampleCount(t *testing.T, name string, labels map[string]string) (uint64, bool) {
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue metrics
				}
			}
			return m.GetSummary().GetSampleCount(), true
		}
	}
	return 0, false
}

func TestProcessAlertConfigForTraces_LatencyTimerLabels(t *testing.T) {
	originalConfig := config.Config
	config.Config = &config.InstanceConfig{}
	defer func() { config.Config = originalConfig }()

	for _, recursive := range []bool{true, false} {
		t.Run(fmt.Sprintf("recursive=%v", recursive), func(t *testing.T) {
			c, _, _, _, allMocks := createArgsForReportRegressions(t)
			c.instanceConfig.AnomalyConfig.UseRecursiveLoader = recursive
			c.flags.NumContinuous = 10
			allMocks.dataFrameBuilder.On("NewNFromKeysRecursive", testutils.AnyContext, mock.Anything, mock.Anything, int32(10), mock.Anything, true).Return(dataframe.NewEmpty(), nil).Maybe()
			allMocks.dataFrameBuilder.On("NumMatches", testutils.AnyContext, mock.Anything).Return(int64(0), nil).Maybe()
			allMocks.dataFrameBuilder.On("NewNFromQuery", testutils.AnyContext, mock.Anything, mock.Anything, int32(10), mock.Anything).Return(dataframe.NewEmpty(), nil).Maybe()

			displayName := fmt.Sprintf("latency-labels-recursive-%v", recursive)
			alertConfig := alerts.Alert{
				DisplayName:      displayName,
				IDAsString:       "777",
				SubscriptionName: "latency-labels-sub",
			}
			labels := map[string]string{"alert": displayName, "alert_id": "777", "sub_name": "latency-labels-sub"}
			before, _ := findTimerSampleCount(t, "timer_perf_continuous_process_alert_config_for_traces_latency_ns", labels)

			err := c.ProcessAlertConfigForTraces(context.Background(), alertConfig, []string{",arch=x86,config=8888,"}, nil, nil, false, false)
			// The data frame builder returns empty data frames, so detection
			// finds nothing and both paths must succeed.
			require.NoError(t, err)

			after, found := findTimerSampleCount(t, "timer_perf_continuous_process_alert_config_for_traces_latency_ns", labels)
			require.True(t, found, "latency timer not recorded with alert=display name, alert_id and sub_name labels")
			assert.Equal(t, uint64(1), after-before)
		})
	}
}
