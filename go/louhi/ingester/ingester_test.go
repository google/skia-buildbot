// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ingester

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/gitiles"
	gitiles_mocks "go.skia.org/infra/go/gitiles/mocks"
	"go.skia.org/infra/go/louhi"
	louhi_mocks "go.skia.org/infra/go/louhi/mocks"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/go/vcsinfo"
)

const (
	artifactLink   = "http://artifacts/123"
	branch         = "main"
	commit         = "abc123"
	flowID         = "123-456-abc"
	flowLink       = "http://flows/" + id
	flowName       = "My Flow"
	id             = "flow123"
	issueNum       = int64(598597)
	issueUrl       = "https://skia-review.googlesource.com/c/buildbot/+/598597"
	projectID      = "my-project"
	startedByLouhi = "Louhi"
	triggerType    = louhi.TriggerTypeCommit
)

// Timestamps are arbitrary, but finishedTs is after createdTs.
var createdTs = time.Unix(1667309176, 0)
var finishedTs = time.Unix(1667309500, 0)

func helper(t *testing.T, n *louhi.Notification, oldFlow, expect *louhi.FlowExecution, ts time.Time) {
	ctx := context.Background()
	db := &louhi_mocks.DB{}
	if localID, ok := louhi.ParseSkiaCDStartedBy(n.StartedBy); ok {
		db.On("GetFlowExecution", testutils.AnyContext, localID).Return(oldFlow, nil)
		if oldFlow == nil && n.PipelineExecutionId != "" {
			db.On("GetFlowExecutionByLouhiID", testutils.AnyContext, n.PipelineExecutionId).Return(nil, nil)
		} else if oldFlow != nil && n.PipelineExecutionId != "" && n.PipelineExecutionId != oldFlow.ID {
			db.On("GetFlowExecution", testutils.AnyContext, n.PipelineExecutionId).Return(nil, nil)
		}
	} else {
		db.On("GetFlowExecutionByLouhiID", testutils.AnyContext, n.PipelineExecutionId).Return(oldFlow, nil)
	}
	db.On("PutFlowExecution", testutils.AnyContext, expect).Return(nil)
	mockGerrit := &gerrit_mocks.GerritInterface{}
	mockRepo := &gitiles_mocks.GitilesRepo{}
	commitDetails := &vcsinfo.LongCommit{
		Body: "Reviewed-on: " + issueUrl,
	}
	mockRepo.On("Details", testutils.AnyContext, commit).Return(commitDetails, nil)
	mockGerrit.On("ExtractIssueFromCommit", commitDetails.Body).Return(issueNum, nil)
	mockGerrit.On("Url", issueNum).Return(issueUrl)
	repos := []gitiles.GitilesRepo{mockRepo}
	ingester := NewIngester(db, mockGerrit, repos)
	require.NoError(t, ingester.UpdateFlowFromNotification(ctx, n, ts))
	db.AssertExpectations(t)
}

