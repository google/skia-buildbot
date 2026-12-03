// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package sse

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/git/repograph"
	"go.skia.org/infra/go/vcsinfo"
	"go.skia.org/infra/status/go/rpc"
	"go.skia.org/infra/task_scheduler/go/db"
	cache_mocks "go.skia.org/infra/task_scheduler/go/db/cache/mocks"
	db_mocks "go.skia.org/infra/task_scheduler/go/mocks"
	"go.skia.org/infra/task_scheduler/go/types"
	window_mocks "go.skia.org/infra/task_scheduler/go/window/mocks"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type testContext struct {
	ctx        context.Context
	repo       *repograph.Graph
	mockDB     *db_mocks.RemoteDB
	mockCache  *cache_mocks.TaskCache
	mockWindow *window_mocks.Window
	server     *SSEServer
	memRepo    *repograph.MemCacheRepoImpl
	comments   []*types.RepoComments
}

func makeMemCommit(hash, author, subject string, timestamp time.Time, parents ...string) *vcsinfo.LongCommit {
	return &vcsinfo.LongCommit{
		ShortCommit: &vcsinfo.ShortCommit{
			Hash:    hash,
			Author:  author,
			Subject: subject,
		},
		Parents:   parents,
		Timestamp: timestamp,
	}
}

func setupTestServer(t *testing.T) *testContext {
	ctx := context.Background()

	c0 := "commit0"
	commits := map[string]*vcsinfo.LongCommit{
		c0: makeMemCommit(c0, "me@google.com", "file1", time.Now().Add(-10*time.Minute)),
	}
	branches := []*git.Branch{
		{
			Name: "main",
			Head: c0,
		},
	}

	ri := repograph.NewMemCacheRepoImpl(commits, branches)
	repo, err := repograph.NewWithRepoImpl(ctx, ri)
	require.NoError(t, err)

	mockDB := &db_mocks.RemoteDB{}
	ch := make(chan []*types.Task)
	mockDB.On("ModifiedTasksCh", mock.Anything).Return((<-chan []*types.Task)(ch))

	tc := &testContext{
		ctx:        ctx,
		repo:       repo,
		mockDB:     mockDB,
		mockCache:  nil, // set below
		mockWindow: nil, // set below
		memRepo:    ri,
		comments:   []*types.RepoComments{},
	}

	mockDB.On("GetCommentsForRepos", mock.Anything, mock.Anything, mock.Anything).Return(func(ctx context.Context, repos []string, from time.Time) ([]*types.RepoComments, error) {
		return tc.comments, nil
	})

	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}
	mockWindow.On("EarliestStart").Return(time.Time{})

	tc.mockCache = mockCache
	tc.mockWindow = mockWindow

	cfg := Config{
		Repos:    repograph.Map{"https://repo.git": repo},
		TaskDb:   mockDB,
		TCache:   mockCache,
		Window:   mockWindow,
		RepoUrls: []string{"https://repo.git"},
		GetRepoTwirp: func(name string) (string, string, error) {
			if name == "unknown" {
				return "", "", fmt.Errorf("unknown repo")
			}
			return "", "https://repo.git", nil
		},
		RepoUrlToName:        func(url string) string { return "foo" },
		DefaultCommitsToLoad: 10,
		MaxCommitsToLoad:     100,
	}

	s, err := New(ctx, cfg)
	require.NoError(t, err)
	tc.server = s

	return tc
}

func TestQueryCommitsAndReachability(t *testing.T) {
	ctx := context.Background()

	// Create commit tree in memory:
	// c0 -> c1 -> c2 [main]
	//         \
	//          -> f1 -> f2 [feature]
	c0 := "c0"
	c1 := "c1"
	c2 := "c2"
	f1 := "f1"
	f2 := "f2"

	t0 := time.Now().Add(-10 * time.Minute)
	t1 := time.Now().Add(-8 * time.Minute)
	t2 := time.Now().Add(-6 * time.Minute)
	t3 := time.Now().Add(-4 * time.Minute)
	t4 := time.Now().Add(-2 * time.Minute)

	commits := map[string]*vcsinfo.LongCommit{
		c0: makeMemCommit(c0, "me@google.com", "c0", t0),
		c1: makeMemCommit(c1, "me@google.com", "c1", t1, c0),
		c2: makeMemCommit(c2, "me@google.com", "c2", t2, c1),
		f1: makeMemCommit(f1, "me@google.com", "f1", t3, c1),
		f2: makeMemCommit(f2, "me@google.com", "f2", t4, f1),
	}

	branches := []*git.Branch{
		{Name: "main", Head: c2},
		{Name: "feature", Head: f2},
	}

	ri := repograph.NewMemCacheRepoImpl(commits, branches)
	repo, err := repograph.NewWithRepoImpl(ctx, ri)
	require.NoError(t, err)

	repos := repograph.Map{
		"https://repo.git": repo,
	}

	mockDB := &db_mocks.RemoteDB{}
	ch := make(chan []*types.Task)
	mockDB.On("ModifiedTasksCh", mock.Anything).Return((<-chan []*types.Task)(ch))
	mockDB.On("GetCommentsForRepos", mock.Anything, mock.Anything, mock.Anything).Return([]*types.RepoComments{}, nil)

	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}
	mockWindow.On("EarliestStart").Return(time.Time{})

	cfg := Config{
		Repos:                repos,
		TaskDb:               mockDB,
		TCache:               mockCache,
		Window:               mockWindow,
		RepoUrls:             []string{"https://repo.git"},
		GetRepoTwirp:         func(name string) (string, string, error) { return "", "https://repo.git", nil },
		RepoUrlToName:        func(url string) string { return "foo" },
		DefaultCommitsToLoad: 10,
		MaxCommitsToLoad:     100,
	}
	s, err := New(ctx, cfg)
	require.NoError(t, err)

	// No regex or cursor.
	t.Run("defaults", func(t *testing.T) {
		resCommits, branchHeads, err := s.queryCommits(repo, nil, "", 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 5)
		require.Equal(t, f2, resCommits[0].Hash)
		require.Equal(t, f1, resCommits[1].Hash)
		require.Equal(t, c2, resCommits[2].Hash)
		require.Equal(t, c1, resCommits[3].Hash)
		require.Equal(t, c0, resCommits[4].Hash)
		require.Equal(t, []*git.Branch{
			{
				Name: "feature",
				Head: f2,
			},
			{
				Name: "main",
				Head: c2,
			},
		}, branchHeads)
	})

	// Regex matches "main" branch.
	t.Run("branch regex: main", func(t *testing.T) {
		mainRegex := regexp.MustCompile("main")
		resCommits, branchHeads, err := s.queryCommits(repo, mainRegex, "", 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 3)
		require.Equal(t, c2, resCommits[0].Hash)
		require.Equal(t, c1, resCommits[1].Hash)
		require.Equal(t, c0, resCommits[2].Hash)
		require.Equal(t, []*git.Branch{
			{
				Name: "main",
				Head: c2,
			},
		}, branchHeads)
	})

	// Regex matches "feature" branch.
	t.Run("branch regex: feature", func(t *testing.T) {
		featRegex := regexp.MustCompile("feature")
		resCommits, branchHeads, err := s.queryCommits(repo, featRegex, "", 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 4)
		require.Equal(t, f2, resCommits[0].Hash)
		require.Equal(t, f1, resCommits[1].Hash)
		require.Equal(t, c1, resCommits[2].Hash)
		require.Equal(t, c0, resCommits[3].Hash)
		require.Equal(t, []*git.Branch{
			{
				Name: "feature",
				Head: f2,
			},
		}, branchHeads)
	})

	// Regex matches both branches.
	t.Run("branch regex: both", func(t *testing.T) {
		allRegex := regexp.MustCompile("(main|feature)")
		resCommits, branchHeads, err := s.queryCommits(repo, allRegex, "", 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 5)
		// Order should be strictly reverse chronological: f2, f1, c2, c1, c0
		require.Equal(t, f2, resCommits[0].Hash)
		require.Equal(t, f1, resCommits[1].Hash)
		require.Equal(t, c2, resCommits[2].Hash)
		require.Equal(t, c1, resCommits[3].Hash)
		require.Equal(t, c0, resCommits[4].Hash)
		require.ElementsMatch(t, []*git.Branch{
			{
				Name: "main",
				Head: c2,
			},
			{
				Name: "feature",
				Head: f2,
			},
		}, branchHeads)
	})

	// Regex doesn't match either branch.
	t.Run("branch regex: no match", func(t *testing.T) {
		noneRegex := regexp.MustCompile("totallybogus")
		resCommits, branchHeads, err := s.queryCommits(repo, noneRegex, "", 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 0)
		require.ElementsMatch(t, []*git.Branch{}, branchHeads)
	})

	// Query with cursor commit c2.
	// We want all commits older than c2 (which has time -6 mins).
	// Commits: f2 (-2 mins, skip), f1 (-4 mins, skip), c2 (-6 mins, skip/cursor), c1 (-8 mins, keep), c0 (-10 mins, keep).
	t.Run("cursor commit", func(t *testing.T) {
		resCommits, branchHeads, err := s.queryCommits(repo, nil, c2, 10)
		require.NoError(t, err)
		require.Len(t, resCommits, 2)
		require.Equal(t, c1, resCommits[0].Hash)
		require.Equal(t, c0, resCommits[1].Hash)
		require.ElementsMatch(t, []*git.Branch{
			{
				Name: "main",
				Head: c2,
			},
			{
				Name: "feature",
				Head: f2,
			},
		}, branchHeads)
	})
}

