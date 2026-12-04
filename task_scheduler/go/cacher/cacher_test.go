// Copyright 2020 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cacher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/cas/mocks"
	"go.skia.org/infra/go/cas/rbe"
	"go.skia.org/infra/go/deepequal/assertdeep"
	depot_tools_testutils "go.skia.org/infra/go/depot_tools/testutils"
	"go.skia.org/infra/go/gerrit"
	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/git/repograph"
	git_testutils "go.skia.org/infra/go/git/testutils"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/task_scheduler/go/specs"
	"go.skia.org/infra/task_scheduler/go/syncer"
	"go.skia.org/infra/task_scheduler/go/task_cfg_cache"
	tcc_testutils "go.skia.org/infra/task_scheduler/go/task_cfg_cache/testutils"
	"go.skia.org/infra/task_scheduler/go/types"
)

func setup(t *testing.T) (context.Context, *CacherImpl, task_cfg_cache.TaskCfgCache, *mocks.CAS, types.RepoState, *git_testutils.GitBuilder, func()) {
	ctx, gb, rev, _ := tcc_testutils.SetupTestRepo(t)
	ctx, cancel := context.WithCancel(ctx)

	rs := types.RepoState{
		Repo:     gb.RepoUrl(),
		Revision: rev,
	}

	wd, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	repos, err := repograph.NewLocalMap(ctx, []string{gb.RepoUrl()}, wd)
	require.NoError(t, err)
	depotTools := depot_tools_testutils.GetDepotTools(t, ctx)
	s, err := syncer.New(ctx, repos, depotTools, wd, 1, true)
	require.NoError(t, err)
	btProject, btInstance, btCleanup := tcc_testutils.SetupBigTable(t)
	tcc, err := task_cfg_cache.NewTaskCfgCache(ctx, repos, btProject, btInstance, nil)
	require.NoError(t, err)
	cas := &mocks.CAS{}
	g := &gerrit_mocks.GerritInterface{}
	c := New(s, tcc, cas, g)
	return ctx, c, tcc, cas, rs, gb, func() {
		testutils.RemoveAll(t, wd)
		gb.Cleanup()
		btCleanup()
		cancel()
	}
}

func TestGetOrCacheRepoState_AlreadySet(t *testing.T) {
	ctx, c, tcc, _, _, _, cleanup := setup(t)
	defer cleanup()

	// This RepoState can't be synced.
	rs := types.RepoState{
		Repo:     "fake/repo.git",
		Revision: "abc123",
	}

	// Verify that GetOrCacheRepoState returns an error when it needs to sync,
	// to ensure that we can trust the below result.
	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.Error(t, err)

	// Insert entries into the task config cache.
	expect := &specs.TasksCfg{
		Tasks: map[string]*specs.TaskSpec{
			"task": {},
		},
		Jobs: map[string]*specs.JobSpec{
			"job": {},
		},
	}
	require.NoError(t, tcc.Set(ctx, rs, expect, nil))

	// Retrieve the cached value. Ensure that there is no error, which implies
	// that we didn't attempt to sync.
	actual, err := c.GetOrCacheRepoState(ctx, rs)
	require.NoError(t, err)
	assertdeep.Equal(t, expect, actual)
}

func TestGetOrCacheRepoState_Unset_RBE(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	// Switch the config to use RBE-CAS.
	tasksCfg := tcc_testutils.TasksCfg2.Copy()
	tasksCfg.CasSpecs = map[string]*specs.CasSpec{
		"my-cas": {
			Root:     ".",
			Paths:    []string{"somefile.txt"},
			Excludes: []string{rbe.ExcludeGitDir},
		},
	}
	for _, task := range tasksCfg.Tasks {
		task.CasSpec = "my-cas"
	}
	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	commit := gb.CommitMsg(ctx, "use rbe-cas")
	rs.Revision = commit

	// Verify that the cache entry doesn't exist yet.
	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)

	// Run GetOrCacheRepoState to populate the cache.
	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"somefile.txt"}, []string{rbe.ExcludeGitDir}).Return("fake-digest", nil)
	_, err = c.GetOrCacheRepoState(ctx, rs)
	require.NoError(t, err)

	// Verify that the cache entry now exists.
	cached, cachedErr, err = tcc.Get(ctx, rs)
	require.NoError(t, err)
	require.Nil(t, cachedErr)
	require.NotNil(t, cached)
	require.Equal(t, "fake-digest", cached.CasSpecs["my-cas"].Digest)
}

