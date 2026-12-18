// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package louhi

import (
	"context"
	"strings"

	"golang.org/x/oauth2"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_driver/go/td"
)

const (
	// TaskIDPrefix is prepended to a Louhi execution ID to form the Task Driver
	// run ID shared across all stages of a Louhi flow execution.
	TaskIDPrefix = "louhi-"
)

// TaskID returns the deterministic Task Driver run ID for a Louhi flow
// execution.
func TaskID(executionID string) (string, error) {
	executionID = strings.TrimSpace(executionID)
	if executionID == "" {
		return "", skerr.Fmt("Louhi execution ID must not be empty")
	}
	if strings.Contains(executionID, "#") {
		return "", skerr.Fmt("Louhi execution ID must not contain '#'")
	}
	return TaskIDPrefix + executionID, nil
}

// StageRunOptions configures a Task Driver run for a single stage inside a
// Louhi flow execution. All stages in the same Louhi execution share one Task
// Driver run ID and appear as child steps under td.StepIDRoot.
type StageRunOptions struct {
	// ProjectID is the GCP project ID used for Cloud Logging.
	ProjectID string
	// ExecutionID is the Louhi pipeline execution ID.
	ExecutionID string
	// LouhiProjectID is the Louhi project ID used for linking back to Louhi.
	LouhiProjectID string
	// FlowName is the Louhi flow name displayed on the flow's root step.
	FlowName string
	// StageName is the name of this stage's step under root.
	StageName string
	// TokenSource optionally overrides the default OAuth token source.
	TokenSource oauth2.TokenSource
}

// BuildStageRunOptions validates StageRunOptions and converts it to
// td.RunOptions configured to emit a child step under td.StepIDRoot.
func BuildStageRunOptions(opts StageRunOptions) (td.RunOptions, error) {
	projectID := strings.TrimSpace(opts.ProjectID)
	if projectID == "" {
		return td.RunOptions{}, skerr.Fmt("ProjectID is required")
	}
	executionID := strings.TrimSpace(opts.ExecutionID)
	taskID, err := TaskID(executionID)
	if err != nil {
		return td.RunOptions{}, skerr.Wrap(err)
	}
	louhiProjectID := strings.TrimSpace(opts.LouhiProjectID)
	if louhiProjectID == "" {
		return td.RunOptions{}, skerr.Fmt("LouhiProjectID is required")
	}
	flowName := strings.TrimSpace(opts.FlowName)
	if flowName == "" {
		return td.RunOptions{}, skerr.Fmt("FlowName is required")
	}
	stageName := strings.TrimSpace(opts.StageName)
	if stageName == "" {
		return td.RunOptions{}, skerr.Fmt("StageName is required")
	}
	return td.RunOptions{
		ProjectID:    projectID,
		TaskID:       taskID,
		TaskName:     stageName,
		ParentStepID: td.StepIDRoot,
		Properties: &td.RunProperties{
			LouhiExecutionID: executionID,
			LouhiProjectID:   louhiProjectID,
			LouhiFlowName:    flowName,
		},
		TokenSource: opts.TokenSource,
	}, nil
}

// StartStageRun begins a Task Driver run for a Louhi stage, returning a context
// rooted at the stage step (whose parent is td.StepIDRoot). Callers should
// defer td.EndRun(ctx) on the returned context.
func StartStageRun(ctx context.Context, opts StageRunOptions) (context.Context, error) {
	runOpts, err := BuildStageRunOptions(opts)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	return td.StartRunWithOptions(ctx, runOpts)
}