func TestBroadcastTasks_Cleanup(t *testing.T) {
	tc := setupTestServer(t)

	// Create mock client
	clientCtx, clientCancel := context.WithCancel(tc.ctx)
	defer clientCancel()

	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufWriter,
		ctx:                clientCtx,
		branchRegex:        nil,
		repoURL:            "https://repo.git",
		wantsNewCommits:    false,
		limit:              10,
		displayedCommits:   []*rpc.LongCommit{{Hash: "commit1", IsAncestorOf: []string{"main"}}},
		taskFilter:         taskFilter_All,
		activeTaskSpecs:    map[string]bool{},
	}

	tc.server.register(client)
	require.Len(t, tc.server.clients, 1)

	// Simulate unregister by cancelling the client's context
	clientCancel()
	tc.mockCache.On("AddTasks", mock.Anything).Once()
	// Run broadcastTasks with a dummy task, which will clean up the unregistered client
	tc.server.broadcastTasks([]*types.Task{{Id: "dummy-task"}})
	require.Len(t, tc.server.clients, 0)
}

func TestHandler_Validation(t *testing.T) {
	tc := setupTestServer(t)

	t.Run("unknown repo", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/sse?repo=unknown", nil)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("invalid branch regex", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/sse?branch=[(", nil)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("invalid limit", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/sse?n=not-a-number", nil)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("invalid taskFilter", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/sse?taskFilter=bbad", nil)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("invalid taskSearch", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/sse?taskFilter=search&taskSearch=[[[[", nil)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestHandler_ClientLifecycle(t *testing.T) {
	tc := setupTestServer(t)
	c0 := "commit0"

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockWindow.On("EarliestStart").Return(time.Time{})
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	clientCtx, clientCancel := context.WithCancel(tc.ctx)
	r := httptest.NewRequest("GET", "/sse", nil).WithContext(clientCtx)
	w := httptest.NewRecorder()

	// Run Handler in a goroutine since it blocks on <-ctx.Done()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tc.server.Handler(w, r)
	}()

	// Wait briefly for Handler to write headers, register client, and block
	time.Sleep(100 * time.Millisecond)

	tc.server.mtx.Lock()
	numClients := len(tc.server.clients)
	tc.server.mtx.Unlock()
	require.Equal(t, 1, numClients)

	// Cancel client context to simulate client disconnecting
	clientCancel()
	wg.Wait()

	tc.server.mtx.Lock()
	numClients = len(tc.server.clients)
	tc.server.mtx.Unlock()
	require.Equal(t, 0, numClients)

	// Check response headers
	require.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	require.Equal(t, "no-cache", w.Header().Get("Cache-Control"))
	require.Equal(t, "keep-alive", w.Header().Get("Connection"))
	require.Equal(t, "gzip", w.Header().Get("Content-Encoding"))

	// Ensure we sent initial page of commits
	gzipReader, err := gzip.NewReader(w.Body)
	require.NoError(t, err)
	defer gzipReader.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, gzipReader)
	require.NoError(t, err)
	require.Contains(t, buf.String(), c0)
}

func TestCheckForNewCommits_BroadcastsToSubscribers(t *testing.T) {
	tc := setupTestServer(t)

	c0 := "commit0"

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	// Now register a client stream that wants new commits
	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufWriter,
		ctx:                tc.ctx,
		branchRegex:        nil,
		repoURL:            "https://repo.git",
		wantsNewCommits:    true,
		limit:              10,
		displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
		taskFilter:         taskFilter_All,
		activeTaskSpecs:    map[string]bool{},
		ch:                 make(chan clientEvent),
	}
	tc.server.register(client)
	go client.run()

	// Let's make two new commits in the in-memory repository
	c1 := "commit1"
	c2 := "commit2"
	tc.memRepo.Commits[c1] = makeMemCommit(c1, "me@google.com", "file1", time.Now().Add(-5*time.Minute), c0)
	tc.memRepo.Commits[c2] = makeMemCommit(c2, "me@google.com", "file2", time.Now().Add(-2*time.Minute), c1)
	tc.memRepo.BranchList = []*git.Branch{
		{
			Name: "main",
			Head: c2,
		},
	}

	// Run checkForNewCommits, which will update the repository map and get added commits under the hood
	tc.server.checkForNewCommits(tc.ctx)

	// Read and verify that c2 and c1 were broadcasted in newest-first order
	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Commits, 2)
	require.Equal(t, c2, resps[0].Update.Commits[0].Hash)
	require.Equal(t, c1, resps[0].Update.Commits[1].Hash)
	require.Len(t, client.displayedCommits, 3)
	require.Equal(t, c2, client.displayedCommits[0].Hash)
	require.Equal(t, c1, client.displayedCommits[1].Hash)
	require.Equal(t, c0, client.displayedCommits[2].Hash)
}

func TestSendUpdate_RemovesOldCommits(t *testing.T) {
	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	ctx := context.Background()

	mockDB := &db_mocks.RemoteDB{}
	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}

	mockWindow.On("TestCommitHash", mock.Anything, mock.Anything).Return(true, nil)
	mockCache.On("GetTasksForCommits", mock.Anything, mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	s := &SSEServer{
		cfg: Config{
			PodId:  "test-pod",
			TCache: mockCache,
			TaskDb: mockDB,
			Window: mockWindow,
		},
	}

	client := &clientStream{
		db:              s.cfg.TaskDb,
		tCache:          s.cfg.TCache,
		window:          s.cfg.Window,
		w:               bufWriter,
		ctx:             ctx,
		repoURL:         "https://repo.git",
		wantsNewCommits: true,
		limit:           3,
		displayedCommits: []*rpc.LongCommit{
			{Hash: "c3", IsAncestorOf: []string{"main"}},
			{Hash: "c2", IsAncestorOf: []string{"main"}},
			{Hash: "c1", IsAncestorOf: []string{"main"}},
		},
		taskFilter:      taskFilter_All,
		activeTaskSpecs: map[string]bool{},
	}

	// Add 2 new commits: "c5", "c4" (sorted newest first)
	err := client.SendUpdate([]*rpc.LongCommit{
		{Hash: "c5", IsAncestorOf: []string{"main"}},
		{Hash: "c4", IsAncestorOf: []string{"main"}},
	}, nil, "https://repo.git", nil, newSingleRequestCache(), nil, nil, nil)
	require.NoError(t, err)

	// Since limit is 3, c.displayedCommits should be exactly ["c5", "c4", "c3"]
	// and "c2", "c1" should have scrolled off (removed)
	require.Len(t, client.displayedCommits, 3)
	require.Equal(t, "c5", client.displayedCommits[0].Hash)
	require.Equal(t, "c4", client.displayedCommits[1].Hash)
	require.Equal(t, "c3", client.displayedCommits[2].Hash)
}

func TestSendUpdate_CombinesCachedAndUncachedTasks(t *testing.T) {
	tc := setupTestServer(t)

	c0 := "c0"
	c1 := "c1"

	// Let c0 be uncached (out of window), c1 be cached (in window)
	tc.mockWindow.On("TestCommitHash", "https://repo.git", c1).Return(true, nil)
	tc.mockWindow.On("TestCommitHash", "https://repo.git", c0).Return(false, nil)

	// Setup task for c1 (cached) via TaskCache
	cachedTasks := map[string]map[string]*types.Task{
		c1: {
			"cached-task-name": {
				Id:      "task-cached",
				Commits: []string{c1},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{
					Name: "cached-task-name",
					RepoState: types.RepoState{
						Repo:     "https://repo.git",
						Revision: c1,
					},
				},
			},
		},
	}
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", []string{c1}).Return(cachedTasks, nil)

	// Setup task for c0 (uncached) via DB SearchTasks
	tc.mockDB.On("SearchTasks", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		params := args.Get(1).(*db.TaskSearchParams)
		require.Equal(t, "https://repo.git", *params.Repo)
		require.Equal(t, c0, *params.BlamelistContains)
	}).Return([]*types.Task{
		{
			Id:      "task-uncached",
			Commits: []string{c0},
			Status:  types.TASK_STATUS_FAILURE,
			TaskKey: types.TaskKey{
				Name: "uncached-task-name",
				RepoState: types.RepoState{
					Repo:     "https://repo.git",
					Revision: c0,
				},
			},
		},
	}, "", nil)

	rpcCommits := []*rpc.LongCommit{
		{Hash: c1, Timestamp: timestamppb.New(time.Now().Add(-8 * time.Minute)), IsAncestorOf: []string{"main"}},
		{Hash: c0, Timestamp: timestamppb.New(time.Now().Add(-10 * time.Minute)), IsAncestorOf: []string{"main"}},
	}
	branchHeads := []*git.Branch{{Name: "main", Head: c1}}

	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufWriter,
		ctx:                tc.ctx,
		repoURL:            "https://repo.git",
		limit:              10,
		wantsNewCommits:    true,
		taskFilter:         taskFilter_All,
		activeTaskSpecs:    map[string]bool{},
	}

	err := client.SendUpdate(rpcCommits, branchHeads, "https://repo.git", nil, newSingleRequestCache(), nil, nil, nil)
	require.NoError(t, err)

	output := buf.String()
	require.True(t, strings.HasPrefix(output, "data: "))
	jsonData := strings.TrimSuffix(strings.TrimPrefix(output, "data: "), "\n\n")

	var resp rpc.GetIncrementalCommitsResponse
	err = protojson.Unmarshal([]byte(jsonData), &resp)
	require.NoError(t, err)

	// Verify tasks are correctly retrieved and combined
	require.Len(t, resp.Update.Tasks, 2)
	taskMap := make(map[string]*rpc.Task)
	for _, t := range resp.Update.Tasks {
		taskMap[t.Id] = t
	}

	require.Contains(t, taskMap, "task-cached")
	require.Equal(t, "cached-task-name", taskMap["task-cached"].Name)
	require.Equal(t, string(types.TASK_STATUS_SUCCESS), taskMap["task-cached"].Status)

	require.Contains(t, taskMap, "task-uncached")
	require.Equal(t, "uncached-task-name", taskMap["task-uncached"].Name)
	require.Equal(t, string(types.TASK_STATUS_FAILURE), taskMap["task-uncached"].Status)
}