func TestUpdateFlowFromNotification_NewFlow(t *testing.T) {
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        []string{artifactLink},
	}
	var oldFlow *louhi.FlowExecution = nil
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        createdTs,
		FinishedAt:       time.Time{},
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_Success(t *testing.T) {
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FINISHED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        []string{artifactLink},
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:   nil, // Should get filled in.
		CreatedAt:   createdTs,
		FinishedAt:  time.Time{}, // Should get filled in.
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          id,
		Link:        flowLink,
		ModifiedAt:  createdTs, // Should get updated.
		ProjectID:   projectID,
		Result:      louhi.FlowResultUnknown, // Should get updated.
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_Failure(t *testing.T) {
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FAILED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        nil,
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:   nil, // Should stay nil.
		CreatedAt:   createdTs,
		FinishedAt:  time.Time{}, // Should get filled in.
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          id,
		Link:        flowLink,
		ModifiedAt:  createdTs, // Should get updated.
		ProjectID:   projectID,
		Result:      louhi.FlowResultUnknown, // Should get updated.
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        nil,
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultFailure,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_FailureAfterFinished(t *testing.T) {
	// This tests the case where we first receive a "finished" notification,
	// which we interpret as success, but then receive a "failed" notification.
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FAILED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        nil,
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:   nil, // Should stay nil.
		CreatedAt:   createdTs,
		FinishedAt:  finishedTs, // Should stay the same.
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          id,
		Link:        flowLink,
		ModifiedAt:  finishedTs, // Should stay the same.
		ProjectID:   projectID,
		Result:      louhi.FlowResultSuccess, // Should get updated.
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        nil,
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultFailure,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_FinishedAfterFailure(t *testing.T) {
	// This tests the case where we first receive a "failed" notification,
	// but then receive a "finished" notification. This occurs when a user
	// manually retries the flow.
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FINISHED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        nil,
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:   nil, // Should stay nil.
		CreatedAt:   createdTs,
		FinishedAt:  finishedTs, // Should stay the same.
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          id,
		Link:        flowLink,
		ModifiedAt:  finishedTs, // Should stay the same.
		ProjectID:   projectID,
		Result:      louhi.FlowResultFailure, // Should stay the same.
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        nil,
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_StartedAfterFinished(t *testing.T) {
	// This tests the case where we receive the "started" notification after we
	// receive the "finished" notification. Pub/sub message ordering is not
	// guaranteed.
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
		ArtifactLink:        nil,
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:   []string{artifactLink}, // Shouldn't be overwritten.
		CreatedAt:   finishedTs,             // Should get updated.
		FinishedAt:  finishedTs,
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          id,
		Link:        flowLink,
		ModifiedAt:  finishedTs, // Shouldn't change.
		ProjectID:   projectID,
		Result:      louhi.FlowResultSuccess, // Shouldn't change.
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_GeneratedCLs(t *testing.T) {
	n := &louhi.Notification{
		ProjectId:           projectID,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_CREATED_ARTIFACT,
		GeneratedCls:        []string{issueUrl},
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:    []string{artifactLink}, // Shouldn't be overwritten.
		CreatedAt:    createdTs,              // Should get updated.
		FinishedAt:   time.Time{},
		FlowID:       flowID,
		FlowName:     flowName,
		GeneratedCLs: nil, // Should get filled in.
		GitBranch:    branch,
		GitCommit:    commit,
		ID:           id,
		Link:         flowLink,
		ModifiedAt:   createdTs, // Should get updated.
		ProjectID:    projectID,
		Result:       louhi.FlowResultUnknown, // Shouldn't change.
		StartedBy:    startedByLouhi,
		TriggerType:  triggerType,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        createdTs,
		FinishedAt:       time.Time{},
		FlowID:           flowID,
		FlowName:         flowName,
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		// Not provided by the new notification but obtainable via GitCommit.
		SourceCL:    issueUrl,
		StartedBy:   startedByLouhi,
		TriggerType: triggerType,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_SkiaCDPendingToStarted(t *testing.T) {
	const localID = "local-uuid-1"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:   pendingTs,
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        pendingTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_SkiaCDPendingToFinished(t *testing.T) {
	const localID = "local-uuid-2"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FINISHED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
		ArtifactLink:        []string{artifactLink},
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:   pendingTs,
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        pendingTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_SkiaCDCreatedArtifactByLouhiID(t *testing.T) {
	const localID = "local-uuid-3"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	n := &louhi.Notification{
		PipelineExecutionId: id,
		EventAction:         louhi.EventAction_CREATED_ARTIFACT,
		GeneratedCls:        []string{issueUrl},
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_EmptyPipelineExecutionID(t *testing.T) {
	ctx := context.Background()
	n := &louhi.Notification{
		ProjectId:     projectID,
		FlowName:      flowName,
		FlowUniqueKey: flowID,
		EventAction:   louhi.EventAction_STARTED,
		Branch:        branch,
		RefSha:        commit,
		StartedBy:     startedByLouhi,
		TriggerType:   triggerType,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:     createdTs,
		FlowID:        flowID,
		FlowName:      flowName,
		GitBranch:     branch,
		GitCommit:     commit,
		LouhiFlowID:   flowID,
		LouhiFlowName: flowName,
		ModifiedAt:    createdTs,
		ProjectID:     projectID,
		Result:        louhi.FlowResultUnknown,
		SourceCL:      issueUrl,
		StartedBy:     startedByLouhi,
		TriggerType:   triggerType,
	}
	db := &louhi_mocks.DB{}
	// Must NOT call GetFlowExecutionByLouhiID when PipelineExecutionId is empty.
	db.On("PutFlowExecution", testutils.AnyContext, expect).Return(nil)
	mockGerrit := &gerrit_mocks.GerritInterface{}
	mockRepo := &gitiles_mocks.GitilesRepo{}
	commitDetails := &vcsinfo.LongCommit{Body: "Reviewed-on: " + issueUrl}
	mockRepo.On("Details", testutils.AnyContext, commit).Return(commitDetails, nil)
	mockGerrit.On("ExtractIssueFromCommit", commitDetails.Body).Return(issueNum, nil)
	mockGerrit.On("Url", issueNum).Return(issueUrl)
	ing := NewIngester(db, mockGerrit, []gitiles.GitilesRepo{mockRepo})
	require.NoError(t, ing.UpdateFlowFromNotification(ctx, n, createdTs))
	db.AssertExpectations(t)
}

func TestUpdateFlowFromNotification_SkiaCDNotFoundInDB(t *testing.T) {
	const localID = "local-uuid-missing"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, nil, expect, createdTs)
}

func TestUpdateFlowFromNotification_SkiaCDFallbackByLouhiID(t *testing.T) {
	ctx := context.Background()
	const localID = "local-uuid-fallback"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FINISHED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	existingByLouhiID := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GeneratedCLs:     []string{issueUrl},
		ID:               id,
		LouhiExecutionID: id,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	db := &louhi_mocks.DB{}
	db.On("GetFlowExecution", testutils.AnyContext, localID).Return(nil, nil)
	db.On("GetFlowExecutionByLouhiID", testutils.AnyContext, id).Return(existingByLouhiID, nil)
	db.On("PutFlowExecution", testutils.AnyContext, expect).Return(nil)
	mockGerrit := &gerrit_mocks.GerritInterface{}
	mockRepo := &gitiles_mocks.GitilesRepo{}
	commitDetails := &vcsinfo.LongCommit{Body: "Reviewed-on: " + issueUrl}
	mockRepo.On("Details", testutils.AnyContext, commit).Return(commitDetails, nil)
	mockGerrit.On("ExtractIssueFromCommit", commitDetails.Body).Return(issueNum, nil)
	mockGerrit.On("Url", issueNum).Return(issueUrl)
	ing := NewIngester(db, mockGerrit, []gitiles.GitilesRepo{mockRepo})
	require.NoError(t, ing.UpdateFlowFromNotification(ctx, n, finishedTs))
	db.AssertExpectations(t)
}

func TestUpdateFlowFromNotification_SkiaCDPendingToFailed(t *testing.T) {
	const localID = "local-uuid-failed"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FAILED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:   pendingTs,
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        pendingTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultFailure,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, finishedTs)
}

func TestUpdateFlowFromNotification_SkiaCDStartedAfterFinished(t *testing.T) {
	const localID = "local-uuid-out-of-order"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	oldFlow := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        pendingTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		Artifacts:        []string{artifactLink},
		CreatedAt:        pendingTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_SkiaCDPendingToCreatedArtifact(t *testing.T) {
	const localID = "local-uuid-artifact-first"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_CREATED_ARTIFACT,
		GeneratedCls:        []string{issueUrl},
		StartedBy:           startedBy,
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:   pendingTs,
		FlowID:      flowID,
		FlowName:    flowName,
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        pendingTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_SkiaCDReconcilesOrphanByLouhiID(t *testing.T) {
	ctx := context.Background()
	const localID = "local-uuid-orphan-reconcile"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	artifactTs := createdTs.Add(-5 * time.Second)

	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	pendingFlow := &louhi.FlowExecution{
		Build:       "helloworld",
		CreatedAt:   pendingTs,
		FlowID:      "buildbot:helloworld",
		FlowName:    "buildbot/helloworld",
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		Images:      []string{"gcr.io/skia-public/helloworld"},
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	// Created earlier by an out-of-order CREATED_ARTIFACT notification that
	// had only PipelineExecutionId and GeneratedCls.
	orphan := &louhi.FlowExecution{
		CreatedAt:        artifactTs,
		GeneratedCLs:     []string{issueUrl},
		ID:               id,
		LouhiExecutionID: id,
		ModifiedAt:       artifactTs,
	}
	expect := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        pendingTs,
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Images:           []string{"gcr.io/skia-public/helloworld"},
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}

	var callOrder []string
	db := &louhi_mocks.DB{}
	db.On("GetFlowExecution", testutils.AnyContext, localID).Return(pendingFlow, nil)
	db.On("GetFlowExecution", testutils.AnyContext, id).Return(orphan, nil)
	db.On("PutFlowExecution", testutils.AnyContext, expect).Run(func(args mock.Arguments) {
		callOrder = append(callOrder, "PutFlowExecution")
	}).Return(nil)
	db.On("DeleteFlowExecution", testutils.AnyContext, id).Run(func(args mock.Arguments) {
		callOrder = append(callOrder, "DeleteFlowExecution")
	}).Return(nil)

	mockGerrit := &gerrit_mocks.GerritInterface{}
	mockRepo := &gitiles_mocks.GitilesRepo{}
	commitDetails := &vcsinfo.LongCommit{Body: "Reviewed-on: " + issueUrl}
	mockRepo.On("Details", testutils.AnyContext, commit).Return(commitDetails, nil)
	mockGerrit.On("ExtractIssueFromCommit", commitDetails.Body).Return(issueNum, nil)
	mockGerrit.On("Url", issueNum).Return(issueUrl)
	ing := NewIngester(db, mockGerrit, []gitiles.GitilesRepo{mockRepo})
	require.NoError(t, ing.UpdateFlowFromNotification(ctx, n, createdTs))
	db.AssertExpectations(t)
	require.Equal(t, []string{"PutFlowExecution", "DeleteFlowExecution"}, callOrder)
}

func TestUpdateFlowFromNotification_GenericFlowPreservesBuildAndImages(t *testing.T) {
	const localID = "local-uuid-generic"
	const genericFlowID = "generic-louhi-uuid"
	const genericFlowName = "Generic buildbot"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       genericFlowID,
		FlowName:            genericFlowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	oldFlow := &louhi.FlowExecution{
		Build:       "helloworld",
		CreatedAt:   pendingTs,
		FlowID:      "buildbot:helloworld",
		FlowName:    "buildbot/helloworld",
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		Images:      []string{"gcr.io/skia-public/helloworld"},
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	expect := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        pendingTs,
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Images:           []string{"gcr.io/skia-public/helloworld"},
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      genericFlowID,
		LouhiFlowName:    genericFlowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}
	helper(t, n, oldFlow, expect, createdTs)
}

func TestUpdateFlowFromNotification_StageEventsDoNotSetTerminalResult(t *testing.T) {
	for _, action := range []louhi.EventAction{louhi.EventAction_FINISHED, louhi.EventAction_FAILED} {
		t.Run(action.String(), func(t *testing.T) {
			const localID = "local-uuid-stage"
			startedBy := louhi.FormatSkiaCDStartedBy(localID)
			pendingTs := createdTs.Add(-10 * time.Second)
			n := &louhi.Notification{
				ProjectId:           projectID,
				FlowUniqueKey:       flowID,
				FlowName:            flowName,
				PipelineExecutionId: id,
				EventSource:         louhi.EventSource_STAGE,
				EventAction:         action,
				Link:                flowLink,
				Branch:              branch,
				RefSha:              commit,
				TriggerType:         louhi.TriggerTypePubSub,
				StartedBy:           startedBy,
			}
			oldFlow := &louhi.FlowExecution{
				Build:       "helloworld",
				CreatedAt:   pendingTs,
				FlowID:      "buildbot:helloworld",
				FlowName:    "buildbot/helloworld",
				GitBranch:   branch,
				GitCommit:   commit,
				ID:          localID,
				ModifiedAt:  pendingTs,
				Result:      louhi.FlowResultPending,
				StartedBy:   startedBy,
				TriggerType: louhi.TriggerTypePubSub,
			}
			expect := &louhi.FlowExecution{
				Build:            "helloworld",
				CreatedAt:        pendingTs,
				FinishedAt:       time.Time{},
				FlowID:           "buildbot:helloworld",
				FlowName:         "buildbot/helloworld",
				GitBranch:        branch,
				GitCommit:        commit,
				ID:               localID,
				Link:             flowLink,
				LouhiExecutionID: id,
				LouhiFlowID:      flowID,
				LouhiFlowName:    flowName,
				ModifiedAt:       finishedTs,
				ProjectID:        projectID,
				Result:           louhi.FlowResultUnknown,
				SourceCL:         issueUrl,
				StartedBy:        startedBy,
				TriggerType:      louhi.TriggerTypePubSub,
			}
			helper(t, n, oldFlow, expect, finishedTs)
		})
	}
}

func TestUpdateFlowFromNotification_SerializesConcurrentUpdates(t *testing.T) {
	ctx := context.Background()
	const cl1 = "https://skia-review.googlesource.com/c/k8s-config/+/1001"
	const cl2 = "https://skia-review.googlesource.com/c/buildbot/+/1002"

	stored := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        createdTs,
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               "local-concurrent",
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        louhi.FormatSkiaCDStartedBy("local-concurrent"),
		TriggerType:      louhi.TriggerTypePubSub,
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var stateMtx sync.Mutex

	db := &louhi_mocks.DB{}
	db.On("GetFlowExecutionByLouhiID", testutils.AnyContext, id).Return(
		func(_ context.Context, _ string) *louhi.FlowExecution {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			stateMtx.Lock()
			defer stateMtx.Unlock()
			cp := *stored
			cp.GeneratedCLs = append([]string(nil), stored.GeneratedCLs...)
			return &cp
		},
		func(_ context.Context, _ string) error { return nil },
	)
	db.On("PutFlowExecution", testutils.AnyContext, mock.AnythingOfType("*louhi.FlowExecution")).Return(
		func(_ context.Context, fe *louhi.FlowExecution) error {
			defer inFlight.Add(-1)
			stateMtx.Lock()
			defer stateMtx.Unlock()
			cp := *fe
			cp.GeneratedCLs = append([]string(nil), fe.GeneratedCLs...)
			stored = &cp
			return nil
		},
	)

	ing := NewIngester(db, &gerrit_mocks.GerritInterface{}, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, cl := range []string{cl1, cl2} {
		cl := cl
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- ing.UpdateFlowFromNotification(ctx, &louhi.Notification{
				PipelineExecutionId: id,
				EventSource:         louhi.EventSource_PIPELINE,
				EventAction:         louhi.EventAction_CREATED_ARTIFACT,
				GeneratedCls:        []string{cl},
			}, finishedTs)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), maxInFlight.Load())
	require.Equal(t, []string{cl2, cl1}, stored.GeneratedCLs)
	db.AssertExpectations(t)
}

func TestUpdateFlowFromNotification_SkiaCDOrphanRetryAfterDeleteFailure(t *testing.T) {
	ctx := context.Background()
	const localID = "local-uuid-orphan-retry"
	startedBy := louhi.FormatSkiaCDStartedBy(localID)
	pendingTs := createdTs.Add(-10 * time.Second)
	artifactTs := createdTs.Add(-5 * time.Second)

	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_STARTED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         louhi.TriggerTypePubSub,
		StartedBy:           startedBy,
	}
	pendingFlow := &louhi.FlowExecution{
		Build:       "helloworld",
		CreatedAt:   pendingTs,
		FlowID:      "buildbot:helloworld",
		FlowName:    "buildbot/helloworld",
		GitBranch:   branch,
		GitCommit:   commit,
		ID:          localID,
		Images:      []string{"gcr.io/skia-public/helloworld"},
		ModifiedAt:  pendingTs,
		Result:      louhi.FlowResultPending,
		StartedBy:   startedBy,
		TriggerType: louhi.TriggerTypePubSub,
	}
	orphan := &louhi.FlowExecution{
		CreatedAt:        artifactTs,
		GeneratedCLs:     []string{issueUrl},
		ID:               id,
		LouhiExecutionID: id,
		ModifiedAt:       artifactTs,
	}
	expected := &louhi.FlowExecution{
		Build:            "helloworld",
		CreatedAt:        pendingTs,
		FlowID:           "buildbot:helloworld",
		FlowName:         "buildbot/helloworld",
		GeneratedCLs:     []string{issueUrl},
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               localID,
		Images:           []string{"gcr.io/skia-public/helloworld"},
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       createdTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultUnknown,
		SourceCL:         issueUrl,
		StartedBy:        startedBy,
		TriggerType:      louhi.TriggerTypePubSub,
	}

	db := &louhi_mocks.DB{}
	// First attempt: PutFlowExecution succeeds, setting LouhiExecutionID, then
	// DeleteFlowExecution fails transiently.
	db.On("GetFlowExecution", testutils.AnyContext, localID).Return(pendingFlow, nil).Once()
	db.On("GetFlowExecution", testutils.AnyContext, id).Return(orphan, nil).Once()
	db.On("PutFlowExecution", testutils.AnyContext, expected).Return(nil).Once()
	db.On("DeleteFlowExecution", testutils.AnyContext, id).Return(errors.New("transient delete error")).Once()

	// Second attempt (Pub/Sub redelivery): local doc already has
	// LouhiExecutionID set, yet orphan reconciliation still runs by point lookup
	// and deletes the duplicate doc cleanly.
	alreadyLinked := *expected
	db.On("GetFlowExecution", testutils.AnyContext, localID).Return(&alreadyLinked, nil).Once()
	db.On("GetFlowExecution", testutils.AnyContext, id).Return(orphan, nil).Once()
	db.On("PutFlowExecution", testutils.AnyContext, expected).Return(nil).Once()
	db.On("DeleteFlowExecution", testutils.AnyContext, id).Return(nil).Once()

	mockGerrit := &gerrit_mocks.GerritInterface{}
	mockRepo := &gitiles_mocks.GitilesRepo{}
	commitDetails := &vcsinfo.LongCommit{Body: "Reviewed-on: " + issueUrl}
	mockRepo.On("Details", testutils.AnyContext, commit).Return(commitDetails, nil).Once()
	mockGerrit.On("ExtractIssueFromCommit", commitDetails.Body).Return(issueNum, nil).Once()
	mockGerrit.On("Url", issueNum).Return(issueUrl).Once()

	ing := NewIngester(db, mockGerrit, []gitiles.GitilesRepo{mockRepo})
	require.Error(t, ing.UpdateFlowFromNotification(ctx, n, createdTs))
	require.NoError(t, ing.UpdateFlowFromNotification(ctx, n, createdTs))
	db.AssertExpectations(t)
}

func TestUpdateFlowFromNotification_StaleTerminalDoesNotClobberNewerResult(t *testing.T) {
	earlierFinishedTs := finishedTs.Add(-time.Minute)
	n := &louhi.Notification{
		ProjectId:           projectID,
		FlowUniqueKey:       flowID,
		FlowName:            flowName,
		PipelineExecutionId: id,
		EventSource:         louhi.EventSource_PIPELINE,
		EventAction:         louhi.EventAction_FAILED,
		Link:                flowLink,
		Branch:              branch,
		RefSha:              commit,
		TriggerType:         triggerType,
		StartedBy:           startedByLouhi,
	}
	oldFlow := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	expect := &louhi.FlowExecution{
		CreatedAt:        createdTs,
		FinishedAt:       finishedTs,
		FlowID:           flowID,
		FlowName:         flowName,
		GitBranch:        branch,
		GitCommit:        commit,
		ID:               id,
		Link:             flowLink,
		LouhiExecutionID: id,
		LouhiFlowID:      flowID,
		LouhiFlowName:    flowName,
		ModifiedAt:       finishedTs,
		ProjectID:        projectID,
		Result:           louhi.FlowResultSuccess,
		SourceCL:         issueUrl,
		StartedBy:        startedByLouhi,
		TriggerType:      triggerType,
	}
	helper(t, n, oldFlow, expect, earlierFinishedTs)
}
