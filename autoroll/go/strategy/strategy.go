// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package strategy

import (
	"context"
	"fmt"
	"sync"
	"time"

	"cloud.google.com/go/datastore"
	"go.skia.org/infra/go/ds"
	"go.skia.org/infra/go/skerr"
)

const (
	// StrategyHistoryLength is the number of StrategyChanges which may be
	// returned by StrategyHistory.GetHistory().
	StrategyHistoryLength = 25
)

// Fake ancestor we supply for all ModeChanges, to force consistency.
// We lose some performance this way but it keeps our tests from
// flaking.
func fakeAncestor() *datastore.Key {
	rv := ds.NewKey(ds.KIND_AUTOROLL_STRATEGY_ANCESTOR)
	rv.ID = 13 // Bogus ID.
	return rv
}

// StrategyChange is a struct used for describing a change in the AutoRoll strategy.
type StrategyChange struct {
	Message   string    `datastore:"message" json:"message"`
	Strategy  string    `datastore:"strategy" json:"strategy"`
	BatchSize int       `datastore:"batch_size" json:"batch_size"`
	Roller    string    `datastore:"roller" json:"-"`
	Time      time.Time `datastore:"time" json:"time"`
	User      string    `datastore:"user" json:"user"`
}

// Copy returns a copy of the StrategyChange.
func (c *StrategyChange) Copy() *StrategyChange {
	return &StrategyChange{
		Message:   c.Message,
		Strategy:  c.Strategy,
		BatchSize: c.BatchSize,
		Roller:    c.Roller,
		Time:      c.Time,
		User:      c.User,
	}
}

// Load implements datastore.PropertyLoadSaver, ignoring unknown properties so
// rolling schema changes on StrategyChange do not fail with ErrFieldMismatch.
// Filtering before LoadStruct prevents an unknown property from masking a type
// mismatch on a known field
func (c *StrategyChange) Load(ps []datastore.Property) error {
	known := make([]datastore.Property, 0, len(ps))
	for _, p := range ps {
		switch p.Name {
		case "message", "strategy", "batch_size", "roller", "time", "user":
			known = append(known, p)
		}
	}
	return datastore.LoadStruct(c, known)
}

// Save implements datastore.PropertyLoadSaver
func (c *StrategyChange) Save() ([]datastore.Property, error) {
	return datastore.SaveStruct(c)
}

var _ datastore.PropertyLoadSaver = &StrategyChange{}

// StrategyHistory tracks the history of StrategyChanges for all autorollers.
type StrategyHistory interface {
	// Add inserts a new StrategyChange with the given batch size (0 = unlimited).
	Add(ctx context.Context, batchSize int, user, message string) error
	// CurrentStrategy returns the current strategy, which is the most recently added
	// StrategyChange.
	CurrentStrategy() *StrategyChange
	// GetHistory returns a slice of the most recent StrategyChanges, most recent first.
	GetHistory(ctx context.Context, offset int) ([]*StrategyChange, int, error)
	// Update refreshes the strategy history from the datastore.
	Update(ctx context.Context) error
}

// DatastoreStrategyHistory is a struct used for storing and retrieving strategy change history.
type DatastoreStrategyHistory struct {
	current *StrategyChange
	mtx     sync.RWMutex
	roller  string
}

// NewDatastoreStrategyHistory returns a StrategyHistory instance.
func NewDatastoreStrategyHistory(ctx context.Context, roller string) (*DatastoreStrategyHistory, error) {
	sh := &DatastoreStrategyHistory{
		roller: roller,
	}
	if err := sh.Update(ctx); err != nil {
		return nil, fmt.Errorf("Failed to refresh history: %s", err)
	}
	return sh, nil
}

// Add inserts a new StrategyChange.
func (sh *DatastoreStrategyHistory) Add(ctx context.Context, batchSize int, user, message string) error {
	if batchSize < 0 {
		return fmt.Errorf("Invalid batch size %d; must be >= 0", batchSize)
	}
	strategyChange := &StrategyChange{
		Message:   message,
		Strategy:  legacyStrategyForBatchSize(batchSize),
		BatchSize: batchSize,
		Roller:    sh.roller,
		Time:      time.Now(),
		User:      user,
	}
	if err := sh.put(ctx, strategyChange); err != nil {
		return err
	}
	return sh.Update(ctx)
}

// put inserts the StrategyChange into the datastore.
func (sh *DatastoreStrategyHistory) put(ctx context.Context, s *StrategyChange) error {
	key := ds.NewKey(ds.KIND_AUTOROLL_STRATEGY)
	key.Parent = fakeAncestor()
	return sh.putKey(ctx, key, s)
}

// putKey writes the StrategyChange at the given datastore key.
func (sh *DatastoreStrategyHistory) putKey(ctx context.Context, key *datastore.Key, s *StrategyChange) error {
	_, err := ds.DS.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		_, err := tx.Put(key, s)
		return err
	})
	return err
}

// CurrentStrategy returns the current strategy, which is the most recently added
// StrategyChange.
func (sh *DatastoreStrategyHistory) CurrentStrategy() *StrategyChange {
	sh.mtx.RLock()
	defer sh.mtx.RUnlock()
	if sh.current != nil {
		return sh.current.Copy()
	}
	return nil
}

// GetHistory returns a slice of the most recent StrategyChanges, most recent first.
func (sh *DatastoreStrategyHistory) GetHistory(ctx context.Context, offset int) ([]*StrategyChange, int, error) {
	query := ds.NewQuery(ds.KIND_AUTOROLL_STRATEGY).Ancestor(fakeAncestor()).Filter("roller =", sh.roller).Order("-time").Limit(StrategyHistoryLength).Offset(offset)
	var history []*StrategyChange
	if _, err := ds.DS.GetAll(ctx, query, &history); err != nil {
		return nil, offset, skerr.Wrap(err)
	}
	for _, sc := range history {
		if sc.BatchSize == 0 && sc.Strategy != "" {
			sc.BatchSize = batchSizeForLegacyStrategy(sc.Strategy)
		}
	}
	nextOffset := offset + len(history)
	if len(history) < StrategyHistoryLength {
		nextOffset = 0
	}
	return history, nextOffset, nil
}

// Update refreshes the strategy history from the datastore.
func (sh *DatastoreStrategyHistory) Update(ctx context.Context) error {
	query := ds.NewQuery(ds.KIND_AUTOROLL_STRATEGY).Ancestor(fakeAncestor()).Filter("roller =", sh.roller).Order("-time").Limit(1)
	var history []*StrategyChange
	keys, err := ds.DS.GetAll(ctx, query, &history)
	if err != nil {
		return skerr.Wrap(err)
	}
	if len(history) > 0 {
		sc := history[0]
		// Backfill BatchSize on the latest legacy entry so removing Strategy in a
		// follow-up CL preserves the active batch size
		if sc.BatchSize == 0 && sc.Strategy != "" {
			if migrated := batchSizeForLegacyStrategy(sc.Strategy); migrated != 0 {
				sc.BatchSize = migrated
				if err := sh.putKey(ctx, keys[0], sc); err != nil {
					return skerr.Wrapf(err, "Failed to backfill BatchSize for roller %s", sh.roller)
				}
			}
		}
	}
	sh.mtx.Lock()
	defer sh.mtx.Unlock()
	if len(history) > 0 {
		sh.current = history[0]
	} else {
		sh.current = nil
	}
	return nil
}

var _ StrategyHistory = &DatastoreStrategyHistory{}