func TestHandler_Cursor(t *testing.T) {
	tc := setupTestServer(t)
	c0 := "commit0"
	c1 := "commit1"

	tc.memRepo.Commits[c1] = makeMemCommit(c1, "me@google.com", "c1", time.Now().Add(-5*time.Minute), c0)
	tc.memRepo.BranchList = []*git.Branch{
		{
			Name: "main",
			Head: c1,
		},
	}
	err := tc.repo.Update(tc.ctx)
	require.NoError(t, err)

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockWindow.On("EarliestStart").Return(time.Time{})
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	// Create a context that is pre-cancelled. This prevents the Handler from blocking on <-ctx.Done()
	clientCtx, clientCancel := context.WithCancel(tc.ctx)
	clientCancel()

	// Connect to Handler with a cursor = c1. The initial commits payload must contain c0 (the older commit).
	r := httptest.NewRequest("GET", fmt.Sprintf("/sse?cursor=%s", c1), nil).WithContext(clientCtx)
	w := httptest.NewRecorder()

	// Call the Handler synchronously
	tc.server.Handler(w, r)

	// Ensure we got the initial commits response and it contains c0 (older than c1)
	gzipReader, err := gzip.NewReader(w.Body)
	require.NoError(t, err)
	defer gzipReader.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, gzipReader)
	require.NoError(t, err)

	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1, "Expected exactly 1 response representing the initial page of commits")
	require.Len(t, resps[0].Update.Commits, 1, "Expected exactly 1 commit in the update")
	require.Equal(t, c0, resps[0].Update.Commits[0].Hash)
}

func TestSendUpdate_OnlyTasksForDisplayedCommits(t *testing.T) {
	ctx := context.Background()

	c0 := "commit0"

	mockDB := &db_mocks.RemoteDB{}
	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}

	mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{
		c0: {
			"matching-task": {
				Id:     "task-matching",
				Status: types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{
					Name: "matching-task",
					RepoState: types.RepoState{
						Repo:     "https://repo.git",
						Revision: c0,
					},
				},
			},
		},
	}, nil)

	// Setup client stream
	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:               mockDB,
		tCache:           mockCache,
		window:           mockWindow,
		w:                bufWriter,
		ctx:              ctx,
		repoURL:          "https://repo.git",
		limit:            10,
		displayedCommits: []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
		taskFilter:       taskFilter_All,
		activeTaskSpecs:  map[string]bool{},
	}

	// Call SendUpdate. One matches client, one does not.
	tasks := []*types.Task{
		{
			Id:     "task-matching-commit",
			Status: types.TASK_STATUS_SUCCESS,
			TaskKey: types.TaskKey{
				Name: "matching-task",
				RepoState: types.RepoState{
					Repo:     "https://repo.git",
					Revision: c0,
				},
			},
		},
		{
			Id:     "task-not-matching-commit",
			Status: types.TASK_STATUS_FAILURE,
			TaskKey: types.TaskKey{
				Name: "non-matching-task",
				RepoState: types.RepoState{
					Repo:     "https://repo.git",
					Revision: "some-other-commit",
				},
			},
		},
	}

	err := client.SendUpdate(nil, nil, "https://repo.git", tasks, newSingleRequestCache(), nil, nil, nil)
	require.NoError(t, err)

	// Read output and verify it is valid JSON and contains only the matching task
	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)

	var taskIds []string
	for _, task := range resps[0].Update.Tasks {
		taskIds = append(taskIds, task.Id)
	}
	require.Contains(t, taskIds, "task-matching-commit")
	require.NotContains(t, taskIds, "task-not-matching-commit")
}

