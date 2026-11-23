// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sse

import (
	"sync"

	"github.com/hashicorp/golang-lru/simplelru"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_scheduler/go/types"
)

const (
	// Maximum number of out-of-window commits whose SearchTasks results are
	// cached on SSEServer. Each skia.git commit holds ~700-800 tasks (~0.5MB),
	// so 256 commits bounds worst-case cache memory to roughly ~128MB while
	// covering >7 default 35-commit pages.
	outOfWindowCommitsCacheMaxEntries = 256
)

type outOfWindowCommitKey struct {
	repoURL    string
	commitHash string
}

type outOfWindowCommitEntry struct {
	mtx   sync.Mutex
	tasks []*types.Task
	ready bool
}

// outOfWindowCommitsCache is a bounded LRU cache of SearchTasks results keyed
// by (repoURL, commitHash) for out-of-window commits. It uses the same
// two-level locking pattern as singleRequestCache (c.mtx for LRU membership,
// entry.mtx for running fetch) so concurrent callers for the same commit share
// one fetch and in-flight invalidations detach the placeholder entry without
// caching stale results.
type outOfWindowCommitsCache struct {
	mtx           sync.Mutex
	cache         *simplelru.LRU
	totalTasks    int
	commitsMetric metrics2.Int64Metric
	tasksMetric   metrics2.Int64Metric
}

func newOutOfWindowCommitsCache(maxEntries int) (*outOfWindowCommitsCache, error) {
	c := &outOfWindowCommitsCache{
		commitsMetric: metrics2.GetInt64Metric("status_sse_out_of_window_cache_commits"),
		tasksMetric:   metrics2.GetInt64Metric("status_sse_out_of_window_cache_tasks"),
	}
	cache, err := simplelru.NewLRU(maxEntries, func(_, v interface{}) {
		entry := v.(*outOfWindowCommitEntry)
		if entry.ready {
			c.totalTasks -= len(entry.tasks)
		}
	})
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	c.cache = cache
	return c, nil
}

func (c *outOfWindowCommitsCache) updateMetricsLocked() {
	c.commitsMetric.Update(int64(c.cache.Len()))
	c.tasksMetric.Update(int64(c.totalTasks))
}

func (c *outOfWindowCommitsCache) getOrCreateEntry(key outOfWindowCommitKey) *outOfWindowCommitEntry {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if val, ok := c.cache.Get(key); ok {
		return val.(*outOfWindowCommitEntry)
	}
	entry := &outOfWindowCommitEntry{}
	c.cache.Add(key, entry)
	c.updateMetricsLocked()
	return entry
}

// completeEntry populates entry while holding c.mtx (in addition to the
// caller's entry.mtx) so onEvict can safely read entry.ready and entry.tasks
// under c.mtx without a data race.
func (c *outOfWindowCommitsCache) completeEntry(key outOfWindowCommitKey, entry *outOfWindowCommitEntry, tasks []*types.Task) {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	entry.tasks = tasks
	entry.ready = true
	if val, ok := c.cache.Peek(key); ok && val.(*outOfWindowCommitEntry) == entry {
		c.totalTasks += len(tasks)
	}
	c.updateMetricsLocked()
}

func (c *outOfWindowCommitsCache) removeIfMatch(key outOfWindowCommitKey, entry *outOfWindowCommitEntry) {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	if val, ok := c.cache.Peek(key); ok && val.(*outOfWindowCommitEntry) == entry {
		c.cache.Remove(key)
		c.updateMetricsLocked()
	}
}

// GetOrFetch returns cached tasks for (repoURL, commitHash) if present.
// Otherwise it runs fetch under a per-entry lock and caches successful results
// unless the entry was invalidated while fetch was in flight.
func (c *outOfWindowCommitsCache) GetOrFetch(repoURL, commitHash string, fetch func() ([]*types.Task, error)) ([]*types.Task, error) {
	key := outOfWindowCommitKey{
		repoURL:    repoURL,
		commitHash: commitHash,
	}
	entry := c.getOrCreateEntry(key)

	entry.mtx.Lock()
	defer entry.mtx.Unlock()
	if entry.ready {
		return entry.tasks, nil
	}
	tasks, err := fetch()
	if err != nil {
		c.removeIfMatch(key, entry)
		return nil, err
	}
	c.completeEntry(key, entry, tasks)
	return tasks, nil
}

// InvalidateTasks removes any cached or in-flight commit entries referenced in
// a modified task's Commits blamelist.
func (c *outOfWindowCommitsCache) InvalidateTasks(tasks []*types.Task) {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	for _, t := range tasks {
		if t.IsTryJob() {
			continue
		}
		for _, hash := range t.Commits {
			c.cache.Remove(outOfWindowCommitKey{
				repoURL:    t.Repo,
				commitHash: hash,
			})
		}
	}
	c.updateMetricsLocked()
}
