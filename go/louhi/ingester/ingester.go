// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ingester

import (
	"context"
	"sort"
	"sync"
	"time"

	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/gitiles"
	"go.skia.org/infra/go/louhi"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/go/vcsinfo"
)

// NotificationToFlowExecution converts a Notification to a FlowExecution. Note
// that, since not all Notifications contain all of the information about the
// flow, the returned FlowExecution may not be complete.
func NotificationToFlowExecution(ctx context.Context, n *louhi.Notification, ts time.Time) *louhi.FlowExecution {
	var result louhi.FlowResult
	var finishedAt time.Time
	if n.EventSource == louhi.EventSource_PIPELINE {
		if n.EventAction == louhi.EventAction_FAILED {
			result = louhi.FlowResultFailure
			finishedAt = ts
		} else if n.EventAction == louhi.EventAction_FINISHED {
			// Note: from casual observation it seems to be the case that we do not
			// receive both a FINISHED and a FAILED notification when a flow fails.
			// If we determine that to be incorrect, we'll need to change some logic
			// around to ensure that we get the correct result for the flow.
			result = louhi.FlowResultSuccess
			finishedAt = ts
		}
	}
	return &louhi.FlowExecution{
		Artifacts:        n.ArtifactLink,
		CreatedAt:        ts,
		FinishedAt:       finishedAt,
		FlowID:           n.FlowUniqueKey,
		FlowName:         n.FlowName,
		GeneratedCLs:     n.GeneratedCls,
		GitBranch:        n.Branch,
		GitCommit:        n.RefSha,
		ID:               n.PipelineExecutionId,
		Link:             n.Link,
		LouhiExecutionID: n.PipelineExecutionId,
		LouhiFlowID:      n.FlowUniqueKey,
		LouhiFlowName:    n.FlowName,
		ModifiedAt:       ts,
		ProjectID:        n.ProjectId,
		Result:           result,
		StartedBy:        n.StartedBy,
		TriggerType:      louhi.TriggerType(n.TriggerType),
	}
}

// Ingester is used for ingesting Louhi Notifications into a DB.
type Ingester struct {
	db     louhi.DB
	gerrit gerrit.GerritInterface
	repos  []gitiles.GitilesRepo
	// mtx serializes read-modify-write updates within a single ingester process
	// (assuming single-replica ingestion such as datahopper) so concurrent
	// Pub/Sub callbacks for the same execution do not overwrite each other's
	// Artifacts or GeneratedCLs. Multi-replica ingestion would require
	// Firestore transactions instead.
	mtx sync.Mutex
}

// NewIngester returns an Ingester instance.
func NewIngester(db louhi.DB, g gerrit.GerritInterface, repos []gitiles.GitilesRepo) *Ingester {
	return &Ingester{
		db:     db,
		gerrit: g,
		repos:  repos,
	}
}

// mergeFlowExecution merges fields from src into dst in place.
func mergeFlowExecution(dst, src *louhi.FlowExecution) {
	if len(src.Artifacts) > 0 {
		dst.Artifacts = util.NewStringSet(dst.Artifacts, src.Artifacts).Keys()
		sort.Strings(dst.Artifacts)
	}
	if dst.Build == "" {
		dst.Build = src.Build
	}
	if util.TimeIsZero(dst.CreatedAt) || (!util.TimeIsZero(src.CreatedAt) && src.CreatedAt.Before(dst.CreatedAt)) {
		dst.CreatedAt = src.CreatedAt
	}
	if dst.FlowName == "" {
		dst.FlowName = src.FlowName
	}
	if dst.FlowID == "" {
		dst.FlowID = src.FlowID
	}
	if len(src.GeneratedCLs) > 0 {
		dst.GeneratedCLs = util.NewStringSet(dst.GeneratedCLs, src.GeneratedCLs).Keys()
		sort.Strings(dst.GeneratedCLs)
	}
	if dst.GitBranch == "" {
		dst.GitBranch = src.GitBranch
	}
	if dst.GitCommit == "" {
		dst.GitCommit = src.GitCommit
	}
	// Note: this should never happen, since we use ID as the database document
	// ID, so it'll be populated if it made it into the DB.
	if dst.ID == "" {
		dst.ID = src.ID
	}
	if len(dst.Images) == 0 && len(src.Images) > 0 {
		dst.Images = append([]string(nil), src.Images...)
	}
	if dst.Link == "" {
		dst.Link = src.Link
	}
	if dst.LouhiExecutionID == "" {
		dst.LouhiExecutionID = src.LouhiExecutionID
	}
	if dst.LouhiFlowID == "" {
		dst.LouhiFlowID = src.LouhiFlowID
	}
	if dst.LouhiFlowName == "" {
		dst.LouhiFlowName = src.LouhiFlowName
	}
	if dst.ProjectID == "" {
		dst.ProjectID = src.ProjectID
	}
	if src.Finished() && (util.TimeIsZero(dst.FinishedAt) || !src.FinishedAt.Before(dst.FinishedAt)) {
		dst.Result = src.Result
		dst.FinishedAt = src.FinishedAt
	} else if dst.Result == louhi.FlowResultPending {
		dst.Result = louhi.FlowResultUnknown
	}
	if dst.SourceCL == "" {
		dst.SourceCL = src.SourceCL
	}
	if dst.StartedBy == "" {
		dst.StartedBy = src.StartedBy
	}
	if dst.TriggerType == "" {
		dst.TriggerType = src.TriggerType
	}
	if src.ModifiedAt.After(dst.ModifiedAt) {
		dst.ModifiedAt = src.ModifiedAt
	}
}