func TestSendUpdate_Filtering(t *testing.T) {
	tc := setupTestServer(t)

	c0 := "abcdef0"
	c1 := "abcdef1"

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockWindow.On("EarliestStart").Return(time.Time{})

	// Setup tasks for c1 and c0
	tasks := map[string]map[string]*types.Task{
		c1: {
			"task-success-only": {
				Id:      "t1",
				Commits: []string{c1},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "task-success-only", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c1}},
			},
			"task-interesting": {
				Id:      "t2",
				Commits: []string{c1},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "task-interesting", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c1}},
			},
		},
		c0: {
			"task-interesting": {
				Id:      "t3",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{Name: "task-interesting", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
			},
		},
	}
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(tasks, nil)

	cfg := Config{
		Repos:                repograph.Map{"https://repo.git": tc.repo},
		TaskDb:               tc.mockDB,
		TCache:               tc.mockCache,
		Window:               tc.mockWindow,
		RepoUrls:             []string{"https://repo.git"},
		GetRepoTwirp:         func(name string) (string, string, error) { return "", "https://repo.git", nil },
		RepoUrlToName:        func(url string) string { return "foo" },
		DefaultCommitsToLoad: 10,
		MaxCommitsToLoad:     100,
	}
	s, err := New(tc.ctx, cfg)
	require.NoError(t, err)

	rpcCommits := []*rpc.LongCommit{
		{Hash: c1, Timestamp: timestamppb.New(time.Now().Add(-8 * time.Minute)), IsAncestorOf: []string{"main"}},
		{Hash: c0, Timestamp: timestamppb.New(time.Now().Add(-10 * time.Minute)), IsAncestorOf: []string{"main"}},
	}
	branchHeads := []*git.Branch{{Name: "main", Head: c1}}

	getTasksForFilter := func(filter taskFilter, search string, commits []*rpc.LongCommit, ignoredCommits, ignoredTaskSpecs map[string]bool) []string {
		var buf bytes.Buffer
		bufWriter := bufio.NewWriter(&buf)
		var taskSearch *regexp.Regexp
		if search != "" {
			var err error
			taskSearch, err = regexp.Compile(search)
			require.NoError(t, err)
		}
		client := &clientStream{
			db:              s.cfg.TaskDb,
			tCache:          s.cfg.TCache,
			window:          s.cfg.Window,
			w:               bufWriter,
			ctx:             tc.ctx,
			repoURL:         "https://repo.git",
			limit:           10,
			wantsNewCommits: true,
			taskFilter:      filter,
			taskSearch:      taskSearch,
			activeTaskSpecs: map[string]bool{},
		}

		err := client.SendUpdate(commits, branchHeads, "https://repo.git", nil, newSingleRequestCache(), nil, ignoredCommits, ignoredTaskSpecs)
		require.NoError(t, err)

		output := buf.String()
		if !strings.HasPrefix(output, "data: ") {
			return nil
		}
		jsonData := strings.TrimSuffix(strings.TrimPrefix(output, "data: "), "\n\n")

		var resp rpc.GetIncrementalCommitsResponse
		err = protojson.Unmarshal([]byte(jsonData), &resp)
		require.NoError(t, err)

		var names []string
		for _, t := range resp.Update.Tasks {
			names = append(names, t.Name)
		}
		return names
	}

	t.Run("Interesting", func(t *testing.T) {
		taskNames := getTasksForFilter(taskFilter_Interesting, "", rpcCommits, nil, nil)
		// Only "task-interesting" should be kept (it has success on c1 and failure on c0)
		// "task-success-only" has only success.
		require.Contains(t, taskNames, "task-interesting")
		require.NotContains(t, taskNames, "task-success-only")
	})

	t.Run("Interesting_IgnoredCommit", func(t *testing.T) {
		taskNames := getTasksForFilter(taskFilter_Interesting, "", rpcCommits, map[string]bool{c0: true}, nil)
		require.Empty(t, taskNames)
	})

	t.Run("Interesting_IgnoredTaskSpec", func(t *testing.T) {
		taskNames := getTasksForFilter(taskFilter_Interesting, "", rpcCommits, nil, map[string]bool{"task-interesting": true})
		require.Empty(t, taskNames)
	})

	t.Run("Interesting_RevertedCommit", func(t *testing.T) {
		revertCommit := &rpc.LongCommit{
			Hash:         "abcdef2",
			Body:         "This reverts commit " + c0 + ".\n",
			Timestamp:    timestamppb.New(time.Now().Add(-5 * time.Minute)),
			IsAncestorOf: []string{"main"},
		}
		commitsWithRevert := append([]*rpc.LongCommit{revertCommit}, rpcCommits...)
		taskNames := getTasksForFilter(taskFilter_Interesting, "", commitsWithRevert, nil, nil)
		require.Empty(t, taskNames)
	})

	t.Run("Failures", func(t *testing.T) {
		taskNames := getTasksForFilter(taskFilter_Failures, "", rpcCommits, nil, nil)
		// Only "task-interesting" (with failure on c0) should be kept.
		require.Contains(t, taskNames, "task-interesting")
		require.NotContains(t, taskNames, "task-success-only")
	})

	t.Run("Search", func(t *testing.T) {
		taskNames := getTasksForFilter(taskFilter_Search, "success", rpcCommits, nil, nil)
		// Only "task-success-only" should be kept.
		require.Contains(t, taskNames, "task-success-only")
		require.NotContains(t, taskNames, "task-interesting")
	})
}

func TestSendUpdate_SendsAllTasksForNewlyVisibleTaskSpecs(t *testing.T) {
	ctx := context.Background()
	c0 := "commit0"

	mockDB := &db_mocks.RemoteDB{}
	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}

	mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	mockWindow.On("EarliestStart").Return(time.Time{})

	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:               mockDB,
		tCache:           mockCache,
		window:           mockWindow,
		w:                bufWriter,
		ctx:              ctx,
		branchRegex:      nil,
		repoURL:          "https://repo.git",
		wantsNewCommits:  false,
		limit:            10,
		displayedCommits: []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
		taskFilter:       taskFilter_Interesting, // Wants success and failure
		activeTaskSpecs:  map[string]bool{"task-dynamic": false},
	}

	// Set up mockCache to return a successful task + the failing task to represent "Interesting" status
	mockCache.On("GetTasksForCommits", "https://repo.git", []string{c0}).Return(map[string]map[string]*types.Task{
		c0: {
			"t-success": {
				Id:      "t-success",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "task-dynamic", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
			},
			"t-failure": {
				Id:      "t-failure",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{Name: "task-dynamic", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
			},
		},
	}, nil).Once()

	taskUpdate := &types.Task{
		Id:      "t-failure",
		Commits: []string{c0},
		Status:  types.TASK_STATUS_FAILURE,
		TaskKey: types.TaskKey{Name: "task-dynamic", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
	}

	err := client.SendUpdate(nil, nil, "https://repo.git", []*types.Task{taskUpdate}, newSingleRequestCache(), nil, nil, nil)
	require.NoError(t, err)

	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)

	// Verify that task-dynamic now appears in client's activeTaskSpecs.
	require.True(t, client.activeTaskSpecs["task-dynamic"])

	// Verify both "t-success" and "t-failure" were sent in the response.
	require.Len(t, resps[0].Update.Tasks, 2)
	taskIds := []string{resps[0].Update.Tasks[0].Id, resps[0].Update.Tasks[1].Id}
	require.Contains(t, taskIds, "t-success")
	require.Contains(t, taskIds, "t-failure")
}

func TestSendUpdate_HideTaskSpecs(t *testing.T) {
	ctx := context.Background()
	c0 := "commit0"

	mockDB := &db_mocks.RemoteDB{}
	mockCache := &cache_mocks.TaskCache{}
	mockWindow := &window_mocks.Window{}

	mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	mockWindow.On("EarliestStart").Return(time.Time{})

	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:               mockDB,
		tCache:           mockCache,
		window:           mockWindow,
		w:                bufWriter,
		ctx:              ctx,
		branchRegex:      nil,
		repoURL:          "https://repo.git",
		wantsNewCommits:  false,
		limit:            10,
		displayedCommits: []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
		taskFilter:       taskFilter_Interesting,
		activeTaskSpecs:  map[string]bool{"task-dynamic": true},
	}

	// Set up mockCache to return only a successful task (meaning it is no
	// longer Interesting since no failure exists).
	mockCache.On("GetTasksForCommits", "https://repo.git", []string{c0}).Return(map[string]map[string]*types.Task{
		c0: {
			"task-dynamic": {
				Id:      "t-success",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "task-dynamic", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
			},
		},
	}, nil).Once()

	taskUpdate := &types.Task{
		Id:      "t-success",
		Commits: []string{c0},
		Status:  types.TASK_STATUS_SUCCESS,
		TaskKey: types.TaskKey{Name: "task-dynamic", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
	}

	err := client.SendUpdate(nil, nil, "https://repo.git", []*types.Task{taskUpdate}, newSingleRequestCache(), nil, nil, nil)
	require.NoError(t, err)

	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)

	// Verify task-dynamic is no longer in client's activeTaskSpecs.
	require.False(t, client.activeTaskSpecs["task-dynamic"])

	// Verify hideTaskSpecs was sent containing "task-dynamic"
	require.Contains(t, resps[0].Update.HideTaskSpecs, "task-dynamic")
}

