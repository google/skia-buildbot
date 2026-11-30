// Copyright 2024 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"encoding/json"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	anomalygroup_proto "go.skia.org/infra/perf/go/anomalygroup/proto/v1"
	anomalygroup_mock "go.skia.org/infra/perf/go/anomalygroup/proto/v1/mocks"
	autobisection_proto "go.skia.org/infra/perf/go/autobisection/proto/v1"
	autobisection_mock "go.skia.org/infra/perf/go/autobisection/proto/v1/mocks"
	culprit_proto "go.skia.org/infra/perf/go/culprit/proto/v1"

	"go.skia.org/infra/perf/go/workflows"
	"go.skia.org/infra/pinpoint/go/common"
	"go.skia.org/infra/pinpoint/go/pinpoint"
	pinpoint_proto "go.skia.org/infra/pinpoint/proto/v1"

	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
)

func setupAnomalyGroupService(
	t *testing.T,
) (string, *anomalygroup_mock.AnomalyGroupServiceServer, func()) {
	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	service := anomalygroup_mock.NewAnomalyGroupServiceServer(t)
	anomalygroup_proto.RegisterAnomalyGroupServiceServer(s, service)
	go func() {
		require.NoError(t, s.Serve(lis))
	}()
	return lis.Addr().String(), service, func() {
		s.Stop()
	}
}

func setupAutobisectionService(
	t *testing.T,
) (string, *autobisection_mock.AutobisectionServiceServer, func()) {
	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	service := autobisection_mock.NewAutobisectionServiceServer(t)
	autobisection_proto.RegisterAutobisectionServiceServer(s, service)
	go func() {
		require.NoError(t, s.Serve(lis))
	}()
	return lis.Addr().String(), service, func() {
		s.Stop()
	}
}

func TestMaybeTriggerBisection_GroupActionBisect_HappyPath(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, b_server, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, _, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	var startCommit int64 = 1
	var endCommit int64 = 10
	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: startCommit,
		EndCommit:   endCommit,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runsperminute",
			"stat":        "sum",
		},
		ImprovementDirection: "UP",
	}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:     anomalyGroupId,
					GroupAction: anomalygroup_proto.GroupActionType_BISECT,
					AnomalyIds:  mockAnomalyIds,
				},
			}, nil)
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          1}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{
				Anomalies: []*anomalygroup_proto.Anomaly{mockAnomaly},
			}, nil)
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(true, nil).Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, startCommit).
		Return(mockStartRevision, nil).
		Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, endCommit).
		Return(mockEndRevision, nil).
		Once()

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, mock.Anything, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "bisectionId"}, nil).
		Once()
	env.OnActivity((&pinpoint.Client{}).FetchJobState, mock.Anything, mock.Anything).
		Return(&pinpoint.FetchJobStateResponse{Status: "completed"}, nil).
		Once()
	ag_server.On("UpdateAnomalyGroup", mock.Anything, mock.Anything).
		Return(
			&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	b_server.On("SaveAutobisection", mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil)

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		AnomalyGroupId:          anomalyGroupId,
		CulpritServiceUrl:       c_addr,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(anomalyGroupBisectedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupCulpritFoundMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupReportedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupIgnoredMetric, nil))
	require.Equal(t, int64(1), metrics.count(autobisectionResultMetric, map[string]string{"status": "INSIGNIFICANT", "job_status": "completed"}))
}

func TestMaybeTriggerBisection_GroupActionBisect_ParseChartStat(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, _, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, _, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	var startCommit int64 = 1
	var endCommit int64 = 10
	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: startCommit,
		EndCommit:   endCommit,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runs_per_minute_max",
			"stat":        "error",
		},
		ImprovementDirection: "UP",
	}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:     anomalyGroupId,
					GroupAction: anomalygroup_proto.GroupActionType_BISECT,
					AnomalyIds:  mockAnomalyIds,
				},
			}, nil)
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          1}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{
				Anomalies: []*anomalygroup_proto.Anomaly{mockAnomaly},
			}, nil)
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(true, nil).Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, startCommit).
		Return(mockStartRevision, nil).
		Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, endCommit).
		Return(mockEndRevision, nil).
		Once()

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, mock.Anything, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "bisectionId"}, nil).
		Once()
	env.OnActivity((&pinpoint.Client{}).FetchJobState, mock.Anything, mock.Anything).
		Return(&pinpoint.FetchJobStateResponse{Status: "completed"}, nil).
		Once()
	ag_server.On("UpdateAnomalyGroup", mock.Anything, mock.Anything).
		Return(
			&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil).Maybe()

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		CulpritServiceUrl:       c_addr,
		AnomalyGroupId:          anomalyGroupId,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	env.AssertExpectations(t)
}