func TestGetOrCacheRepoState_Unset_RBE_SharedCacheAndTimeout(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	tasksCfg := tcc_testutils.TasksCfg2.Copy()
	tasksCfg.CasSpecs = map[string]*specs.CasSpec{
		"cas-1": {
			Root:     ".",
			Paths:    []string{"somefile.txt"},
			Excludes: []string{rbe.ExcludeGitDir},
		},
		"cas-2": {
			Root:     ".",
			Paths:    []string{"somefile.txt", "infra"},
			Excludes: []string{rbe.ExcludeGitDir},
		},
	}
	for _, task := range tasksCfg.Tasks {
		task.CasSpec = "cas-1"
	}
	tasksCfg.Tasks[tcc_testutils.TestTaskName].CasSpec = "cas-2"
	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	rs.Revision = gb.CommitMsg(ctx, "use multiple rbe-cas specs")

	var mu sync.Mutex
	var capturedCtxs []context.Context
	captureCtx := func(args mock.Arguments) {
		mu.Lock()
		defer mu.Unlock()
		capturedCtxs = append(capturedCtxs, args.Get(0).(context.Context))
	}
	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"somefile.txt"}, []string{rbe.ExcludeGitDir}).Run(captureCtx).Return("digest-1", nil)
	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"somefile.txt", "infra"}, []string{rbe.ExcludeGitDir}).Run(captureCtx).Return("digest-2", nil)

	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.NoError(t, err)
	require.Len(t, capturedCtxs, 2)

	for _, uploadCtx := range capturedCtxs {
		_, hasDeadline := uploadCtx.Deadline()
		require.True(t, hasDeadline)
	}
	cache1 := rbe.FileMetadataCacheFromContext(capturedCtxs[0])
	cache2 := rbe.FileMetadataCacheFromContext(capturedCtxs[1])
	require.NotNil(t, cache1)
	require.Same(t, cache1, cache2)

	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.NoError(t, err)
	require.Nil(t, cachedErr)
	require.NotNil(t, cached)
	require.Equal(t, "digest-1", cached.CasSpecs["cas-1"].Digest)
	require.Equal(t, "digest-2", cached.CasSpecs["cas-2"].Digest)
}

func TestGetOrCacheRepoState_Unset_RBE_UploadTimeoutNotCached(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	tasksCfg := tcc_testutils.TasksCfg2.Copy()
	tasksCfg.CasSpecs = map[string]*specs.CasSpec{
		"my-cas": {
			Root:     ".",
			Paths:    []string{"somefile.txt"},
			Excludes: []string{rbe.ExcludeGitDir},
		},
	}
	for _, task := range tasksCfg.Tasks {
		task.CasSpec = "my-cas"
	}
	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	rs.Revision = gb.CommitMsg(ctx, "use rbe-cas")

	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"somefile.txt"}, []string{rbe.ExcludeGitDir}).Return("", context.DeadlineExceeded)
	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Transient upload timeouts must not be cached as permanent errors.
	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)
}

func TestGetOrCacheRepoState_Tryjob_Mergeable(t *testing.T) {
	ctx, c, tcc, _, rs, gb, cleanup := setup(t)
	defer cleanup()

	rs.Server = "fake-review.googlesource.com"
	rs.Issue = "12345"
	rs.Patchset = "1"
	gb.CreateFakeGerritCLGen(ctx, rs.Issue, rs.Patchset)

	// Verify that the cache entry doesn't exist yet.
	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)

	// Run GetOrCacheRepoState to populate the cache.
	c.gerrit.(*gerrit_mocks.GerritInterface).On("GetMergeable", testutils.AnyContext, int64(12345), "1").Return(&gerrit.MergeableInfo{
		Mergeable: true,
	}, nil)
	_, err = c.GetOrCacheRepoState(ctx, rs)
	require.NoError(t, err)

	// Verify that the cache entry now exists.
	cached, cachedErr, err = tcc.Get(ctx, rs)
	require.NoError(t, err)
	require.Nil(t, cachedErr)
	require.NotNil(t, cached)
}

func TestGetOrCacheRepoState_Tryjob_NotMergeable(t *testing.T) {
	ctx, c, tcc, _, rs, _, cleanup := setup(t)
	defer cleanup()

	rs.Server = "fake-review.googlesource.com"
	rs.Issue = "12345"
	rs.Patchset = "1"

	// Verify that the cache entry doesn't exist yet.
	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)

	// Run GetOrCacheRepoState to populate the cache.
	c.gerrit.(*gerrit_mocks.GerritInterface).On("GetMergeable", testutils.AnyContext, int64(12345), "1").Return(&gerrit.MergeableInfo{
		Mergeable: false,
	}, nil)
	_, err = c.GetOrCacheRepoState(ctx, rs)
	require.ErrorContains(t, err, "CL is not mergeable")

	// Verify that the cache entry does not exist.
	cached, cachedErr, err = tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)
}