func TestSingleRequestCache(t *testing.T) {
	rc := newSingleRequestCache()

	commits1 := []*rpc.LongCommit{{Hash: "c1"}}
	commits2 := []*rpc.LongCommit{{Hash: "c2"}}

	calls1 := 0
	tasks1, _, err := rc.GetOrCache("repo", commits1, taskFilter_All, nil, func() ([]*rpc.Task, []string, error) {
		calls1++
		return []*rpc.Task{{Id: "t1"}}, nil, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls1)
	require.Len(t, tasks1, 1)
	require.Equal(t, "t1", tasks1[0].Id)

	calls2 := 0
	tasks2, _, err := rc.GetOrCache("repo", commits2, taskFilter_All, nil, func() ([]*rpc.Task, []string, error) {
		calls2++
		return []*rpc.Task{{Id: "t2"}}, nil, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls2, "Expected cache miss due to different displayed commits")
	require.Len(t, tasks2, 1)
	require.Equal(t, "t2", tasks2[0].Id)
}

func TestSingleRequestCache_Concurrent(t *testing.T) {
	rc := newSingleRequestCache()
	commits := []*rpc.LongCommit{{Hash: "c1"}}

	var wg sync.WaitGroup
	calls := 0
	numGoroutines := 10

	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := rc.GetOrCache("repo", commits, taskFilter_All, nil, func() ([]*rpc.Task, []string, error) {
				time.Sleep(10 * time.Millisecond) // Simulate DB query latency
				calls++
				return []*rpc.Task{{Id: "t1"}}, nil, nil
			})
			require.NoError(t, err)
		}()
	}

	wg.Wait()
	require.Equal(t, 1, calls, "Expected generator to be called exactly once")
}

func TestCheckForNewComments_BroadcastsToSubscribers(t *testing.T) {
	tc := setupTestServer(t)

	c0 := "commit0"

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	// Now register a client stream that wants updates
	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufWriter,
		ctx:                tc.ctx,
		branchRegex:        nil,
		repoURL:            "https://repo.git",
		wantsNewCommits:    true,
		limit:              10,
		displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
		taskFilter:         taskFilter_All,
		activeTaskSpecs:    map[string]bool{},
		ch:                 make(chan clientEvent),
	}
	tc.server.register(client)
	go client.run()

	// Set the comments to be returned by the mocked GetCommentsForRepos
	tc.comments = []*types.RepoComments{
		{
			Repo: "https://repo.git",
			CommitComments: map[string][]*types.CommitComment{
				c0: {
					{
						Repo:          "https://repo.git",
						Revision:      c0,
						Timestamp:     time.Now().UTC(),
						User:          "test-user@google.com",
						IgnoreFailure: true,
						Message:       "This is a test comment",
					},
				},
			},
		},
	}

	// Run checkForNewComments
	tc.server.checkForNewComments(tc.ctx)

	// Read and verify if the comment was broadcasted
	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Comments, 1)
	require.Equal(t, "This is a test comment", resps[0].Update.Comments[0].Message)
}

func TestCheckForNewComments_CreateUpdateDelete(t *testing.T) {
	tc := setupTestServer(t)

	c0 := "commit0"
	c1 := "commit1"

	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Return(true, nil)
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{
		c1: {
			"task-interesting": {
				Id:      "t-success",
				Commits: []string{c1},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "task-interesting", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c1}},
			},
		},
		c0: {
			"task-interesting": {
				Id:      "t-failure",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{Name: "task-interesting", RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0}},
			},
		},
	}, nil)

	// Register a client stream.
	var buf bytes.Buffer
	bufWriter := bufio.NewWriter(&buf)
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufWriter,
		ctx:                tc.ctx,
		branchRegex:        nil,
		repoURL:            "https://repo.git",
		wantsNewCommits:    true,
		limit:              10,
		displayedCommits: []*rpc.LongCommit{
			{Hash: c1, IsAncestorOf: []string{"main"}},
			{Hash: c0, IsAncestorOf: []string{"main"}},
		},
		taskFilter:      taskFilter_Interesting,
		activeTaskSpecs: map[string]bool{"task-interesting": true},
		ch:              make(chan clientEvent),
	}
	tc.server.register(client)
	go client.run()

	// Create a comment with IgnoreFailure: false.
	comment1 := &types.CommitComment{
		Repo:          "https://repo.git",
		Revision:      c0,
		Timestamp:     time.Now().UTC().Truncate(time.Second),
		User:          "test-user@google.com",
		IgnoreFailure: false,
		Message:       "First comment",
	}
	tc.comments = []*types.RepoComments{
		{
			Repo: "https://repo.git",
			CommitComments: map[string][]*types.CommitComment{
				c0: {comment1},
			},
		},
	}

	tc.server.checkForNewComments(tc.ctx)

	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Comments, 1)
	require.Equal(t, comment1.Id(), resps[0].Update.Comments[0].Id)
	require.Equal(t, "First comment", resps[0].Update.Comments[0].Message)
	require.False(t, resps[0].Update.Comments[0].IgnoreFailure)
	require.False(t, resps[0].Update.Comments[0].Deleted)
	require.Empty(t, resps[0].Update.HideTaskSpecs)
	require.True(t, client.activeTaskSpecs["task-interesting"])
	buf.Reset()

	// Update the comment to IgnoreFailure: true, hiding "task-interesting".
	comment1Modified := &types.CommitComment{
		Repo:          comment1.Repo,
		Revision:      comment1.Revision,
		Timestamp:     comment1.Timestamp,
		User:          comment1.User,
		IgnoreFailure: true,
		Message:       "First comment - modified",
	}
	tc.comments = []*types.RepoComments{
		{
			Repo: "https://repo.git",
			CommitComments: map[string][]*types.CommitComment{
				c0: {comment1Modified},
			},
		},
	}

	tc.server.checkForNewComments(tc.ctx)

	resps = readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Comments, 1)
	require.Equal(t, comment1.Id(), resps[0].Update.Comments[0].Id)
	require.Equal(t, "First comment - modified", resps[0].Update.Comments[0].Message)
	require.True(t, resps[0].Update.Comments[0].IgnoreFailure)
	require.False(t, resps[0].Update.Comments[0].Deleted)
	require.Contains(t, resps[0].Update.HideTaskSpecs, "task-interesting")
	require.False(t, client.activeTaskSpecs["task-interesting"])
	buf.Reset()

	// Delete the comment, making "task-interesting" visible again.
	tc.comments = []*types.RepoComments{
		{
			Repo: "https://repo.git",
		},
	}

	tc.server.checkForNewComments(tc.ctx)

	resps = readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Comments, 1)
	require.Equal(t, comment1.Id(), resps[0].Update.Comments[0].Id)
	require.True(t, resps[0].Update.Comments[0].Deleted)
	require.Len(t, resps[0].Update.Tasks, 2)
	require.True(t, client.activeTaskSpecs["task-interesting"])
}

func readSSEStream(t *testing.T, buf *bytes.Buffer) []*rpc.GetIncrementalCommitsResponse {
	output := buf.String()
	lines := strings.Split(output, "\n\n")

	var responses []*rpc.GetIncrementalCommitsResponse
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		jsonData := strings.TrimPrefix(line, "data: ")

		var resp rpc.GetIncrementalCommitsResponse
		err := protojson.Unmarshal([]byte(jsonData), &resp)
		require.NoError(t, err)

		responses = append(responses, &resp)
	}
	return responses
}