// UpdateFlowFromNotification retrieves the FlowExecution from the DB, updates
// it from the Notification, and updates it into the DB.
func (i *Ingester) UpdateFlowFromNotification(ctx context.Context, n *louhi.Notification, ts time.Time) error {
	i.mtx.Lock()
	defer i.mtx.Unlock()

	newFlow := NotificationToFlowExecution(ctx, n, ts)
	var oldFlow *louhi.FlowExecution
	var duplicateDocID string
	var err error
	if localID, ok := louhi.ParseSkiaCDStartedBy(n.StartedBy); ok {
		newFlow.ID = localID
		oldFlow, err = i.db.GetFlowExecution(ctx, localID)
		if err != nil {
			return skerr.Wrapf(err, "failed to retrieve flow %q from DB", localID)
		}
		if oldFlow == nil && n.PipelineExecutionId != "" {
			oldFlow, err = i.db.GetFlowExecutionByLouhiID(ctx, n.PipelineExecutionId)
			if err != nil {
				return skerr.Wrapf(err, "failed to retrieve flow by Louhi execution ID %q from DB", n.PipelineExecutionId)
			}
		} else if oldFlow != nil && n.PipelineExecutionId != "" && n.PipelineExecutionId != oldFlow.ID {
			// An out-of-order notification without StartedBy (e.g. CREATED_ARTIFACT)
			// creates an orphan document keyed by PipelineExecutionId. Always
			// check by point lookup so retries after a failed DeleteFlowExecution
			// self-heal rather than leaving duplicate LouhiExecutionID docs.
			orphan, err := i.db.GetFlowExecution(ctx, n.PipelineExecutionId)
			if err != nil {
				return skerr.Wrapf(err, "failed to retrieve orphan flow %q from DB", n.PipelineExecutionId)
			}
			if orphan != nil && (orphan.LouhiExecutionID == "" || orphan.LouhiExecutionID == n.PipelineExecutionId) {
				mergeFlowExecution(oldFlow, orphan)
				duplicateDocID = orphan.ID
			}
		}
	} else if n.PipelineExecutionId != "" {
		oldFlow, err = i.db.GetFlowExecutionByLouhiID(ctx, n.PipelineExecutionId)
		if err != nil {
			return skerr.Wrapf(err, "failed to retrieve flow %q from DB", n.PipelineExecutionId)
		}
	}

	// This might be the first time we've seen this flow.
	if oldFlow == nil {
		oldFlow = newFlow
	}
	mergeFlowExecution(oldFlow, newFlow)

	// Retrieve the CL information for the flow, but only if we haven't done so
	// yet.
	if oldFlow.SourceCL == "" && oldFlow.GitCommit != "" {
		// Retrieve the commit details. Unfortunately, the Louhi notification
		// doesn't include the repo URL, so we have to scan through our list.
		var clDetails *vcsinfo.LongCommit
		for _, repo := range i.repos {
			details, err := repo.Details(ctx, oldFlow.GitCommit)
			if err == nil {
				clDetails = details
				break
			}
		}
		if clDetails == nil {
			return skerr.Fmt("failed to retrieve CL details for commit %s for flow %q", oldFlow.GitCommit, oldFlow.FlowName)
		}
		issue, err := i.gerrit.ExtractIssueFromCommit(clDetails.Body)
		if err != nil {
			return skerr.Wrapf(err, "failed to extract issue number from commit body: %s", clDetails.Body)
		}
		oldFlow.SourceCL = i.gerrit.Url(issue)
	}

	if err := i.db.PutFlowExecution(ctx, oldFlow); err != nil {
		return skerr.Wrapf(err, "failed to update flow %q (Louhi execution %q) in DB", oldFlow.ID, n.PipelineExecutionId)
	}
	if duplicateDocID != "" {
		if err := i.db.DeleteFlowExecution(ctx, duplicateDocID); err != nil {
			return skerr.Wrapf(err, "failed to delete duplicate flow %q from DB", duplicateDocID)
		}
	}
	return nil
}
