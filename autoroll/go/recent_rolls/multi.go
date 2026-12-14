// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package recent_rolls

import (
	"context"

	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/skerr"
)

// MultiDB combines one or more DB implementations. The first DB is used for
// all retrievals; Put writes to every DB in order.
type MultiDB []DB

// NewMultiDB returns a MultiDB instance. At least one DB must be provided.
func NewMultiDB(dbs []DB) (MultiDB, error) {
	if len(dbs) < 1 {
		return nil, skerr.Fmt("At least one DB must be provided.")
	}
	for i, db := range dbs {
		if db == nil {
			return nil, skerr.Fmt("DB at index %d must not be nil.", i)
		}
	}
	return MultiDB(dbs), nil
}

// Put implements DB.
func (d MultiDB) Put(ctx context.Context, roller string, roll *autoroll.AutoRollIssue) error {
	var rvErr error
	for _, db := range d {
		if err := db.Put(ctx, roller, roll); err != nil {
			rvErr = skerr.Wrap(err)
		}
	}
	return rvErr
}

// Get implements DB.
func (d MultiDB) Get(ctx context.Context, roller string, issue int64) (*autoroll.AutoRollIssue, error) {
	return d[0].Get(ctx, roller, issue)
}

// GetRolls implements DB.
func (d MultiDB) GetRolls(ctx context.Context, roller string, cursor string) ([]*autoroll.AutoRollIssue, string, error) {
	return d[0].GetRolls(ctx, roller, cursor)
}

var _ DB = MultiDB{}