func TestConcurrentHandlerAndBroadcasts_NoDeadlock(t *testing.T) {
	// This test verifies concurrent broadcasting of updates and new client
	// connections does not deadlock.
	//   1. Client 1 connects via Handler, registers itself, and pauses inside
	//      its initial SendUpdate (at the first TestCommitHash call), before
	//      starting clientStream.run().
	//   2. checkForNewComments runs, fetches a new comment via
	//      GetCommentsForRepos, and broadcasts the update to registered
	//      clients. Because Client 1 is still in its initial SendUpdate, the
	//      broadcast blocks waiting for Client 1 to enter run().
	//   3. Client 2 connects via Handler while checkForNewComments is blocked
	//      waiting on Client 1. Because checkForNewComments releases s.mtx
	//      before broadcasting, Client 2 is not blocked from acquiring s.mtx,
	//      reaches its own initial SendUpdate (the second TestCommitHash call),
	//      and unblocks Client 1.
	// If checkForNewComments held a lock across broadcasting, Client 2 would
	// block on that lock before reaching TestCommitHash, and Client 1 and
	// checkForNewComments would never unblock.
	tc := setupTestServer(t)
	c0 := "commit0"

	client1Sending := make(chan struct{})
	releaseClient1 := make(chan struct{})
	waitForGetComments := make(chan struct{})

	var callMtx sync.Mutex
	var callCount int
	tc.mockWindow.On("TestCommitHash", "https://repo.git", mock.Anything).Run(func(args mock.Arguments) {
		callMtx.Lock()
		callCount++
		n := callCount
		callMtx.Unlock()
		switch n {
		case 1:
			// Client 1 is registered and inside its initial SendUpdate.
			close(client1Sending)
			<-releaseClient1
		case 2:
			// Client 2 reached its initial SendUpdate, proving it was not
			// blocked by checkForNewComments.
			close(releaseClient1)
		}
	}).Return(true, nil)
	tc.mockCache.On("GetTasksForCommits", "https://repo.git", mock.Anything).Return(map[string]map[string]*types.Task{}, nil)

	ctx, cancel := context.WithCancel(tc.ctx)
	defer cancel()

	tc.mockDB.ExpectedCalls = nil
	tc.mockDB.On("GetCommentsForRepos", mock.Anything, mock.Anything, mock.Anything).Return(func(_ context.Context, repos []string, from time.Time) ([]*types.RepoComments, error) {
		close(waitForGetComments)
		return []*types.RepoComments{
			{
				Repo: "https://repo.git",
				CommitComments: map[string][]*types.CommitComment{
					c0: {
						{
							Repo:      "https://repo.git",
							Revision:  c0,
							Timestamp: time.Now().UTC(),
							User:      "test@google.com",
							Message:   "new-comment",
						},
					},
				},
			},
		}, nil
	})

	var wg sync.WaitGroup

	// 1. Start Client 1 and wait until it is inside its initial SendUpdate.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := httptest.NewRequest("GET", "/sse", nil).WithContext(ctx)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
	}()
	<-client1Sending

	// 2. Start checkForNewComments, which will try to broadcast to Client 1.
	wg.Add(1)
	go func() {
		defer wg.Done()
		tc.server.checkForNewComments(tc.ctx)
		cancel()
	}()
	<-waitForGetComments

	// 3. Start Client 2 while checkForNewComments is running/broadcasting.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := httptest.NewRequest("GET", "/sse", nil).WithContext(ctx)
		w := httptest.NewRecorder()
		tc.server.Handler(w, r)
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock detected between Handler and checkForNewComments")
	}
}

func TestSendUpdate_ShortCircuitCommitOnly(t *testing.T) {
	c0 := "commit0"
	c1 := "commit1"

	t.Run("wantsNewCommits is false", func(t *testing.T) {
		mockDB := &db_mocks.RemoteDB{}
		mockCache := &cache_mocks.TaskCache{}
		mockWindow := &window_mocks.Window{}

		oowCache, err := newOutOfWindowCommitsCache(10)
		require.NoError(t, err)

		var buf bytes.Buffer
		client := &clientStream{
			db:                 mockDB,
			tCache:             mockCache,
			window:             mockWindow,
			outOfWindowCommits: oowCache,
			w:                  bufio.NewWriter(&buf),
			ctx:                context.Background(),
			repoURL:            "https://repo.git",
			wantsNewCommits:    false,
			limit:              10,
			displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
			taskFilter:         taskFilter_All,
			activeTaskSpecs:    map[string]bool{},
		}

		err = client.SendUpdate(
			[]*rpc.LongCommit{{Hash: c1, IsAncestorOf: []string{"main"}}},
			[]*git.Branch{{Name: "main", Head: c1}},
			"https://repo.git",
			nil,
			newSingleRequestCache(),
			nil,
			nil,
			nil,
		)
		require.NoError(t, err)
		require.Empty(t, buf.String())
		require.Len(t, client.displayedCommits, 1)
		require.Equal(t, c0, client.displayedCommits[0].Hash)
		mockWindow.AssertNotCalled(t, "TestCommitHash", mock.Anything, mock.Anything)
		mockCache.AssertNotCalled(t, "GetTasksForCommits", mock.Anything, mock.Anything)
		mockDB.AssertNotCalled(t, "SearchTasks", mock.Anything, mock.Anything)
	})

	t.Run("no commits match branch filter", func(t *testing.T) {
		mockDB := &db_mocks.RemoteDB{}
		mockCache := &cache_mocks.TaskCache{}
		mockWindow := &window_mocks.Window{}

		oowCache, err := newOutOfWindowCommitsCache(10)
		require.NoError(t, err)

		var buf bytes.Buffer
		client := &clientStream{
			db:                 mockDB,
			tCache:             mockCache,
			window:             mockWindow,
			outOfWindowCommits: oowCache,
			w:                  bufio.NewWriter(&buf),
			ctx:                context.Background(),
			branchRegex:        regexp.MustCompile("^main$"),
			repoURL:            "https://repo.git",
			wantsNewCommits:    true,
			limit:              10,
			displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
			taskFilter:         taskFilter_All,
			activeTaskSpecs:    map[string]bool{},
		}

		err = client.SendUpdate(
			[]*rpc.LongCommit{{Hash: c1, IsAncestorOf: []string{"feature"}}},
			[]*git.Branch{{Name: "main", Head: c0}, {Name: "feature", Head: c1}},
			"https://repo.git",
			nil,
			newSingleRequestCache(),
			nil,
			nil,
			nil,
		)
		require.NoError(t, err)
		require.Empty(t, buf.String())
		require.Len(t, client.displayedCommits, 1)
		require.Equal(t, c0, client.displayedCommits[0].Hash)
		mockWindow.AssertNotCalled(t, "TestCommitHash", mock.Anything, mock.Anything)
		mockCache.AssertNotCalled(t, "GetTasksForCommits", mock.Anything, mock.Anything)
		mockDB.AssertNotCalled(t, "SearchTasks", mock.Anything, mock.Anything)
	})
}