func TestMaybeTriggerBisection_GroupActionReport_HappyPath(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, _, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, c_server, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:         anomalyGroupId,
					GroupAction:     anomalygroup_proto.GroupActionType_REPORT,
					SubsciptionName: "sheriff-y",
					AnomalyIds:      mockAnomalyIds,
				},
			}, nil)
	mockAnomalies := []*anomalygroup_proto.Anomaly{
		{
			StartCommit: int64(100),
			EndCommit:   int64(300),
			Paramset: map[string]string{
				"bot":         "linux-perf",
				"benchmark":   "speedometer",
				"story":       "speedometer",
				"measurement": "runsperminute",
				"stat":        "error",
			},
			ImprovementDirection: "UP",
		},
		{
			StartCommit: int64(130),
			EndCommit:   int64(500),
			Paramset: map[string]string{
				"bot":         "win-10-perf",
				"benchmark":   "speedometer2",
				"story":       "speedometer2",
				"measurement": "runsperminute",
				"stat":        "value",
			},
			ImprovementDirection: "UP",
		},
	}
	mockCulpritAnomalies := []*culprit_proto.Anomaly{
		{
			StartCommit: int64(100),
			EndCommit:   int64(300),
			Paramset: map[string]string{
				"bot":         "linux-perf",
				"benchmark":   "speedometer",
				"story":       "speedometer",
				"measurement": "runsperminute",
				"stat":        "error",
			},
			ImprovementDirection: "UP",
		},
		{
			StartCommit: int64(130),
			EndCommit:   int64(500),
			Paramset: map[string]string{
				"bot":         "win-10-perf",
				"benchmark":   "speedometer2",
				"story":       "speedometer2",
				"measurement": "runsperminute",
				"stat":        "value",
			},
			ImprovementDirection: "UP",
		},
	}
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          10}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{Anomalies: mockAnomalies}, nil)
	mockIssueId := "mock_issue_id"
	c_server.On("NotifyUserOfAnomaly", mock.Anything, &culprit_proto.NotifyUserOfAnomalyRequest{
		AnomalyGroupId: anomalyGroupId,
		Anomaly:        mockCulpritAnomalies,
	}).Return(
		&culprit_proto.NotifyUserOfAnomalyResponse{IssueId: mockIssueId}, nil)

	ag_server.On("UpdateAnomalyGroup", mock.Anything, &anomalygroup_proto.UpdateAnomalyGroupRequest{
		AnomalyGroupId: anomalyGroupId,
		IssueId:        mockIssueId,
	}).Return(
		&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil).Maybe()

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		CulpritServiceUrl:       c_addr,
		AnomalyGroupId:          anomalyGroupId,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(anomalyGroupReportedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupBisectedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupIgnoredMetric, nil))
	require.Equal(t, int64(1), metrics.count(anomalyGroupReportedMetric, map[string]string{"sub_name": "sheriff-y"}))
}

