// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package louhi

// Generate the go code from the protocol buffer definitions.
//go:generate bazelisk run --config=mayberemote //:protoc -- --go_opt=paths=source_relative --go_out=. ./louhi.proto
//go:generate rm -rf ./go.skia.org
//go:generate bazelisk run --config=mayberemote //:goimports "--run_under=cd $PWD &&" -- -w louhi.pb.go

import (
	"context"
	"strings"
	"time"
)

// TriggerType describes how a flow was triggered.
type TriggerType string

const (
	TriggerTypeCommit = "git-change-trigger"
	TriggerTypeCron   = "cron-trigger"
	TriggerTypeManual = "MANUAL"
	TriggerTypePubSub = "pubsub-trigger"

	// SkiaCDStartedByPrefix identifies flows triggered by skia-cd so the
	// notification ingester can correlate Louhi events back to the PENDING
	// FlowExecution created at trigger time.
	SkiaCDStartedByPrefix = "skia-cd:"
)

// FormatSkiaCDStartedBy returns the startedBy value for a skia-cd-triggered
// FlowExecution with the given local DB ID.
func FormatSkiaCDStartedBy(id string) string {
	return SkiaCDStartedByPrefix + id
}

// ParseSkiaCDStartedBy extracts the local DB ID from a startedBy value produced
// by FormatSkiaCDStartedBy.
func ParseSkiaCDStartedBy(startedBy string) (string, bool) {
	id, ok := strings.CutPrefix(startedBy, SkiaCDStartedByPrefix)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// FlowResult describes the result of a flow.
type FlowResult string

const (
	FlowResultUnknown = ""
	FlowResultPending = "pending"
	FlowResultSuccess = "success"
	FlowResultFailure = "failure"
)

// FlowExecution describes one instance of a Louhi flow.
type FlowExecution struct {
	// Artifacts lists artifact URLs reported by Louhi after a build pushes outputs.
	Artifacts []string
	// Build is the in-repo build config name (e.g. from cd/builds.yaml) for runs
	// triggered on a generic Louhi flow; empty for dedicated per-app Louhi flows.
	Build      string
	CreatedAt  time.Time
	FinishedAt time.Time
	// FlowName is the display and grouping key for this execution (either Louhi's
	// flow name or a logical per-build name when sharing a generic Louhi flow).
	FlowName string
	// FlowID identifies the logical flow for this execution (either Louhi's flow
	// unique key or a per-build key when sharing a generic Louhi flow).
	FlowID       string
	GeneratedCLs []string
	GitBranch    string
	GitCommit    string
	// ID is the primary DB document ID (Louhi's pipeline execution ID for
	// Louhi-triggered runs, or a locally generated ID for skia-cd-triggered runs).
	ID string
	// Images lists the target container image paths expected for this build,
	// populated at trigger time so pending/failed runs map to images before
	// Artifacts are reported.
	Images []string
	Link   string
	// LouhiExecutionID is Louhi's pipeline execution ID, populated once Louhi
	// emits a notification for this run.
	LouhiExecutionID string
	// LouhiFlowID is Louhi's actual flow unique key (distinct from FlowID when
	// multiple builds share a generic Louhi flow).
	LouhiFlowID string
	// LouhiFlowName is Louhi's actual flow name (distinct from FlowName when
	// multiple builds share a generic Louhi flow).
	LouhiFlowName string
	ModifiedAt    time.Time
	ProjectID     string
	Result        FlowResult
	SourceCL      string
	StartedBy     string
	TriggerType   TriggerType
}

// Finished returns true if the flow has finished.
func (fe *FlowExecution) Finished() bool {
	return fe.Result == FlowResultSuccess || fe.Result == FlowResultFailure
}

// DB stores information about Louhi flows.
type DB interface {
	// PutFlowExecution inserts or updates the FlowExecution in the DB.
	PutFlowExecution(ctx context.Context, fe *FlowExecution) error
	// DeleteFlowExecution deletes the FlowExecution with the given primary ID
	// from the DB.
	DeleteFlowExecution(ctx context.Context, id string) error
	// GetFlowExecution retrieves the FlowExecution from the DB by its primary
	// ID. Should return nil and no error if the flow with the given ID does not
	// exist.
	GetFlowExecution(ctx context.Context, id string) (*FlowExecution, error)
	// GetFlowExecutionByLouhiID retrieves the FlowExecution with the given
	// Louhi pipeline execution ID. Should return nil and no error if no
	// matching flow exists.
	GetFlowExecutionByLouhiID(ctx context.Context, louhiExecutionID string) (*FlowExecution, error)
	// GetRecentFlowExecutions retrieves up to limitPerFlow most recent flow
	// executions per flow name, ordered newest-first by CreatedAt. If since is
	// non-zero, only executions with CreatedAt >= since are considered; passing
	// a zero since scans the entire collection, so production callers should
	// pass a bounded since window. If finishedOnly is true, pending and
	// in-progress executions are excluded.
	GetRecentFlowExecutions(ctx context.Context, since time.Time, limitPerFlow int, finishedOnly bool) (map[string][]*FlowExecution, error)
}