func TestSendUpdate_ShortCircuitTaskOnly(t *testing.T) {
	c0 := "commit0"
	c1 := "commit1"
	c2 := "commit2"

	t.Run("irrelevant tasks do not query tasks or emit events", func(t *testing.T) {
		mockDB := &db_mocks.RemoteDB{}
		mockCache := &cache_mocks.TaskCache{}
		mockWindow := &window_mocks.Window{}

		oowCache, err := newOutOfWindowCommitsCache(10)
		require.NoError(t, err)

		var buf bytes.Buffer
		client := &clientStream{
			db:                 mockDB,
			tCache:             mockCache,
			window:             mockWindow,
			outOfWindowCommits: oowCache,
			w:                  bufio.NewWriter(&buf),
			ctx:                context.Background(),
			repoURL:            "https://repo.git",
			wantsNewCommits:    false,
			limit:              10,
			displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
			taskFilter:         taskFilter_Failures,
			activeTaskSpecs:    map[string]bool{},
		}

		irrelevantTasks := []*types.Task{
			{
				Id:      "t-other-commit",
				Commits: []string{c2, c1},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{
					Name: "spec-a",
					RepoState: types.RepoState{
						Repo:     "https://repo.git",
						Revision: c2,
					},
				},
			},
			{
				Id:      "t-other-repo",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{
					Name: "spec-b",
					RepoState: types.RepoState{
						Repo:     "https://other-repo.git",
						Revision: c0,
					},
				},
			},
		}

		err = client.SendUpdate(nil, nil, "https://repo.git", irrelevantTasks, newSingleRequestCache(), nil, nil, nil)
		require.NoError(t, err)
		require.Empty(t, buf.String())
		mockWindow.AssertNotCalled(t, "TestCommitHash", mock.Anything, mock.Anything)
		mockCache.AssertNotCalled(t, "GetTasksForCommits", mock.Anything, mock.Anything)
		mockDB.AssertNotCalled(t, "SearchTasks", mock.Anything, mock.Anything)
	})

	t.Run("task matching via blamelist Commits is not short-circuited", func(t *testing.T) {
		mockDB := &db_mocks.RemoteDB{}
		mockCache := &cache_mocks.TaskCache{}
		mockWindow := &window_mocks.Window{}

		blamelistTask := &types.Task{
			Id:      "t-blamelist",
			Commits: []string{c1, c0},
			Status:  types.TASK_STATUS_FAILURE,
			TaskKey: types.TaskKey{
				Name: "spec-a",
				RepoState: types.RepoState{
					Repo:     "https://repo.git",
					Revision: c1,
				},
			},
		}

		mockWindow.On("TestCommitHash", "https://repo.git", c0).Return(true, nil).Once()
		mockCache.On("GetTasksForCommits", "https://repo.git", []string{c0}).Return(map[string]map[string]*types.Task{
			c0: {"spec-a": blamelistTask},
		}, nil).Once()

		oowCache, err := newOutOfWindowCommitsCache(10)
		require.NoError(t, err)

		var buf bytes.Buffer
		client := &clientStream{
			db:                 mockDB,
			tCache:             mockCache,
			window:             mockWindow,
			outOfWindowCommits: oowCache,
			w:                  bufio.NewWriter(&buf),
			ctx:                context.Background(),
			repoURL:            "https://repo.git",
			wantsNewCommits:    false,
			limit:              10,
			displayedCommits:   []*rpc.LongCommit{{Hash: c0, IsAncestorOf: []string{"main"}}},
			taskFilter:         taskFilter_Failures,
			activeTaskSpecs:    map[string]bool{},
		}

		err = client.SendUpdate(nil, nil, "https://repo.git", []*types.Task{blamelistTask}, newSingleRequestCache(), nil, nil, nil)
		require.NoError(t, err)

		resps := readSSEStream(t, &buf)
		require.Len(t, resps, 1)
		require.Len(t, resps[0].Update.Tasks, 1)
		require.Equal(t, "t-blamelist", resps[0].Update.Tasks[0].Id)
		mockWindow.AssertExpectations(t)
		mockCache.AssertExpectations(t)
	})

	t.Run("scrolled-off commit short-circuits subsequent tasks", func(t *testing.T) {
		mockDB := &db_mocks.RemoteDB{}
		mockCache := &cache_mocks.TaskCache{}
		mockWindow := &window_mocks.Window{}

		mockWindow.On("TestCommitHash", "https://repo.git", c2).Return(true, nil).Once()
		mockWindow.On("TestCommitHash", "https://repo.git", c1).Return(true, nil).Once()
		mockCache.On("GetTasksForCommits", "https://repo.git", []string{c2, c1}).Return(map[string]map[string]*types.Task{}, nil).Once()

		oowCache, err := newOutOfWindowCommitsCache(10)
		require.NoError(t, err)

		var buf bytes.Buffer
		client := &clientStream{
			db:                 mockDB,
			tCache:             mockCache,
			window:             mockWindow,
			outOfWindowCommits: oowCache,
			w:                  bufio.NewWriter(&buf),
			ctx:                context.Background(),
			repoURL:            "https://repo.git",
			wantsNewCommits:    true,
			limit:              2,
			displayedCommits: []*rpc.LongCommit{
				{Hash: c1, IsAncestorOf: []string{"main"}},
				{Hash: c0, IsAncestorOf: []string{"main"}},
			},
			taskFilter:      taskFilter_All,
			activeTaskSpecs: map[string]bool{},
		}

		// Land c2, scrolling c0 off the page.
		err = client.SendUpdate(
			[]*rpc.LongCommit{{Hash: c2, IsAncestorOf: []string{"main"}}},
			[]*git.Branch{{Name: "main", Head: c2}},
			"https://repo.git",
			nil,
			newSingleRequestCache(),
			nil,
			nil,
			nil,
		)
		require.NoError(t, err)
		buf.Reset()

		// Now a task update for scrolled-off c0 must short-circuit with no additional queries.
		err = client.SendUpdate(nil, nil, "https://repo.git", []*types.Task{
			{
				Id:      "t-old",
				Commits: []string{c0},
				Status:  types.TASK_STATUS_FAILURE,
				TaskKey: types.TaskKey{
					Name:      "spec-a",
					RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0},
				},
			},
		}, newSingleRequestCache(), nil, nil, nil)
		require.NoError(t, err)
		require.Empty(t, buf.String())
		mockWindow.AssertExpectations(t)
		mockCache.AssertExpectations(t)
		mockDB.AssertNotCalled(t, "SearchTasks", mock.Anything, mock.Anything)
	})
}

func TestOutOfWindowCommitsCache_ReusedAcrossReconnectsAndComments(t *testing.T) {
	tc := setupTestServer(t)
	c0 := "commit0"
	c1 := "commit1"

	tc.memRepo.Commits[c1] = makeMemCommit(c1, "me@google.com", "c1", time.Now().Add(-5*time.Minute), c0)
	tc.memRepo.BranchList = []*git.Branch{{Name: "main", Head: c1}}
	require.NoError(t, tc.repo.Update(tc.ctx))

	// c0 is out-of-window, c1 is in-window.
	tc.mockWindow.On("TestCommitHash", "https://repo.git", c0).Return(false, nil)
	tc.mockWindow.On("TestCommitHash", "https://repo.git", c1).Return(true, nil)
	tc.mockCache.On("AddTasks", mock.Anything)

	outOfWindowTask := &types.Task{
		Id:      "t-oow",
		Commits: []string{c0},
		Status:  types.TASK_STATUS_FAILURE,
		TaskKey: types.TaskKey{
			Name:      "spec-oow",
			RepoState: types.RepoState{Repo: "https://repo.git", Revision: c0},
		},
	}
	// SearchTasks must be called only once across initial connect, broadcasts,
	// comment updates, and client reconnects.
	tc.mockDB.On("SearchTasks", mock.Anything, mock.MatchedBy(func(p *db.TaskSearchParams) bool {
		return p.Repo != nil && *p.Repo == "https://repo.git" && p.BlamelistContains != nil && *p.BlamelistContains == c0
	})).Return([]*types.Task{outOfWindowTask}, "", nil).Once()

	// 1. Connect a cursor client viewing out-of-window c0.
	clientCtx1, clientCancel1 := context.WithCancel(tc.ctx)
	r1 := httptest.NewRequest("GET", fmt.Sprintf("/sse?cursor=%s&taskFilter=Failures", c1), nil).WithContext(clientCtx1)
	w1 := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tc.server.Handler(w1, r1)
	}()

	// Wait until client 1 is registered and has sent its initial update.
	require.Eventually(t, func() bool {
		tc.server.mtx.Lock()
		defer tc.server.mtx.Unlock()
		return len(tc.server.clients) == 1
	}, 2*time.Second, 10*time.Millisecond)

	// 2. Broadcast an irrelevant task for in-window c1.
	tc.server.broadcastTasks([]*types.Task{
		{
			Id:      "t-head",
			Commits: []string{c1},
			Status:  types.TASK_STATUS_SUCCESS,
			TaskKey: types.TaskKey{
				Name:      "spec-head",
				RepoState: types.RepoState{Repo: "https://repo.git", Revision: c1},
			},
		},
	})

	// 3. Broadcast a new comment (which triggers SendUpdate on all clients,
	// hitting the out-of-window cache instead of Firestore).
	tc.comments = []*types.RepoComments{
		{
			Repo: "https://repo.git",
			CommitComments: map[string][]*types.CommitComment{
				c0: {
					{
						Repo:      "https://repo.git",
						Revision:  c0,
						Timestamp: time.Now().UTC(),
						User:      "user@google.com",
						Message:   "investigating",
					},
				},
			},
		},
	}
	tc.server.checkForNewComments(tc.ctx)

	clientCancel1()
	wg.Wait()

	// Verify client 1 received initial update + comment update (no empty event from irrelevant task).
	gz1, err := gzip.NewReader(w1.Body)
	require.NoError(t, err)
	defer gz1.Close()
	var buf1 bytes.Buffer
	_, err = io.Copy(&buf1, gz1)
	require.NoError(t, err)
	resps1 := readSSEStream(t, &buf1)
	require.Len(t, resps1, 2)
	require.Len(t, resps1[0].Update.Tasks, 1)
	require.Equal(t, "t-oow", resps1[0].Update.Tasks[0].Id)
	require.Len(t, resps1[1].Update.Comments, 1)

	// 4. Reconnect with the same cursor (simulating EventSource 600s reconnect).
	// Must reuse the cached out-of-window tasks with zero additional SearchTasks calls.
	clientCtx2, clientCancel2 := context.WithCancel(tc.ctx)
	clientCancel2()
	r2 := httptest.NewRequest("GET", fmt.Sprintf("/sse?cursor=%s&taskFilter=Failures", c1), nil).WithContext(clientCtx2)
	w2 := httptest.NewRecorder()
	tc.server.Handler(w2, r2)

	gz2, err := gzip.NewReader(w2.Body)
	require.NoError(t, err)
	defer gz2.Close()
	var buf2 bytes.Buffer
	_, err = io.Copy(&buf2, gz2)
	require.NoError(t, err)
	resps2 := readSSEStream(t, &buf2)
	require.Len(t, resps2, 1)
	require.Len(t, resps2[0].Update.Tasks, 1)
	require.Equal(t, "t-oow", resps2[0].Update.Tasks[0].Id)

	tc.mockDB.AssertExpectations(t)
}