func TestMaybeTriggerBisection_GroupActionBisect_BisectionNotAllowed(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, _, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, c_server, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:     anomalyGroupId,
					GroupAction: anomalygroup_proto.GroupActionType_BISECT,
					AnomalyIds:  mockAnomalyIds,
				},
			}, nil)
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(false, nil).Once()
	mockAnomalies := []*anomalygroup_proto.Anomaly{
		{
			StartCommit: int64(100),
			EndCommit:   int64(300),
			Paramset: map[string]string{
				"bot":         "linux-perf",
				"benchmark":   "speedometer",
				"story":       "speedometer",
				"measurement": "runsperminute",
				"stat":        "error",
			},
			ImprovementDirection: "UP",
		},
		{
			StartCommit: int64(130),
			EndCommit:   int64(500),
			Paramset: map[string]string{
				"bot":         "win-10-perf",
				"benchmark":   "speedometer2",
				"story":       "speedometer2",
				"measurement": "runsperminute",
				"stat":        "value",
			},
			ImprovementDirection: "UP",
		},
	}
	mockCulpritAnomalies := []*culprit_proto.Anomaly{
		{
			StartCommit: int64(100),
			EndCommit:   int64(300),
			Paramset: map[string]string{
				"bot":         "linux-perf",
				"benchmark":   "speedometer",
				"story":       "speedometer",
				"measurement": "runsperminute",
				"stat":        "error",
			},
			ImprovementDirection: "UP",
		},
		{
			StartCommit: int64(130),
			EndCommit:   int64(500),
			Paramset: map[string]string{
				"bot":         "win-10-perf",
				"benchmark":   "speedometer2",
				"story":       "speedometer2",
				"measurement": "runsperminute",
				"stat":        "value",
			},
			ImprovementDirection: "UP",
		},
	}
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          10}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{Anomalies: mockAnomalies}, nil)
	mockIssueId := "mock_issue_id"
	c_server.On("NotifyUserOfAnomaly", mock.Anything, &culprit_proto.NotifyUserOfAnomalyRequest{
		AnomalyGroupId: anomalyGroupId,
		Anomaly:        mockCulpritAnomalies,
	}).Return(
		&culprit_proto.NotifyUserOfAnomalyResponse{IssueId: mockIssueId}, nil)

	ag_server.On("UpdateAnomalyGroup", mock.Anything, &anomalygroup_proto.UpdateAnomalyGroupRequest{
		AnomalyGroupId: anomalyGroupId,
		IssueId:        mockIssueId,
	}).Return(
		&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil).Maybe()

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		CulpritServiceUrl:       c_addr,
		AnomalyGroupId:          anomalyGroupId,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(anomalyGroupReportedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupBisectedMetric, nil))
	require.Equal(t, int64(0), metrics.count(autobisectionResultMetric, map[string]string{"status": "INSIGNIFICANT", "job_status": "completed"}))
}

func TestMaybeTriggerBisection_GroupActionBisect_HappyPath_StoryNameUpdate(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, _, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, _, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	var startCommit int64 = 1
	var endCommit int64 = 10
	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: startCommit,
		EndCommit:   endCommit,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "system_health.common_desktop",
			"story":       "system_health_story_name",
			"measurement": "runsperminute",
			"stat":        "sum",
		},
		ImprovementDirection: "UP",
	}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:     anomalyGroupId,
					GroupAction: anomalygroup_proto.GroupActionType_BISECT,
					AnomalyIds:  mockAnomalyIds,
				},
			}, nil)
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          1}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{
				Anomalies: []*anomalygroup_proto.Anomaly{mockAnomaly},
			}, nil)
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(true, nil).Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, startCommit).
		Return(mockStartRevision, nil).
		Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, endCommit).
		Return(mockEndRevision, nil).
		Once()

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, mock.Anything, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "bisectionId"}, nil).
		Once()
	env.OnActivity((&pinpoint.Client{}).FetchJobState, mock.Anything, mock.Anything).
		Return(&pinpoint.FetchJobStateResponse{Status: "completed"}, nil).
		Once()
	ag_server.On("UpdateAnomalyGroup", mock.Anything, mock.Anything).
		Return(
			&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil).Maybe()

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		AnomalyGroupId:          anomalyGroupId,
		CulpritServiceUrl:       c_addr,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	env.AssertExpectations(t)
}