func makeTasksCfgWithCasSpecs(numSpecs int) *specs.TasksCfg {
	cfg := &specs.TasksCfg{
		CasSpecs: make(map[string]*specs.CasSpec, numSpecs),
		Tasks:    make(map[string]*specs.TaskSpec, numSpecs),
		Jobs:     map[string]*specs.JobSpec{},
	}
	taskNames := make([]string, 0, numSpecs)
	for i := 0; i < numSpecs; i++ {
		specName := fmt.Sprintf("spec-%02d", i)
		taskName := fmt.Sprintf("task-%02d", i)
		cfg.CasSpecs[specName] = &specs.CasSpec{
			Root:     ".",
			Paths:    []string{specName + ".txt"},
			Excludes: []string{rbe.ExcludeGitDir},
		}
		cfg.Tasks[taskName] = &specs.TaskSpec{
			CasSpec:    specName,
			Dimensions: []string{"pool:Skia", "os:Ubuntu"},
		}
		taskNames = append(taskNames, taskName)
	}
	cfg.Jobs["job"] = &specs.JobSpec{
		Priority:  0.5,
		TaskSpecs: taskNames,
	}
	return cfg
}

func TestGetOrCacheRepoState_ParallelCasUploadsAndSkipsUnreferenced(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	const numUploadSpecs = maxConcurrentCasUploads + 2
	tasksCfg := makeTasksCfgWithCasSpecs(numUploadSpecs)

	// Reference spec-00 from a second task to verify it is only uploaded once.
	tasksCfg.Tasks["task-00-dup"] = &specs.TaskSpec{
		CasSpec:    "spec-00",
		Dimensions: []string{"pool:Skia", "os:Ubuntu"},
	}
	tasksCfg.Jobs["job"].TaskSpecs = append(tasksCfg.Jobs["job"].TaskSpecs, "task-00-dup")

	// Referenced spec with a pre-populated digest should not be re-uploaded.
	tasksCfg.CasSpecs["preset"] = &specs.CasSpec{
		Digest: rbe.EmptyDigest,
	}
	tasksCfg.Tasks["task-preset"] = &specs.TaskSpec{
		CasSpec:    "preset",
		Dimensions: []string{"pool:Skia", "os:Ubuntu"},
	}
	tasksCfg.Jobs["job"].TaskSpecs = append(tasksCfg.Jobs["job"].TaskSpecs, "task-preset")

	// Unreferenced spec with an empty digest should be skipped entirely.
	tasksCfg.CasSpecs["unused"] = &specs.CasSpec{
		Root:     ".",
		Paths:    []string{"unused.txt"},
		Excludes: []string{rbe.ExcludeGitDir},
	}

	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	rs.Revision = gb.CommitMsg(ctx, "parallel cas specs")

	barrier := make(chan struct{})
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var arrived atomic.Int32

	for i := 0; i < numUploadSpecs; i++ {
		specName := fmt.Sprintf("spec-%02d", i)
		expectedDigest := fmt.Sprintf("digest-%d", i)
		cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{specName + ".txt"}, []string{rbe.ExcludeGitDir}).
			Return(func(uploadCtx context.Context, _ string, _, _ []string) (string, error) {
				cur := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				if arrived.Add(1) == maxConcurrentCasUploads {
					close(barrier)
				}
				select {
				case <-barrier:
					return expectedDigest, nil
				case <-uploadCtx.Done():
					return "", uploadCtx.Err()
				case <-time.After(10 * time.Second):
					return "", errors.New("timed out waiting for concurrent CAS uploads")
				}
			}).Once()
	}

	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.NoError(t, err)
	require.Equal(t, int32(maxConcurrentCasUploads), maxInFlight.Load())
	cas.AssertExpectations(t)

	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.NoError(t, err)
	require.Nil(t, cachedErr)
	require.NotNil(t, cached)
	for i := 0; i < numUploadSpecs; i++ {
		specName := fmt.Sprintf("spec-%02d", i)
		require.Equal(t, fmt.Sprintf("digest-%d", i), cached.CasSpecs[specName].Digest)
	}
	require.Equal(t, rbe.EmptyDigest, cached.CasSpecs["preset"].Digest)
	require.Empty(t, cached.CasSpecs["unused"].Digest)
}