func TestOutOfWindowCommitsCache_InvalidatedOnBroadcastTasks(t *testing.T) {
	tc := setupTestServer(t)
	c0 := "commit0"
	repoURL := "https://repo.git"
	now := time.Now().UTC()

	tc.mockWindow.On("TestCommitHash", repoURL, c0).Return(false, nil)
	tc.mockCache.On("AddTasks", mock.Anything)

	initialTask := &types.Task{
		Id:      "t1",
		Commits: []string{c0},
		Status:  types.TASK_STATUS_RUNNING,
		TaskKey: types.TaskKey{Name: "spec-a", RepoState: types.RepoState{Repo: repoURL, Revision: c0}},
	}
	updatedTask := initialTask.Copy()
	updatedTask.Status = types.TASK_STATUS_FAILURE

	tc.mockDB.On("SearchTasks", mock.Anything, mock.Anything).Return([]*types.Task{initialTask}, "", nil).Once()
	tc.mockDB.On("SearchTasks", mock.Anything, mock.Anything).Return([]*types.Task{updatedTask}, "", nil).Once()

	var buf bytes.Buffer
	client := &clientStream{
		db:                 tc.server.cfg.TaskDb,
		tCache:             tc.server.cfg.TCache,
		window:             tc.server.cfg.Window,
		outOfWindowCommits: tc.server.outOfWindowCommits,
		w:                  bufio.NewWriter(&buf),
		ctx:                tc.ctx,
		repoURL:            repoURL,
		wantsNewCommits:    false,
		limit:              10,
		displayedCommits:   []*rpc.LongCommit{{Hash: c0, Timestamp: timestamppb.New(now.Add(-time.Hour)), IsAncestorOf: []string{"main"}}},
		taskFilter:         taskFilter_Failures,
		activeTaskSpecs:    map[string]bool{},
		ch:                 make(chan clientEvent),
	}
	tc.server.register(client)
	go client.run()

	// Prime the cache via initial task query.
	tasks, err := getTasksForCommits(tc.ctx, tc.mockWindow, tc.mockCache, tc.mockDB, tc.server.outOfWindowCommits, repoURL, client.displayedCommits)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, types.TASK_STATUS_RUNNING, tasks[0].Status)

	// Broadcast updated status for t1; c0 is invalidated, re-fetched, and sent
	// to the Failures-filtered client.
	tc.server.broadcastTasks([]*types.Task{updatedTask})

	resps := readSSEStream(t, &buf)
	require.Len(t, resps, 1)
	require.Len(t, resps[0].Update.Tasks, 1)
	require.Equal(t, string(types.TASK_STATUS_FAILURE), resps[0].Update.Tasks[0].Status)

	// Subsequent lookup hits the re-cached FAILURE snapshot with no extra DB call.
	tasks, err = getTasksForCommits(tc.ctx, tc.mockWindow, tc.mockCache, tc.mockDB, tc.server.outOfWindowCommits, repoURL, client.displayedCommits)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, types.TASK_STATUS_FAILURE, tasks[0].Status)

	tc.mockDB.AssertExpectations(t)
}

func TestOutOfWindowCommitsCache_LRUEvictionAndErrors(t *testing.T) {
	repoURL := "https://repo.git"

	cache, err := newOutOfWindowCommitsCache(2)
	require.NoError(t, err)

	makeTask := func(id, hash string) []*types.Task {
		return []*types.Task{
			{
				Id:      id,
				Commits: []string{hash},
				Status:  types.TASK_STATUS_SUCCESS,
				TaskKey: types.TaskKey{Name: "spec", RepoState: types.RepoState{Repo: repoURL, Revision: hash}},
			},
		}
	}

	// Errors are not cached.
	_, err = cache.GetOrFetch(repoURL, "c0", func() ([]*types.Task, error) {
		return nil, errors.New("transient error")
	})
	require.Error(t, err)

	// Populate c0 (empty result is cached) and c1.
	fetches := map[string]int{}
	fetch := func(hash string, tasks []*types.Task) func() ([]*types.Task, error) {
		return func() ([]*types.Task, error) {
			fetches[hash]++
			return tasks, nil
		}
	}

	got, err := cache.GetOrFetch(repoURL, "c0", fetch("c0", nil))
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = cache.GetOrFetch(repoURL, "c0", fetch("c0", makeTask("unexpected", "c0")))
	require.NoError(t, err)
	require.Empty(t, got)
	require.Equal(t, 1, fetches["c0"])

	_, err = cache.GetOrFetch(repoURL, "c1", fetch("c1", makeTask("t1", "c1")))
	require.NoError(t, err)
	require.Equal(t, 1, fetches["c1"])

	// Touch c0 so c1 becomes the least recently used entry.
	_, err = cache.GetOrFetch(repoURL, "c0", fetch("c0", nil))
	require.NoError(t, err)

	// Inserting c2 evicts c1.
	_, err = cache.GetOrFetch(repoURL, "c2", fetch("c2", makeTask("t2", "c2")))
	require.NoError(t, err)

	// c0 and c2 are still cached; c1 must re-fetch.
	_, err = cache.GetOrFetch(repoURL, "c0", fetch("c0", nil))
	require.NoError(t, err)
	require.Equal(t, 1, fetches["c0"])
	_, err = cache.GetOrFetch(repoURL, "c2", fetch("c2", makeTask("t2", "c2")))
	require.NoError(t, err)
	require.Equal(t, 1, fetches["c2"])
	_, err = cache.GetOrFetch(repoURL, "c1", fetch("c1", makeTask("t1", "c1")))
	require.NoError(t, err)
	require.Equal(t, 2, fetches["c1"])

	// Tryjob tasks do not invalidate cached commits, while post-submit tasks do.
	cache.InvalidateTasks([]*types.Task{
		{
			Id:      "tryjob",
			Commits: []string{"c1"},
			TaskKey: types.TaskKey{
				Name:      "spec",
				RepoState: types.RepoState{Repo: repoURL, Revision: "c1", Patch: types.Patch{Issue: "123", Patchset: "1", Server: "https://gerrit"}},
			},
		},
	})
	_, err = cache.GetOrFetch(repoURL, "c1", fetch("c1", makeTask("t1", "c1")))
	require.NoError(t, err)
	require.Equal(t, 2, fetches["c1"])

	cache.InvalidateTasks(makeTask("t1-updated", "c1"))
	_, err = cache.GetOrFetch(repoURL, "c1", fetch("c1", makeTask("t1-updated", "c1")))
	require.NoError(t, err)
	require.Equal(t, 3, fetches["c1"])
}

func TestOutOfWindowCommitsCache_InFlightInvalidationDiscardsStaleResult(t *testing.T) {
	repoURL := "https://repo.git"
	cache, err := newOutOfWindowCommitsCache(10)
	require.NoError(t, err)

	staleTask := &types.Task{
		Id:      "t1",
		Commits: []string{"c0"},
		Status:  types.TASK_STATUS_RUNNING,
		TaskKey: types.TaskKey{Name: "spec", RepoState: types.RepoState{Repo: repoURL, Revision: "c0"}},
	}
	freshTask := staleTask.Copy()
	freshTask.Status = types.TASK_STATUS_SUCCESS

	// Invalidate c0 while the initial fetch is still running.
	got, err := cache.GetOrFetch(repoURL, "c0", func() ([]*types.Task, error) {
		cache.InvalidateTasks([]*types.Task{freshTask})
		return []*types.Task{staleTask}, nil
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, types.TASK_STATUS_RUNNING, got[0].Status)
	require.Equal(t, 0, cache.totalTasks)

	// Because c0 was invalidated mid-fetch, the stale snapshot was not cached
	// and the next lookup fetches fresh data.
	refetched := false
	got, err = cache.GetOrFetch(repoURL, "c0", func() ([]*types.Task, error) {
		refetched = true
		return []*types.Task{freshTask}, nil
	})
	require.NoError(t, err)
	require.True(t, refetched)
	require.Len(t, got, 1)
	require.Equal(t, types.TASK_STATUS_SUCCESS, got[0].Status)
	require.Equal(t, 1, cache.totalTasks)
}