func TestCreateLegacyBisectJob(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)

	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: 1,
		EndCommit:   10,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runsperminute",
			"stat":        "sum",
			"test_path":   "ChromiumPerf/linux-perf/speedometer/runsperminute/speedometer",
		},
		ImprovementDirection: "UP",
	}
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"

	expectedReq := &pinpoint.BisectJobCreateRequest{
		ComparisonMode: "performance",
		StartGitHash:   mockStartRevision,
		EndGitHash:     mockEndRevision,
		Configuration:  mockAnomaly.Paramset["bot"],
		Benchmark:      mockAnomaly.Paramset["benchmark"],
		Story:          mockAnomaly.Paramset["story"],
		Chart:          mockAnomaly.Paramset["measurement"],
		Statistic:      "",
		TestPath:       "ChromiumPerf/linux-perf/speedometer/runsperminute/speedometer",
	}

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, expectedReq, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "legacyBisectionId"}, nil).
		Once()

	var actualJobId string
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		jobId, err := createBisectJob(
			ctx,
			mockAnomaly,
			mockStartRevision,
			mockEndRevision,
		)
		actualJobId = jobId
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, "legacyBisectionId", actualJobId)
	env.AssertExpectations(t)
}

func TestCreateLegacyBisectJob_EmptyJobID(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)

	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: 1,
		EndCommit:   10,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runsperminute",
			"stat":        "sum",
			"test_path":   "ChromiumPerf/linux-perf/speedometer/runsperminute/speedometer",
		},
		ImprovementDirection: "UP",
	}
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"

	expectedReq := &pinpoint.BisectJobCreateRequest{
		ComparisonMode: "performance",
		StartGitHash:   mockStartRevision,
		EndGitHash:     mockEndRevision,
		Configuration:  mockAnomaly.Paramset["bot"],
		Benchmark:      mockAnomaly.Paramset["benchmark"],
		Story:          mockAnomaly.Paramset["story"],
		Chart:          mockAnomaly.Paramset["measurement"],
		Statistic:      "",
		TestPath:       "ChromiumPerf/linux-perf/speedometer/runsperminute/speedometer",
	}

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, expectedReq, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: ""}, nil).
		Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		_, err := createBisectJob(
			ctx,
			mockAnomaly,
			mockStartRevision,
			mockEndRevision,
		)
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	require.Contains(t, env.GetWorkflowError().Error(), "Chromeperf failed to create a new job")
	env.AssertExpectations(t)
}

func TestWaitPinpointJobCompletion_Completed(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	jobId := "test-job-id"

	env.OnActivity(
		(&pinpoint.Client{}).FetchJobState,
		mock.Anything,
		pinpoint.FetchJobStateRequest{JobID: jobId},
	).Return(&pinpoint.FetchJobStateResponse{Status: "running"}, nil).
		Once()
	env.OnActivity(
		(&pinpoint.Client{}).FetchJobState,
		mock.Anything,
		pinpoint.FetchJobStateRequest{JobID: jobId},
	).Return(&pinpoint.FetchJobStateResponse{Status: "completed"}, nil).
		Once()

	var actualResp *pinpoint.FetchJobStateResponse
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		resp, err := waitPinpointJobCompletion(ctx, jobId, 0)
		actualResp = resp
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NotNil(t, actualResp)
	require.Equal(t, "completed", actualResp.Status)
	env.AssertExpectations(t)
}

func TestWaitPinpointJobCompletion_Failed(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	jobId := "test-job-id"

	env.OnActivity(
		(&pinpoint.Client{}).FetchJobState,
		mock.Anything,
		pinpoint.FetchJobStateRequest{JobID: jobId},
	).Return(&pinpoint.FetchJobStateResponse{Status: "failed"}, nil).
		Once()

	var actualResp *pinpoint.FetchJobStateResponse
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		resp, err := waitPinpointJobCompletion(ctx, jobId, 0)
		actualResp = resp
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NotNil(t, actualResp)
	require.Equal(t, "failed", actualResp.Status)
	env.AssertExpectations(t)
}

func TestWaitPinpointJobCompletion_Cancelled(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	jobId := "test-job-id"

	env.OnActivity(
		(&pinpoint.Client{}).FetchJobState,
		mock.Anything,
		pinpoint.FetchJobStateRequest{JobID: jobId},
	).Return(&pinpoint.FetchJobStateResponse{Status: "cancelled"}, nil).
		Once()

	var actualResp *pinpoint.FetchJobStateResponse
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		resp, err := waitPinpointJobCompletion(ctx, jobId, 0)
		actualResp = resp
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.NotNil(t, actualResp)
	require.Equal(t, "cancelled", actualResp.Status)
	env.AssertExpectations(t)
}