func TestGetOrCacheRepoState_CasUploadError_TransientAndCancel(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	const numUploadSpecs = maxConcurrentCasUploads + 2
	tasksCfg := makeTasksCfgWithCasSpecs(numUploadSpecs)
	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	rs.Revision = gb.CommitMsg(ctx, "failing cas spec")

	allStarted := make(chan struct{})
	var arrived atomic.Int32
	var canceledCount atomic.Int32

	// Specs are launched in sorted order, so the first maxConcurrentCasUploads
	// specs fill the worker limit. The remaining specs have no mock expectations
	// and must not be uploaded once spec-00 cancels the errgroup context.
	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"spec-00.txt"}, []string{rbe.ExcludeGitDir}).
		Return(func(uploadCtx context.Context, _ string, _, _ []string) (string, error) {
			if arrived.Add(1) == maxConcurrentCasUploads {
				close(allStarted)
			}
			select {
			case <-allStarted:
				return "", errors.New("transient boom")
			case <-uploadCtx.Done():
				return "", uploadCtx.Err()
			case <-time.After(10 * time.Second):
				return "", errors.New("timed out waiting for sibling uploads to start")
			}
		}).Once()

	for i := 1; i < maxConcurrentCasUploads; i++ {
		specName := fmt.Sprintf("spec-%02d", i)
		cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{specName + ".txt"}, []string{rbe.ExcludeGitDir}).
			Return(func(uploadCtx context.Context, _ string, _, _ []string) (string, error) {
				if arrived.Add(1) == maxConcurrentCasUploads {
					close(allStarted)
				}
				select {
				case <-uploadCtx.Done():
					canceledCount.Add(1)
					return "", uploadCtx.Err()
				case <-time.After(10 * time.Second):
					return "", errors.New("timed out waiting for context cancellation")
				}
			}).Once()
	}

	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.Error(t, err)
	require.False(t, IsCachedError(err))
	require.ErrorContains(t, err, `uploading CAS spec "spec-00"`)
	require.ErrorContains(t, err, "transient boom")
	require.Equal(t, int32(maxConcurrentCasUploads-1), canceledCount.Load())
	cas.AssertExpectations(t)

	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.EqualError(t, task_cfg_cache.ErrNoSuchEntry, err.Error())
	require.Nil(t, cachedErr)
	require.Nil(t, cached)
}

func TestGetOrCacheRepoState_CasUploadError_Permanent(t *testing.T) {
	ctx, c, tcc, cas, rs, gb, cleanup := setup(t)
	defer cleanup()

	tasksCfg := makeTasksCfgWithCasSpecs(1)
	gb.Add(ctx, "infra/bots/tasks.json", testutils.MarshalIndentJSON(t, tasksCfg))
	rs.Revision = gb.CommitMsg(ctx, "permanent cas upload error")

	cas.On("Upload", testutils.AnyContext, mock.AnythingOfType("string"), []string{"spec-00.txt"}, []string{rbe.ExcludeGitDir}).
		Return("", errors.New("stat missing: no such file or directory")).Once()

	_, err := c.GetOrCacheRepoState(ctx, rs)
	require.Error(t, err)
	require.True(t, IsCachedError(err))
	require.ErrorContains(t, err, `uploading CAS spec "spec-00"`)
	require.ErrorContains(t, err, "no such file or directory")
	cas.AssertExpectations(t)

	cached, cachedErr, err := tcc.Get(ctx, rs)
	require.NoError(t, err)
	require.Nil(t, cached)
	require.ErrorContains(t, cachedErr, `uploading CAS spec "spec-00"`)
}

func TestUploadCasSpecs_NoPartialMutationOnError(t *testing.T) {
	cas := &mocks.CAS{}
	c := &CacherImpl{rbeCas: cas}
	cfg := makeTasksCfgWithCasSpecs(2)

	spec0Done := make(chan struct{})
	cas.On("Upload", testutils.AnyContext, "/checkout", []string{"spec-00.txt"}, []string{rbe.ExcludeGitDir}).
		Return(func(_ context.Context, _ string, _, _ []string) (string, error) {
			close(spec0Done)
			return "digest-0", nil
		}).Once()
	cas.On("Upload", testutils.AnyContext, "/checkout", []string{"spec-01.txt"}, []string{rbe.ExcludeGitDir}).
		Return(func(_ context.Context, _ string, _, _ []string) (string, error) {
			<-spec0Done
			return "", errors.New("upload failed")
		}).Once()

	err := c.uploadCasSpecs(context.Background(), "/checkout", cfg)
	require.ErrorContains(t, err, `uploading CAS spec "spec-01"`)
	require.ErrorContains(t, err, "upload failed")
	require.Empty(t, cfg.CasSpecs["spec-00"].Digest)
	require.Empty(t, cfg.CasSpecs["spec-01"].Digest)
	cas.AssertExpectations(t)
}

func TestUploadCasSpecs_CanceledContext(t *testing.T) {
	cas := &mocks.CAS{}
	c := &CacherImpl{rbeCas: cas}
	cfg := makeTasksCfgWithCasSpecs(1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := c.uploadCasSpecs(ctx, "/checkout", cfg)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, `uploading CAS spec "spec-00"`)
	require.Empty(t, cfg.CasSpecs["spec-00"].Digest)
	cas.AssertExpectations(t)
}
