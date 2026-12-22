// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package firestore

import (
	"context"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/datastore"
	fs "cloud.google.com/go/firestore"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.skia.org/infra/go/firestore"
	"go.skia.org/infra/go/louhi"
	"go.skia.org/infra/go/skerr"
)

const (
	collectionFlowExecutions = "flow_executions"
	defaultAttempts          = 3
	defaultTimeout           = 10 * time.Second
	// queryMultiTimeout must exceed firestore.MAX_ITER_TIME (50s) so IterDocs
	// can pause and resume cleanly across large scans.
	queryMultiTimeout = 60 * time.Second
)

// FirestoreDB is a louhi.DB implementation backed by Firestore.
type FirestoreDB struct {
	client     *firestore.Client
	executions *fs.CollectionRef
}

// NewDB returns a louhi.DB implementation backed by Firestore.
func NewDB(ctx context.Context, project, app, instance string) (*FirestoreDB, error) {
	ts, err := google.DefaultTokenSource(ctx, datastore.ScopeDatastore)
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to create TokenSource")
	}
	client, err := firestore.NewClient(ctx, project, app, instance, option.WithTokenSource(ts))
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to create firestore client")
	}
	return newDBWithClient(ctx, client), nil
}

// newDBWithClient returns a FirestoreDB instance which uses the given Client.
func newDBWithClient(ctx context.Context, client *firestore.Client) *FirestoreDB {
	return &FirestoreDB{
		client:     client,
		executions: client.Collection(collectionFlowExecutions),
	}
}

func (db *FirestoreDB) docRef(id string) (*fs.DocumentRef, error) {
	if id == "" {
		return nil, skerr.Fmt("ID is required.")
	}
	if id == "." || id == ".." || strings.Contains(id, "/") {
		return nil, skerr.Fmt("invalid ID %q", id)
	}
	return db.executions.Doc(id), nil
}

// PutFlowExecution implements DB.
func (db *FirestoreDB) PutFlowExecution(ctx context.Context, flow *louhi.FlowExecution) error {
	ref, err := db.docRef(flow.ID)
	if err != nil {
		return err
	}
	if _, err := db.client.Set(ctx, ref, flow, defaultAttempts, defaultTimeout); err != nil {
		return skerr.Wrapf(err, "failed to set flow")
	}
	return nil
}

// DeleteFlowExecution implements DB.
func (db *FirestoreDB) DeleteFlowExecution(ctx context.Context, id string) error {
	ref, err := db.docRef(id)
	if err != nil {
		return err
	}
	if _, err := db.client.Delete(ctx, ref, defaultAttempts, defaultTimeout); err != nil {
		return skerr.Wrapf(err, "failed to delete flow")
	}
	return nil
}

// GetFlowExecution implements DB.
func (db *FirestoreDB) GetFlowExecution(ctx context.Context, id string) (*louhi.FlowExecution, error) {
	ref, err := db.docRef(id)
	if err != nil {
		return nil, nil
	}
	doc, err := db.client.Get(ctx, ref, defaultAttempts, defaultTimeout)
	if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	var rv louhi.FlowExecution
	if err := doc.DataTo(&rv); err != nil {
		return nil, skerr.Wrapf(err, "failed to decode flow from DB")
	}
	return &rv, nil
}

// GetFlowExecutionByLouhiID implements DB.
func (db *FirestoreDB) GetFlowExecutionByLouhiID(ctx context.Context, louhiExecutionID string) (*louhi.FlowExecution, error) {
	if louhiExecutionID == "" {
		return nil, nil
	}
	q := db.executions.Where("LouhiExecutionID", "==", louhiExecutionID).Limit(2)
	var matched []*fs.DocumentSnapshot
	if err := db.client.IterDocs(ctx, "GetFlowExecutionByLouhiID", louhiExecutionID, q, defaultAttempts, defaultTimeout, func(doc *fs.DocumentSnapshot) error {
		matched = append(matched, doc)
		return nil
	}); err != nil {
		return nil, skerr.Wrap(err)
	}
	if len(matched) == 0 {
		return nil, nil
	}
	if len(matched) > 1 {
		return nil, skerr.Fmt("Found multiple flow executions with LouhiExecutionID %s", louhiExecutionID)
	}
	var rv louhi.FlowExecution
	if err := matched[0].DataTo(&rv); err != nil {
		return nil, skerr.Wrapf(err, "failed to decode flow from DB")
	}
	return &rv, nil
}

// GetRecentFlowExecutions implements DB.
func (db *FirestoreDB) GetRecentFlowExecutions(ctx context.Context, since time.Time, limitPerFlow int, finishedOnly bool) (map[string][]*louhi.FlowExecution, error) {
	if limitPerFlow <= 0 {
		return nil, skerr.Fmt("limitPerFlow must be positive, got %d", limitPerFlow)
	}
	q := db.executions.Query
	if !since.IsZero() {
		q = q.Where("CreatedAt", ">=", since)
	}
	q = q.OrderBy("CreatedAt", fs.Desc)

	rv := map[string][]*louhi.FlowExecution{}
	seenIDs := map[string]struct{}{}
	if err := db.client.IterDocs(ctx, "GetRecentFlowExecutions", "", q, defaultAttempts, queryMultiTimeout, func(doc *fs.DocumentSnapshot) error {
		fe := new(louhi.FlowExecution)
		if err := doc.DataTo(fe); err != nil {
			return skerr.Wrap(err)
		}
		if fe.FlowName == "" {
			return nil
		}
		if finishedOnly && !fe.Finished() {
			return nil
		}
		if _, seen := seenIDs[doc.Ref.ID]; seen {
			return nil
		}
		execs := rv[fe.FlowName]
		if len(execs) >= limitPerFlow && fe.CreatedAt.Before(execs[limitPerFlow-1].CreatedAt) {
			return nil
		}
		seenIDs[doc.Ref.ID] = struct{}{}
		rv[fe.FlowName] = append(execs, fe)
		return nil
	}); err != nil {
		return nil, skerr.Wrapf(err, "failed to search FlowExecutions")
	}
	for flowName, execs := range rv {
		sort.Slice(execs, func(i, j int) bool {
			if !execs[i].CreatedAt.Equal(execs[j].CreatedAt) {
				return execs[i].CreatedAt.After(execs[j].CreatedAt)
			}
			return execs[i].ID < execs[j].ID
		})
		if len(execs) > limitPerFlow {
			rv[flowName] = execs[:limitPerFlow]
		}
	}
	return rv, nil
}

var _ louhi.DB = &FirestoreDB{}