func TestWaitPinpointJobCompletion_Timeout(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	jobId := "test-job-id"

	// Timeout is 10 hours, interval is 30 minutes.
	// It will poll 21 times before timing out.
	env.OnActivity(
		(&pinpoint.Client{}).FetchJobState,
		mock.Anything,
		pinpoint.FetchJobStateRequest{JobID: jobId},
	).Return(&pinpoint.FetchJobStateResponse{Status: "running"}, nil).
		Times(21)

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
		_, err := waitPinpointJobCompletion(ctx, jobId, 0)
		return err
	})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	require.Contains(t, env.GetWorkflowError().Error(), "Pinpoint job timeout")
	env.AssertExpectations(t)
}

func TestExtractCulprits(t *testing.T) {
	testCases := []struct {
		name     string
		jobState string
		expected []*pinpoint_proto.Commit
	}{
		{
			name:     "EmptyResponse",
			jobState: `{}`,
			expected: nil,
		},
		{
			name: "NoDifferentComparison",
			jobState: `{
				"state": [
					{
						"comparisons": {"prev": "same"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit1"}
							]
						}
					}
				]
			}`,
			expected: nil,
		},
		{
			name: "WithDifferentComparison_SingleCommit",
			jobState: `{
				"state": [
					{
						"comparisons": {"next": "different"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit1"}
							]
						}
					},
					{
						"comparisons": {"prev": "different"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit2"}
							]
						}
					}
				]
			}`,
			expected: []*pinpoint_proto.Commit{
				{
					Repository: common.ChromiumSrcGit,
					GitHash:    "commit2",
				},
			},
		},
		{
			name: "WithDifferentComparison_MultipleCommits_MultipleRepos",
			jobState: `{
				"state": [
					{
						"comparisons": {"next": "different"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit0"},
								{"repository": "v8", "git_hash": "commit00"}
							]
						}
					},
					{
						"comparisons": {"prev": "different", "next": "different"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit1"},
								{"repository": "v8", "git_hash": "commit11"}
							]
						}
					},
					{
						"comparisons": {"prev": "different"},
						"change": {
							"commits": [
								{"repository": "chromium", "git_hash": "commit2"},
								{"repository": "v8", "git_hash": "commit22"}
							]
						}
					}
				]
			}`,
			// v8 shorthand will not work in a real scenario. We need to add more mappings and use
			// URLs, since that's what ParsePinpointCommit expects.
			expected: []*pinpoint_proto.Commit{
				{
					Repository: common.ChromiumSrcGit,
					GitHash:    "commit1",
				},
				{
					Repository: "v8",
					GitHash:    "commit11",
				},
				{
					Repository: common.ChromiumSrcGit,
					GitHash:    "commit2",
				},
				{
					Repository: "v8",
					GitHash:    "commit22",
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var response pinpoint.FetchJobStateResponse
			err := json.Unmarshal([]byte(tc.jobState), &response)
			require.NoError(t, err)
			culprits := extractCulpritCommits(&response)
			require.Equal(t, tc.expected, culprits)
		})
	}
}

func TestExtractCulpritCommits(t *testing.T) {
	jobState := &pinpoint.FetchJobStateResponse{
		State: []pinpoint.StateItem{
			{
				Comparisons: map[string]string{"prev": "different"},
				Change: pinpoint.Change{
					Commits: []pinpoint.Commit{
						{Repository: "chromium", GitHash: "commit1"},
						{Repository: "https://v8.googlesource.com/v8/v8.git", GitHash: "commit2"},
					},
				},
			},
		},
	}
	commits := extractCulpritCommits(jobState)
	require.Len(t, commits, 2)
	require.Equal(t, "commit1", commits[0].GitHash)
	require.Equal(t, "https://chromium.googlesource.com/chromium/src.git", commits[0].Repository)
	require.Equal(t, "commit2", commits[1].GitHash)
	require.Equal(t, "https://v8.googlesource.com/v8/v8.git", commits[1].Repository)
}

func TestMaybeTriggerBisection_GroupActionBisect_HappyPath_WithCulprits(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, b_server, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, c_server, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)
	env.RegisterWorkflow(ProcessCulpritWorkflow)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	var startCommit int64 = 1
	var endCommit int64 = 10
	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: startCommit,
		EndCommit:   endCommit,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runsperminute",
			"stat":        "sum",
		},
		ImprovementDirection: "UP",
	}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:         anomalyGroupId,
					GroupAction:     anomalygroup_proto.GroupActionType_BISECT,
					SubsciptionName: "sheriff-x",
					AnomalyIds:      mockAnomalyIds,
				},
			}, nil)
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          1}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{
				Anomalies: []*anomalygroup_proto.Anomaly{mockAnomaly},
			}, nil)
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(true, nil).Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, startCommit).
		Return(mockStartRevision, nil).
		Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, endCommit).
		Return(mockEndRevision, nil).
		Once()

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, mock.Anything, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "bisectionId"}, nil).
		Once()
	diffCount := 1
	env.OnActivity((&pinpoint.Client{}).FetchJobState, mock.Anything, mock.Anything).
		Return(&pinpoint.FetchJobStateResponse{
			Status:          "completed",
			DifferenceCount: &diffCount,
			State: []pinpoint.StateItem{
				{
					Comparisons: map[string]string{"prev": "different"},
					Change: pinpoint.Change{
						Commits: []pinpoint.Commit{
							{Repository: "chromium", GitHash: "culprit_hash_123"},
						},
					},
				},
			},
		}, nil).
		Once()
	ag_server.On("UpdateAnomalyGroup", mock.Anything, mock.Anything).
		Return(
			&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	b_server.On("SaveAutobisection", mock.Anything, mock.Anything).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil)

	c_server.On("PersistCulprit", mock.Anything, mock.Anything).Return(
		&culprit_proto.PersistCulpritResponse{CulpritIds: []string{"cid1"}}, nil)
	c_server.On("NotifyUserOfCulprit", mock.Anything, mock.Anything).Return(
		&culprit_proto.NotifyUserOfCulpritResponse{IssueIds: []string{"issue1"}}, nil)

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		AnomalyGroupId:          anomalyGroupId,
		CulpritServiceUrl:       c_addr,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	require.Equal(t, "bisectionId", resp.JobId)
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(anomalyGroupBisectedMetric, nil))
	require.Equal(t, int64(1), metrics.count(anomalyGroupCulpritFoundMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupReportedMetric, nil))
	require.Equal(t, int64(1), metrics.count(autobisectionResultMetric, map[string]string{"status": "FOUND_CULPRITS", "job_status": "completed"}))
	require.Equal(t, int64(0), metrics.count(autobisectionResultMetric, map[string]string{"status": "INSIGNIFICANT", "job_status": "completed"}))
	// Every workflow counter is labeled with the group's subscription.
	sub := map[string]string{"sub_name": "sheriff-x"}
	require.Equal(t, int64(1), metrics.count(anomalyGroupBisectedMetric, sub))
	require.Equal(t, int64(1), metrics.count(anomalyGroupCulpritFoundMetric, sub))
	require.Equal(t, int64(1), metrics.count(autobisectionResultMetric, map[string]string{"sub_name": "sheriff-x", "status": "FOUND_CULPRITS", "job_status": "completed"}))
	for _, name := range []string{anomalyGroupBisectedMetric, anomalyGroupCulpritFoundMetric, autobisectionResultMetric} {
		for _, tags := range metrics.tagSets(name) {
			require.Equal(t, "sheriff-x", tags["sub_name"], name)
		}
	}
}

func TestMaybeTriggerBisection_GroupActionNoAction_CountsIgnoredGroup(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterActivity(&AnomalyGroupServiceActivity{insecureConn: true})

	anomalyGroupId := "group_id1"
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:         anomalyGroupId,
					GroupAction:     anomalygroup_proto.GroupActionType_NOACTION,
					SubsciptionName: "sheriff-z",
					AnomalyIds:      []string{"anomaly1"},
				},
			}, nil)

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl: ag_addr,
		AnomalyGroupId:         anomalyGroupId,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(anomalyGroupIgnoredMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupReportedMetric, nil))
	require.Equal(t, int64(0), metrics.count(anomalyGroupBisectedMetric, nil))
	require.Equal(t, int64(1), metrics.count(anomalyGroupIgnoredMetric, map[string]string{"sub_name": "sheriff-z"}))
}

func TestMaybeTriggerBisection_GroupActionBisect_NoCulpritFound_CountsResult(t *testing.T) {
	ag_addr, ag_server, ag_cleanup := setupAnomalyGroupService(t)
	defer ag_cleanup()
	b_addr, b_server, b_cleanup := setupAutobisectionService(t)
	defer b_cleanup()
	c_addr, _, c_cleanup := setupCulpritService(t)
	defer c_cleanup()
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	agsa := &AnomalyGroupServiceActivity{insecureConn: true}
	gsa := &GerritServiceActivity{insecureConn: true}
	csa := &CulpritServiceActivity{insecureConn: true}
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(agsa)
	env.RegisterActivity(gsa)
	env.RegisterActivity(csa)
	env.RegisterActivity(bsa)

	anomalyGroupId := "group_id1"
	mockAnomalyIds := []string{"anomaly1"}
	var startCommit int64 = 1
	var endCommit int64 = 10
	mockAnomaly := &anomalygroup_proto.Anomaly{
		StartCommit: startCommit,
		EndCommit:   endCommit,
		Paramset: map[string]string{
			"bot":         "linux-perf",
			"benchmark":   "speedometer",
			"story":       "speedometer",
			"measurement": "runsperminute",
			"stat":        "sum",
		},
		ImprovementDirection: "UP",
	}
	ag_server.On("LoadAnomalyGroupByID", mock.Anything, &anomalygroup_proto.LoadAnomalyGroupByIDRequest{
		AnomalyGroupId: anomalyGroupId}).
		Return(
			&anomalygroup_proto.LoadAnomalyGroupByIDResponse{
				AnomalyGroup: &anomalygroup_proto.AnomalyGroup{
					GroupId:     anomalyGroupId,
					GroupAction: anomalygroup_proto.GroupActionType_BISECT,
					AnomalyIds:  mockAnomalyIds,
				},
			}, nil)
	ag_server.On("FindTopAnomalies", mock.Anything, &anomalygroup_proto.FindTopAnomaliesRequest{
		AnomalyGroupId: anomalyGroupId,
		Limit:          1}).
		Return(
			&anomalygroup_proto.FindTopAnomaliesResponse{
				Anomalies: []*anomalygroup_proto.Anomaly{mockAnomaly},
			}, nil)
	mockStartRevision := "revision1"
	mockEndRevision := "revision10"
	env.OnActivity(agsa.CheckBisectionAllowed, mock.Anything).Return(true, nil).Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, startCommit).
		Return(mockStartRevision, nil).
		Once()
	env.OnActivity(gsa.GetCommitRevision, mock.Anything, endCommit).
		Return(mockEndRevision, nil).
		Once()

	env.OnActivity((&pinpoint.Client{}).CreateBisect, mock.Anything, mock.Anything, true).
		Return(&pinpoint.CreatePinpointResponse{JobID: "bisectionId"}, nil).
		Once()
	diffCount := 0
	env.OnActivity((&pinpoint.Client{}).FetchJobState, mock.Anything, mock.Anything).
		Return(&pinpoint.FetchJobStateResponse{
			Status:          "completed",
			DifferenceCount: &diffCount,
			// More than the two sandwich verification states means the
			// regression reproduced and bisection ran, but found no culprit.
			State: []pinpoint.StateItem{
				{Comparisons: map[string]string{"prev": "same"}},
				{Comparisons: map[string]string{"prev": "same"}},
				{Comparisons: map[string]string{"prev": "same"}},
			},
		}, nil).
		Once()
	ag_server.On("UpdateAnomalyGroup", mock.Anything, mock.Anything).
		Return(
			&anomalygroup_proto.UpdateAnomalyGroupResponse{}, nil)

	b_server.On("SaveAutobisection", mock.Anything, mock.MatchedBy(func(req *autobisection_proto.SaveAutobisectionRequest) bool {
		return req.RegressionStatus == autobisection_proto.RegressionStatus_NO_CULPRIT_FOUND
	})).Return(&autobisection_proto.SaveAutobisectionResponse{}, nil)

	env.ExecuteWorkflow(MaybeTriggerBisectionWorkflow, &workflows.MaybeTriggerBisectionParam{
		AnomalyGroupServiceUrl:  ag_addr,
		AutobisectionServiceUrl: b_addr,
		AnomalyGroupId:          anomalyGroupId,
		CulpritServiceUrl:       c_addr,
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var resp *workflows.MaybeTriggerBisectionResult
	require.NoError(t, env.GetWorkflowResult(&resp))
	require.Equal(t, "bisectionId", resp.JobId)
	env.AssertExpectations(t)
	require.Equal(t, int64(1), metrics.count(autobisectionResultMetric, map[string]string{"status": "NO_CULPRIT_FOUND", "job_status": "completed"}))
	require.Equal(t, int64(0), metrics.count(anomalyGroupCulpritFoundMetric, nil))
	require.Equal(t, int64(1), metrics.count(anomalyGroupBisectedMetric, nil))
}

// runProcessBisectJobResults is a minimal workflow that runs
// processBisectJobResults on its own.
func runProcessBisectJobResults(ctx workflow.Context, jobState *pinpoint.FetchJobStateResponse) error {
	ctx = workflow.WithActivityOptions(ctx, regularActivityOptions)
	return processBisectJobResults(ctx, jobState, &anomalygroup_proto.Anomaly{Id: "anomaly1"}, "group_id1", "unused-url", nil, "sheriff-w")
}

func TestProcessBisectJobResults_FailedAndCancelledJobs_AreLabeledByJobStatus(t *testing.T) {
	for _, status := range []string{"failed", "Cancelled", "something-new"} {
		t.Run(status, func(t *testing.T) {
			testSuite := &testsuite.WorkflowTestSuite{}
			metrics := newCountingMetricsHandler()
			testSuite.SetMetricsHandler(metrics)
			env := testSuite.NewTestWorkflowEnvironment()
			bsa := &AutobisectionServiceActivity{insecureConn: true}
			env.RegisterActivity(bsa)
			env.RegisterWorkflow(runProcessBisectJobResults)
			env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).
				Return(&autobisection_proto.SaveAutobisectionResponse{}, nil).Once()

			// A job that didn't complete has no difference and no bisection
			// states, so it is saved as INSIGNIFICANT; job_status tells it apart.
			env.ExecuteWorkflow(runProcessBisectJobResults, &pinpoint.FetchJobStateResponse{JobID: "job1", Status: status})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			want := map[string]string{"failed": "failed", "Cancelled": "cancelled", "something-new": "other"}[status]
			require.Equal(t, int64(1), metrics.count(autobisectionResultMetric, map[string]string{"sub_name": "sheriff-w", "status": "INSIGNIFICANT", "job_status": want}))
			require.Equal(t, int64(0), metrics.count(autobisectionResultMetric, map[string]string{"status": "INSIGNIFICANT", "job_status": "completed"}))
		})
	}
}

func TestProcessBisectJobResults_SaveFails_DoesNotCountResult(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	metrics := newCountingMetricsHandler()
	testSuite.SetMetricsHandler(metrics)
	env := testSuite.NewTestWorkflowEnvironment()
	bsa := &AutobisectionServiceActivity{insecureConn: true}
	env.RegisterActivity(bsa)
	env.RegisterWorkflow(runProcessBisectJobResults)
	env.OnActivity(bsa.SaveAutobisection, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("save failed"))

	env.ExecuteWorkflow(runProcessBisectJobResults, &pinpoint.FetchJobStateResponse{JobID: "job1", Status: "completed"})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	require.Equal(t, int64(0), metrics.count(autobisectionResultMetric, map[string]string{"status": "INSIGNIFICANT", "job_status": "completed"}))
}
