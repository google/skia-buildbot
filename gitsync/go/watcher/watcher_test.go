// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package watcher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/gcs/mem_gcsclient"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/git/repograph"
	repograph_shared_tests "go.skia.org/infra/go/git/repograph/shared_tests"
	git_testutils "go.skia.org/infra/go/git/testutils"
	"go.skia.org/infra/go/gitiles"
	gitiles_testutils "go.skia.org/infra/go/gitiles/testutils"
	"go.skia.org/infra/go/gitstore"
	gitstore_testutils "go.skia.org/infra/go/gitstore/bt_gitstore/testutils"
	"go.skia.org/infra/go/gitstore/mocks"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/mockhttpclient"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/sklog/sklogimpl"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/go/vcsinfo"
)

func TestIngestCommits(t *testing.T) {
	ctx := context.Background()
	gs := &mocks.GitStore{}
	ri := &repoImpl{
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(nil, nil),
		gitstore:         gs,
	}
	idx := 0
	makeCommits := func(hashes ...string) []*vcsinfo.LongCommit {
		rv := make([]*vcsinfo.LongCommit, 0, len(hashes))
		for _, h := range hashes {
			rv = append(rv, &vcsinfo.LongCommit{
				ShortCommit: &vcsinfo.ShortCommit{
					Hash: h,
				},
				Index:    idx,
				Branches: map[string]bool{git.MainBranch: true},
			})
			idx++
		}
		return rv
	}

	totalIngested := 0
	assertNew := func(numNew int) {
		totalIngested += numNew
		require.Equal(t, totalIngested, len(ri.Commits))
	}
	// There's a data race between the mocked GitStore's use of reflection
	// and the lock/unlock of a mutex in Context.Err(). We add a mutex here
	// to avoid that problem.
	var ctxMtx sync.Mutex
	process := func(ctx context.Context, cb *commitBatch) error {
		ctxMtx.Lock()
		err := ri.gitstore.Put(ctx, cb.commits)
		ctxMtx.Unlock()
		if err != nil {
			return err
		}
		for _, c := range cb.commits {
			ri.Commits[c.Hash] = c
		}
		return nil
	}
	// Ingest a single commit.
	require.NoError(t, ri.processCommits(ctx, process, func(ctx context.Context, ch chan<- *commitBatch) error {
		commits := makeCommits("abc123")
		gs.On("Put", ctx, commits).Return(nil)
		gs.On("PutBranches", ctx, map[string]string{git.MainBranch: commits[len(commits)-1].Hash}).Return(nil)
		ch <- &commitBatch{
			commits: commits,
		}
		return nil
	}))
	assertNew(1)

	// Ingest a series of commits.
	require.NoError(t, ri.processCommits(ctx, process, func(ctx context.Context, ch chan<- *commitBatch) error {
		for i := 1; i < 5; i++ {
			hashes := make([]string, 0, i)
			for j := 0; j < i; j++ {
				hashes = append(hashes, fmt.Sprintf("%dabc%d", i, j))
			}
			commits := makeCommits(hashes...)
			gs.On("Put", ctx, commits).Return(nil)
			gs.On("PutBranches", ctx, map[string]string{git.MainBranch: commits[len(commits)-1].Hash}).Return(nil)
			ch <- &commitBatch{
				commits: commits,
			}
		}
		return nil
	}))
	assertNew(1 + 2 + 3 + 4)

	// If the passed-in func returns an error, it should propagate, and the
	// previously-queued commits should still get ingested.
	err := errors.New("commit retrieval failed.")
	require.Equal(t, err, ri.processCommits(ctx, process, func(ctx context.Context, ch chan<- *commitBatch) error {
		commits := makeCommits("def456")
		gs.On("Put", ctx, commits).Return(nil)
		gs.On("PutBranches", ctx, map[string]string{git.MainBranch: commits[len(commits)-1].Hash}).Return(nil)
		ch <- &commitBatch{
			commits: commits,
		}
		return err
	}))
	assertNew(1)

	// Ensure that the context gets canceled if ingestion fails.
	err = ri.processCommits(ctx, process, func(ctx context.Context, ch chan<- *commitBatch) error {
		for i := 5; i < 10; i++ {
			// See the above comment about mocks, reflect, and race.
			ctxMtx.Lock()
			err := ctx.Err()
			ctxMtx.Unlock()
			if err != nil {
				return err
			}
			hashes := make([]string, 0, i)
			for j := 0; j < i; j++ {
				hashes = append(hashes, fmt.Sprintf("%dabc%d", i, j))
			}
			commits := makeCommits(hashes...)
			if i == 7 {
				gs.On("Put", ctx, commits).Return(errors.New("commit ingestion failed."))
			} else {
				gs.On("Put", ctx, commits).Return(nil)
				gs.On("PutBranches", ctx, map[string]string{git.MainBranch: commits[len(commits)-1].Hash}).Return(nil)
			}
			ch <- &commitBatch{
				commits: commits,
			}
		}
		return nil
	})
	require.True(t, strings.Contains(err.Error(), "commit ingestion failed"))
	require.True(t, strings.Contains(err.Error(), "and commit-loading func failed with: context canceled"))
	assertNew(5 + 6)
}

func TestGetFilteredBranches(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), git.CheckoutDir(g.Dir()), urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	ri := &repoImpl{
		gitiles: gitilesRepo,
	}

	// Create two branches.
	g.CommitGen(ctx, "file")
	g.CreateBranchTrackBranch(ctx, "branch2", git.MainBranch)
	g.CommitGen(ctx, "file")

	// Check that getFilteredBranches returns both branches.
	mockRepo.MockBranches(ctx)
	gotBranches, err := ri.getFilteredBranches(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, len(gotBranches))

	// Now, set includeBranches and ensure that it is respected.
	mockRepo.MockBranches(ctx)
	ri.includeBranches = []string{"branch2"}
	gotBranches, err = ri.getFilteredBranches(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, len(gotBranches))
	require.Equal(t, "branch2", gotBranches[0].Name)
}

func TestRepoImplIncludeBranches(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	gs := &mocks.GitStore{}
	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), git.CheckoutDir(g.Dir()), urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	ri := &repoImpl{
		gitiles:          gitilesRepo,
		gitstore:         gs,
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(nil, nil),
	}
	_, err = newGraph(ctx, ri)
	require.NoError(t, err)

	// Create two branches.
	c0 := g.CommitGen(ctx, "file")
	g.CreateBranchTrackBranch(ctx, "branch2", git.MainBranch)
	c1 := g.CommitGen(ctx, "file")

	// Check that only the included branches are present.
	mockRepo.MockBranches(ctx)
	ri.includeBranches = []string{"branch2"}
	// Start with both branches, to simulate adding includeBranches after a repo
	// has already been ingested.
	ri.BranchList = []*git.Branch{
		{
			Name: git.MainBranch,
			Head: c0,
		},
		{
			Name: "branch2",
			Head: c1,
		},
	}
	require.NoError(t, ri.Update(ctx))
	gotBranches, err := ri.Branches(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, len(gotBranches))
	require.Equal(t, "branch2", gotBranches[0].Name)
	require.Equal(t, c1, gotBranches[0].Head)
}

// gitsyncRefresher is an implementation of repograph_shared_tests.RepoImplRefresher
// used for testing gitsync.
type gitsyncRefresher struct {
	gitiles     *gitiles_testutils.MockRepo
	graph       *repograph.Graph
	gs          gitstore.GitStore
	initialSync bool
	oldBranches map[string]string
	repo        git.Repo
	t           *testing.T
}

func newGitsyncRefresher(t *testing.T, ctx context.Context, gs gitstore.GitStore, gb *git_testutils.GitBuilder, mr *gitiles_testutils.MockRepo, workdir string) *gitsyncRefresher {
	repo, err := git.NewRepo(ctx, gb.RepoUrl(), workdir)
	require.NoError(t, err)
	branches, err := repo.Branches(ctx)
	require.NoError(t, err)
	oldBranches := make(map[string]string, len(branches))
	for _, b := range branches {
		oldBranches[b.Name] = b.Head
	}
	return &gitsyncRefresher{
		gitiles:     mr,
		graph:       nil, // Set later in setupGitsync, after the graph is created.
		gs:          gs,
		initialSync: true,
		oldBranches: oldBranches,
		repo:        repo,
		t:           t,
	}
}

func (u *gitsyncRefresher) Refresh(commits ...*vcsinfo.LongCommit) {
	ctx := context.Background()

	require.True(u.t, u.gitiles.Empty())

	// Check the GitStore contents before updating the underlying repo.
	u.checkIngestion(ctx)

	// Update the backing repo.
	require.NoError(u.t, u.repo.Update(ctx))

	// Mock calls to gitiles.
	branches, err := u.repo.Branches(ctx)
	require.NoError(u.t, err)
	branchMap := make(map[string]string, len(branches))
	for _, b := range branches {
		oldHead := u.oldBranches[b.Name]
		if b.Head != oldHead {
			logExpr := b.Head
			if oldHead != "" {
				logExpr = fmt.Sprintf("%s..%s", oldHead, b.Head)
			}
			var opts []gitiles.LogOption
			if u.initialSync && b.Name == git.MainBranch {
				opts = append(opts, gitiles.LogReverse(), gitiles.LogBatchSize(batchSize))
			}
			u.gitiles.MockLog(ctx, logExpr, opts...)
		}
		branchMap[b.Name] = b.Head
	}
	u.oldBranches = branchMap
	u.gitiles.MockBranches(ctx)
	if u.initialSync {
		u.gitiles.MockBranches(ctx)
		u.initialSync = false
	}
}

// checkIngestion asserts that the contents of the GitStore match those of the
// repograph.Graph.
func (u *gitsyncRefresher) checkIngestion(ctx context.Context) {
	if u.graph == nil {
		return
	}

	// Wait for GitStore to be up to date.
	branchHeads := u.graph.BranchHeads()
	expectBranches := make(map[string]string, len(branchHeads))
	for _, b := range branchHeads {
		expectBranches[b.Name] = b.Head
	}
	require.Eventually(u.t, func() bool {
		actual, err := u.gs.GetBranches(ctx)
		require.NoError(u.t, err)
		for name, expect := range expectBranches {
			actualBranch, ok := actual[name]
			if !ok || actualBranch.Head != expect {
				sklog.Debugf("%s is %+v, expect %s", name, actualBranch, expect)
				return false
			}
		}
		for name := range actual {
			if _, ok := expectBranches[name]; name != gitstore.ALL_BRANCHES && !ok {
				sklog.Debugf("Expected %s not to be present", name)
				return false
			}
		}
		return true
	}, time.Second, 10*time.Millisecond)

	// Assert that the branch heads are the same.
	gotBranches, err := u.gs.GetBranches(ctx)
	require.NoError(u.t, err)
	delete(gotBranches, gitstore.ALL_BRANCHES)
	require.Equal(u.t, len(expectBranches), len(gotBranches))
	for name, head := range expectBranches {
		require.Equal(u.t, head, gotBranches[name].Head)
	}

	// Assert that all LongCommits are present and correct.
	iCommits, err := u.gs.RangeByTime(ctx, vcsinfo.MinTime, vcsinfo.MaxTime, gitstore.ALL_BRANCHES)
	require.NoError(u.t, err)
	hashes := make([]string, 0, len(iCommits))
	for _, c := range iCommits {
		hashes = append(hashes, c.Hash)
	}
	longCommits, err := u.gs.Get(ctx, hashes)
	require.NoError(u.t, err)
	commits := make(map[string]*vcsinfo.LongCommit, len(hashes))
	for _, c := range longCommits {
		require.NotNil(u.t, c)
		commits[c.Hash] = c
	}
	for _, c := range u.graph.GetAll() {
		assertdeep.Equal(u.t, c.LongCommit, commits[c.Hash])
	}

	// Assert that the IndexCommits are correct for each branch.
	for name := range expectBranches {
		branchPtr := gotBranches[name]
		branchCommits, err := u.graph.LogLinear("", name)
		require.NoError(u.t, err)
		expectIndexCommits := make([]*vcsinfo.IndexCommit, 0, len(branchCommits))
		for i := len(branchCommits) - 1; i >= 0; i-- {
			c := branchCommits[i]
			expectIndexCommits = append(expectIndexCommits, &vcsinfo.IndexCommit{
				Hash:      c.Hash,
				Index:     len(expectIndexCommits),
				Timestamp: c.Timestamp.UTC(),
			})
		}

		// RangeN.
		gotIndexCommits, err := u.gs.RangeN(ctx, 0, branchPtr.Index+1, name)
		require.NoError(u.t, err)
		assertdeep.Equal(u.t, expectIndexCommits, gotIndexCommits)

		// RangeByTime.
		gotIndexCommits, err = u.gs.RangeByTime(ctx, vcsinfo.MinTime, vcsinfo.MaxTime, name)
		require.NoError(u.t, err)
		assertdeep.Equal(u.t, expectIndexCommits, gotIndexCommits)
	}
}

// setupGitsync performs common setup for GitStore based Graphs using the
// default stale-branch rollback grace period.
func setupGitsync(t *testing.T) (context.Context, *git_testutils.GitBuilder, *repograph.Graph, *gitsyncRefresher, func()) {
	return setupGitsyncWithGracePeriod(t, staleBranchRollbackGracePeriod)
}

func setupGitsyncWithGracePeriod(t *testing.T, gracePeriod time.Duration) (context.Context, *git_testutils.GitBuilder, *repograph.Graph, *gitsyncRefresher, func()) {
	ctx, g, cleanup := repograph_shared_tests.CommonSetup(t)
	wd, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	_, _, gs := gitstore_testutils.SetupAndLoadBTGitStore(t, ctx, wd, g.RepoUrl(), true)
	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), git.CheckoutDir(g.Dir()), urlMock)
	repo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	gcsClient := mem_gcsclient.New("fake-bucket")
	ri, err := newRepoImpl(ctx, gs, repo, gcsClient, "repo-ingestion", nil, nil, nil)
	require.NoError(t, err)
	ri.staleGuard = newStaleBranchGuard(gracePeriod)
	ud := newGitsyncRefresher(t, ctx, gs, g, mockRepo, wd)
	ud.graph = ri.graph
	return ctx, g, ri.graph, ud, func() {
		cleanup()
		util.RemoveAll(wd)
	}
}

func TestGraphWellFormedGitSync(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()
	repograph_shared_tests.TestGraphWellFormed(t, ctx, g, repo, ud)
}

func TestRecurseGitSync(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()
	repograph_shared_tests.TestRecurse(t, ctx, g, repo, ud)
}

func TestRecurseAllBranchesGitSync(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()
	repograph_shared_tests.TestRecurseAllBranches(t, ctx, g, repo, ud)
}

func TestUpdateHistoryChangedGitSync(t *testing.T) {
	// repograph_shared_tests expects branch rewinds to take effect immediately.
	ctx, g, repo, ud, cleanup := setupGitsyncWithGracePeriod(t, 0)
	defer cleanup()
	repograph_shared_tests.TestUpdateHistoryChanged(t, ctx, g, repo, ud)
}

func TestUpdateAndReturnCommitDiffsGitSync(t *testing.T) {
	// repograph_shared_tests expects branch rewinds to take effect immediately.
	ctx, g, repo, ud, cleanup := setupGitsyncWithGracePeriod(t, 0)
	defer cleanup()
	repograph_shared_tests.TestUpdateAndReturnCommitDiffs(t, ctx, g, repo, ud)
}

func TestRevListGitSync(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()
	repograph_shared_tests.TestRevList(t, ctx, g, repo, ud)
}

func TestBranchMembershipGitSync(t *testing.T) {
	// repograph_shared_tests expects branch rewinds to take effect immediately.
	ctx, g, repo, ud, cleanup := setupGitsyncWithGracePeriod(t, 0)
	defer cleanup()
	repograph_shared_tests.TestBranchMembership(t, ctx, g, repo, ud)
}

func TestMissingOldBranchHeadFallback(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()

	// Initial update.
	orig := g.CommitGen(ctx, "fake")
	deleted := g.CommitGen(ctx, "fake")
	ud.gitiles.MockBranches(ctx)
	ud.gitiles.MockBranches(ctx) // Initial Update() loads branches twice.
	ud.gitiles.MockLog(ctx, deleted, gitiles.LogReverse(), gitiles.LogBatchSize(batchSize))
	require.NoError(t, repo.Update(ctx))
	branches, err := ud.gs.GetBranches(ctx)
	require.NoError(t, err)
	assertdeep.Equal(t, map[string]*gitstore.BranchPointer{
		git.MainBranch: {
			Head:  deleted,
			Index: 1,
		},
	}, branches)

	// Change history.
	g.Git(ctx, "reset", "--hard", "HEAD^")
	require.Equal(t, orig, strings.TrimSpace(g.Git(ctx, "rev-parse", "HEAD")))
	next := g.CommitGen(ctx, "fake")
	ud.gitiles.MockBranches(ctx)
	repoUrl, err := gitiles.GetAuthenticatedURL(g.RepoUrl())
	require.NoError(t, err)
	ud.gitiles.URLMock.MockOnce(fmt.Sprintf(gitiles.LogURL, repoUrl, git.LogFromTo(deleted, next)), mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound))
	ud.gitiles.MockLog(ctx, next)
	require.NoError(t, repo.Update(ctx))
	require.True(t, ud.gitiles.Empty())
}

type logCounter struct {
	mtx    sync.Mutex
	counts map[sklogimpl.Severity]int
}

// newLogCounter hooks the global sklogimpl metrics callback to count log calls
// by severity. Tests using it must not call t.Parallel().
func newLogCounter(t *testing.T) *logCounter {
	lc := &logCounter{
		counts: map[sklogimpl.Severity]int{},
	}
	sklogimpl.SetMetricsCallback(func(s sklogimpl.Severity) {
		lc.mtx.Lock()
		defer lc.mtx.Unlock()
		lc.counts[s]++
	})
	t.Cleanup(func() {
		sklogimpl.SetMetricsCallback(func(sklogimpl.Severity) {})
	})
	return lc
}

func (lc *logCounter) count(s sklogimpl.Severity) int {
	lc.mtx.Lock()
	defer lc.mtx.Unlock()
	return lc.counts[s]
}

func (lc *logCounter) reset() {
	lc.mtx.Lock()
	defer lc.mtx.Unlock()
	lc.counts = map[sklogimpl.Severity]int{}
}

func TestTransient404FallbackLogging(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	defer g.Cleanup()
	co := git.CheckoutDir(g.Dir())

	c0 := g.CommitGen(ctx, "file")
	c1 := g.CommitGen(ctx, "file")
	c0Details, err := co.Details(ctx, c0)
	require.NoError(t, err)
	c1Details, err := co.Details(ctx, c1)
	require.NoError(t, err)

	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), co, urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	repoURL, err := gitiles.GetAuthenticatedURL(g.RepoUrl())
	require.NoError(t, err)

	gs := &mocks.GitStore{}
	ri := &repoImpl{
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(
			map[string]*vcsinfo.LongCommit{
				c0: c0Details,
				c1: c1Details,
			},
			[]*git.Branch{{Name: git.MainBranch, Head: c1}},
		),
		gitiles:    gitilesRepo,
		gitstore:   gs,
		staleGuard: newStaleBranchGuard(staleBranchRollbackGracePeriod),
	}
	_, err = newGraph(ctx, ri)
	require.NoError(t, err)

	lc := newLogCounter(t)

	// Case 1: Range query 404s, single-ref fallback succeeds without logging ERROR.
	c2 := g.CommitGen(ctx, "file")
	mockRepo.MockBranches(ctx)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(c1, c2)),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	mockRepo.MockLog(ctx, c2)
	require.NoError(t, ri.Update(ctx))
	require.True(t, urlMock.Empty())
	require.Equal(t, 0, lc.count(sklogimpl.Error))
	require.GreaterOrEqual(t, lc.count(sklogimpl.Warning), 1)
	require.Contains(t, ri.Commits, c2)

	// Case 2: Multi-page fallback stops early via gitiles.ErrStopIteration (which
	// cancels the loader context); verify this still logs 0 ERRORs.
	lc.reset()
	c3 := g.CommitGen(ctx, "file")
	c3Details, err := co.Details(ctx, c3)
	require.NoError(t, err)
	c3Gitiles, err := gitiles.LongCommitToCommit(c3Details)
	require.NoError(t, err)
	mockRepo.MockBranches(ctx)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(c2, c3)),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	gitiles_testutils.MockLog(t, urlMock, g.RepoUrl(), c3, &gitiles.Log{
		Log:  []*gitiles.Commit{c3Gitiles},
		Next: c2,
	})
	// processCommits ignores loadingErr once addCommitsToCacheFn returns
	// gitiles.ErrStopIteration, so whether page 2 is fetched or canceled before
	// completion does not cause an error.
	urlMock.Mock(
		fmt.Sprintf(gitiles.LogURL, repoURL, c3)+"&s="+c2,
		mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError),
	)
	require.NoError(t, ri.Update(ctx))
	require.True(t, urlMock.Empty())
	require.Equal(t, 0, lc.count(sklogimpl.Error))
	require.GreaterOrEqual(t, lc.count(sklogimpl.Warning), 1)
	require.Contains(t, ri.Commits, c3)

	// Case 3: Both range query and fallback fail; Update returns a wrapped
	// fallback error without logging ERROR directly (leaving ERROR gating to
	// repoUpdater.updateOnce).
	lc.reset()
	c4 := g.CommitGen(ctx, "file")
	mockRepo.MockBranches(ctx)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(c3, c4)),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, c4),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	err = ri.Update(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "Fallback failed loading commits")
	require.True(t, urlMock.Empty())
	require.Equal(t, 0, lc.count(sklogimpl.Error))
	require.GreaterOrEqual(t, lc.count(sklogimpl.Warning), 1)

	// Case 4: Fallback failure invoked through repoUpdater.updateOnce follows
	// consecutive-error escalation and logs a single ERROR once the threshold
	// is reached (no duplicate ERROR on tick 3+).
	lc.reset()
	graph, err := newGraph(ctx, ri)
	require.NoError(t, err)
	updater := &repoUpdater{
		repoURL:   g.RepoUrl(),
		repo:      graph,
		gitStore:  gs,
		lvGitSync: metrics2.NewLiveness("test_liveness_fallback_fail"),
	}
	for i := 1; i < consecutiveErrorsBeforeLogError; i++ {
		mockRepo.MockBranches(ctx)
		urlMock.MockOnce(
			fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(c3, c4)),
			mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
		)
		urlMock.MockOnce(
			fmt.Sprintf(gitiles.LogURL, repoURL, c4),
			mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
		)
		updater.updateOnce(ctx)
		require.Equal(t, i, updater.consecutiveErrors)
		require.Equal(t, 0, lc.count(sklogimpl.Error))
	}
	mockRepo.MockBranches(ctx)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(c3, c4)),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, c4),
		mockhttpclient.MockGetError("404 Not Found", http.StatusNotFound),
	)
	updater.updateOnce(ctx)
	require.True(t, urlMock.Empty())
	require.Equal(t, consecutiveErrorsBeforeLogError, updater.consecutiveErrors)
	require.Equal(t, 1, lc.count(sklogimpl.Error))
}

func TestRepoUpdaterConsecutiveErrorEscalation(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	defer g.Cleanup()
	co := git.CheckoutDir(g.Dir())

	c0 := g.CommitGen(ctx, "file")
	c0Details, err := co.Details(ctx, c0)
	require.NoError(t, err)

	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), co, urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	repoURL, err := gitiles.GetAuthenticatedURL(g.RepoUrl())
	require.NoError(t, err)

	gs := &mocks.GitStore{}
	ri := &repoImpl{
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(
			map[string]*vcsinfo.LongCommit{c0: c0Details},
			[]*git.Branch{{Name: git.MainBranch, Head: c0}},
		),
		gitiles:    gitilesRepo,
		gitstore:   gs,
		staleGuard: newStaleBranchGuard(staleBranchRollbackGracePeriod),
	}
	graph, err := newGraph(ctx, ri)
	require.NoError(t, err)
	updater := &repoUpdater{
		repoURL:   g.RepoUrl(),
		repo:      graph,
		gitStore:  gs,
		lvGitSync: metrics2.NewLiveness("test_liveness_consecutive_errors"),
	}

	lc := newLogCounter(t)
	refsURL := fmt.Sprintf(gitiles.RefsURL, repoURL, gitiles.RefsHeads)

	// Ticks 1 and 2 fail transiently: only warnings, no ERRORs.
	for i := 1; i < consecutiveErrorsBeforeLogError; i++ {
		urlMock.MockOnce(refsURL, mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError))
		updater.updateOnce(ctx)
		require.Equal(t, i, updater.consecutiveErrors)
		require.Equal(t, 0, lc.count(sklogimpl.Error))
		require.Equal(t, i, lc.count(sklogimpl.Warning))
	}

	// Tick 3 reaches consecutiveErrorsBeforeLogError and escalates to ERROR.
	urlMock.MockOnce(refsURL, mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError))
	updater.updateOnce(ctx)
	require.Equal(t, consecutiveErrorsBeforeLogError, updater.consecutiveErrors)
	require.Equal(t, 1, lc.count(sklogimpl.Error))

	// Tick 4 continues logging ERROR.
	urlMock.MockOnce(refsURL, mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError))
	updater.updateOnce(ctx)
	require.Equal(t, consecutiveErrorsBeforeLogError+1, updater.consecutiveErrors)
	require.Equal(t, 2, lc.count(sklogimpl.Error))

	// Tick 5 succeeds and resets the consecutive error counter.
	mockRepo.MockBranches(ctx)
	gs.On("Put", mock.Anything, mock.Anything).Return(nil).Once()
	gs.On("GetBranches", mock.Anything).Return(map[string]*gitstore.BranchPointer{
		git.MainBranch: {Head: c0, Index: 0},
	}, nil).Times(2)
	gs.On("PutBranches", mock.Anything, map[string]string{}).Return(nil).Once()
	updater.updateOnce(ctx)
	require.Equal(t, 0, updater.consecutiveErrors)
	require.Equal(t, 2, lc.count(sklogimpl.Error))

	// Tick 6 fails once after recovery: back to WARNING, no new ERROR.
	urlMock.MockOnce(refsURL, mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError))
	updater.updateOnce(ctx)
	require.Equal(t, 1, updater.consecutiveErrors)
	require.Equal(t, 2, lc.count(sklogimpl.Error))
	require.True(t, urlMock.Empty())
	gs.AssertExpectations(t)
}

func TestStaleBranchRollbackGracePeriod(t *testing.T) {
	ctx, g, repo, ud, cleanup := setupGitsync(t)
	defer cleanup()

	startTime := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	ttCtx := now.TimeTravelingContext(ctx, startTime)

	// Initial sync with c0 -> c1 -> c2.
	c0 := g.CommitGen(ctx, "file")
	c1 := g.CommitGen(ctx, "file")
	c2 := g.CommitGen(ctx, "file")
	ud.gitiles.MockBranches(ctx)
	ud.gitiles.MockBranches(ctx) // Initial Update() loads branches twice.
	ud.gitiles.MockLog(ctx, c2, gitiles.LogReverse(), gitiles.LogBatchSize(batchSize))
	require.NoError(t, repo.Update(ttCtx))
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)

	lc := newLogCounter(t)

	// T+0s: Lagging replica advertises c1 (strict ancestor of c2). Should be
	// suppressed without calling Gitiles log or rewinding Graph/GitStore.
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.True(t, ud.gitiles.Empty())
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)
	require.NotNil(t, repo.Get(c2))
	gotBranches, err := ud.gs.GetBranches(ctx)
	require.NoError(t, err)
	require.Equal(t, c2, gotBranches[git.MainBranch].Head)
	require.Equal(t, 0, lc.count(sklogimpl.Error))
	require.Equal(t, 1, lc.count(sklogimpl.Warning))

	// Still within the grace period: keep suppressing without emitting another warning.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod - time.Second))
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.True(t, ud.gitiles.Empty())
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)
	require.Equal(t, 1, lc.count(sklogimpl.Warning))

	// At gracePeriod: Replica catches up to c2, resetting the pending rollback timer.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod))
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c2},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.True(t, ud.gitiles.Empty())
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)

	// 10s later: Stale c1 reappears; timer starts fresh from secondStart.
	secondStart := startTime.Add(staleBranchRollbackGracePeriod + 10*time.Second)
	ttCtx.SetTime(secondStart)
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)

	// Just before gracePeriod after secondStart: Switching stale target to c0
	// resets the timer again.
	thirdStart := secondStart.Add(staleBranchRollbackGracePeriod - time.Second)
	ttCtx.SetTime(thirdStart)
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)

	// Just before gracePeriod after thirdStart: Still suppressed.
	ttCtx.SetTime(thirdStart.Add(staleBranchRollbackGracePeriod - time.Second))
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
	})
	require.NoError(t, repo.Update(ttCtx))
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)

	// At gracePeriod after thirdStart: c0 observed consistently for the full
	// 30-minute grace period; rewind is now allowed and c1/c2 are orphaned.
	ttCtx.SetTime(thirdStart.Add(staleBranchRollbackGracePeriod))
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
	})
	ud.gitiles.MockLog(ctx, git.LogFromTo(c2, c0))
	require.NoError(t, repo.Update(ttCtx))
	require.True(t, ud.gitiles.Empty())
	require.Equal(t, c0, repo.Get(git.MainBranch).Hash)
	require.Nil(t, repo.Get(c1))
	require.Nil(t, repo.Get(c2))
	gotBranches, err = ud.gs.GetBranches(ctx)
	require.NoError(t, err)
	require.Equal(t, c0, gotBranches[git.MainBranch].Head)

	// Fast-forwarding back to c2 (already cached in r.Commits) takes effect
	// immediately without triggering stale-branch suppression.
	ttCtx.SetTime(thirdStart.Add(staleBranchRollbackGracePeriod + time.Second))
	gitiles_testutils.MockBranches(t, ud.gitiles.URLMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c2},
	})
	ud.gitiles.MockLog(ctx, git.LogFromTo(c0, c2))
	require.NoError(t, repo.Update(ttCtx))
	require.True(t, ud.gitiles.Empty())
	require.Equal(t, c2, repo.Get(git.MainBranch).Hash)
	require.NotNil(t, repo.Get(c1))
	require.NotNil(t, repo.Get(c2))
	require.Equal(t, 0, lc.count(sklogimpl.Error))
}

func TestStaleBranchGuard(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	grace := staleBranchRollbackGracePeriod

	t.Run("suppress_reset_and_allow", func(t *testing.T) {
		g := newStaleBranchGuard(grace)
		ttCtx := now.TimeTravelingContext(context.Background(), t0)
		lc := newLogCounter(t)

		// First stale observation starts the timer, logs a warning, and suppresses.
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Equal(t, 1, lc.count(sklogimpl.Warning))

		// Still suppressed just before gracePeriod elapses, without repeating the warning.
		ttCtx.SetTime(t0.Add(grace - time.Second))
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Equal(t, 1, lc.count(sklogimpl.Warning))

		// Equal head clears pending state via clearNonMatching.
		g.clearNonMatching(map[string]string{"main": "c2"})
		require.Empty(t, g.pending)

		// Re-observing c1 restarts the timer and logs a new warning.
		t1 := t0.Add(grace + 10*time.Second)
		ttCtx.SetTime(t1)
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Equal(t, 2, lc.count(sklogimpl.Warning))

		// Non-ancestor head clears pending state via clearNonMatching.
		g.clearNonMatching(map[string]string{"main": "c3"})
		require.Empty(t, g.pending)

		// Switching stale target from c1 to c0 restarts the timer and logs once per target.
		t2 := t1.Add(2 * time.Minute)
		ttCtx.SetTime(t2)
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Equal(t, 3, lc.count(sklogimpl.Warning))
		t3 := t2.Add(grace - time.Second)
		ttCtx.SetTime(t3)
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c0"))
		require.Equal(t, 4, lc.count(sklogimpl.Warning))

		// Consistent observation of c0 for gracePeriod allows the rewind and logs a warning.
		ttCtx.SetTime(t3.Add(grace))
		require.True(t, g.allowRollback(ttCtx, "main", "c2", "c0"))
		require.Equal(t, 5, lc.count(sklogimpl.Warning))

		// Advancing away from c0 later clears the pending entry so a future
		// rewind back to c0 starts a fresh grace period.
		g.clearNonMatching(map[string]string{"main": "c2"})
		require.Empty(t, g.pending)
	})

	t.Run("zero_grace_period_allows_immediately", func(t *testing.T) {
		ttCtx := now.TimeTravelingContext(context.Background(), t0)
		var zero staleBranchGuard
		zero.clearNonMatching(map[string]string{"main": "c1"})
		require.True(t, zero.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Empty(t, zero.pending)

		g := newStaleBranchGuard(0)
		require.True(t, g.allowRollback(ttCtx, "main", "c2", "c1"))
		require.Empty(t, g.pending)
	})

	t.Run("clear_non_matching_prunes_deleted_branches", func(t *testing.T) {
		ttCtx := now.TimeTravelingContext(context.Background(), t0)
		g := newStaleBranchGuard(grace)
		require.False(t, g.allowRollback(ttCtx, "ephemeral", "c2", "c1"))
		require.False(t, g.allowRollback(ttCtx, "main", "c2", "c1"))

		// "ephemeral" disappeared from currentBranches while "main" remains at c1.
		g.clearNonMatching(map[string]string{"main": "c1"})
		require.NotContains(t, g.pending, "ephemeral")
		require.Contains(t, g.pending, "main")
	})

	t.Run("elapsed_timer_preserved_on_retry", func(t *testing.T) {
		ttCtx := now.TimeTravelingContext(context.Background(), t0)
		g := newStaleBranchGuard(grace)
		require.False(t, g.allowRollback(ttCtx, "b1", "c2", "c1"))

		// At t0+grace, b1 is allowed. If a later branch fails in the same Update,
		// the next tick still sees b1 at c1 and allows the rewind immediately
		// without restarting the grace period.
		ttCtx.SetTime(t0.Add(grace))
		require.True(t, g.allowRollback(ttCtx, "b1", "c2", "c1"))
		g.clearNonMatching(map[string]string{"b1": "c1"})
		ttCtx.SetTime(t0.Add(grace + 5*time.Second))
		require.True(t, g.allowRollback(ttCtx, "b1", "c2", "c1"))
	})
}

func TestStaleBranchRollbackMultiBranch(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	defer g.Cleanup()
	co := git.CheckoutDir(g.Dir())

	c0 := g.CommitGen(ctx, "file")
	c1 := g.CommitGen(ctx, "file")
	// Name the second branch "zbranch" so it sorts after "main" in gitiles.Branches.
	g.CreateBranchTrackBranch(ctx, "zbranch", git.MainBranch)
	b2c1 := g.CommitGen(ctx, "file2")

	commits := map[string]*vcsinfo.LongCommit{}
	for _, h := range []string{c0, c1, b2c1} {
		d, err := co.Details(ctx, h)
		require.NoError(t, err)
		commits[h] = d
	}

	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), co, urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)
	repoURL, err := gitiles.GetAuthenticatedURL(g.RepoUrl())
	require.NoError(t, err)

	ri := &repoImpl{
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(
			commits,
			[]*git.Branch{
				{Name: git.MainBranch, Head: c1},
				{Name: "zbranch", Head: b2c1},
			},
		),
		gitiles:    gitilesRepo,
		staleGuard: newStaleBranchGuard(staleBranchRollbackGracePeriod),
	}
	_, err = newGraph(ctx, ri)
	require.NoError(t, err)

	startTime := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	ttCtx := now.TimeTravelingContext(ctx, startTime)

	// main advertises stale c0 while zbranch advances to b2c2 in the same Update.
	b2c2 := g.CommitGen(ctx, "file2")
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
		{Name: "zbranch", Head: b2c2},
	})
	mockRepo.MockLog(ctx, git.LogFromTo(b2c1, b2c2))
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())

	got := map[string]string{}
	for _, b := range ri.BranchList {
		got[b.Name] = b.Head
	}
	require.Equal(t, c1, got[git.MainBranch])
	require.Equal(t, b2c2, got["zbranch"])

	// After the grace period, main's rewind is allowed, but zbranch
	// fails to load b2c3. main's elapsed timer must remain intact so the next
	// tick completes main's rewind without restarting the wait.
	b2c3 := g.CommitGen(ctx, "file2")
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod))
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
		{Name: "zbranch", Head: b2c3},
	})
	mockRepo.MockLog(ctx, git.LogFromTo(c1, c0))
	urlMock.MockOnce(
		fmt.Sprintf(gitiles.LogURL, repoURL, git.LogFromTo(b2c2, b2c3)),
		mockhttpclient.MockGetError("500 Internal Server Error", http.StatusInternalServerError),
	)
	require.Error(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())

	// Next tick (5s later): zbranch succeeds and main rewinds immediately.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod + 5*time.Second))
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c0},
		{Name: "zbranch", Head: b2c3},
	})
	mockRepo.MockLog(ctx, git.LogFromTo(c1, c0))
	mockRepo.MockLog(ctx, git.LogFromTo(b2c2, b2c3))
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())

	got = map[string]string{}
	for _, b := range ri.BranchList {
		got[b.Name] = b.Head
	}
	require.Equal(t, c0, got[git.MainBranch])
	require.Equal(t, b2c3, got["zbranch"])

	// Advancing main back to c1 clears the pending entry for c0.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod + 10*time.Second))
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
		{Name: "zbranch", Head: b2c3},
	})
	mockRepo.MockLog(ctx, git.LogFromTo(c0, c1))
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())
	require.Empty(t, ri.staleGuard.pending)
}

func TestStaleBranchRollbackWhenGraphLagsBranchList(t *testing.T) {
	ctx := context.Background()
	g := git_testutils.GitInit(t, ctx)
	defer g.Cleanup()
	co := git.CheckoutDir(g.Dir())

	c0 := g.CommitGen(ctx, "file")
	c1 := g.CommitGen(ctx, "file")
	c2 := g.CommitGen(ctx, "file")

	commits := map[string]*vcsinfo.LongCommit{}
	for _, h := range []string{c0, c1, c2} {
		d, err := co.Details(ctx, h)
		require.NoError(t, err)
		commits[h] = d
	}

	urlMock := mockhttpclient.NewURLMock()
	mockRepo := gitiles_testutils.NewMockRepo(t, g.RepoUrl(), co, urlMock)
	gitilesRepo, err := gitiles.NewRepoWithClient(g.RepoUrl(), urlMock.Client())
	require.NoError(t, err)

	ri := &repoImpl{
		MemCacheRepoImpl: repograph.NewMemCacheRepoImpl(
			commits,
			[]*git.Branch{{Name: git.MainBranch, Head: c2}},
		),
		gitiles:    gitilesRepo,
		staleGuard: newStaleBranchGuard(staleBranchRollbackGracePeriod),
	}
	_, err = newGraph(ctx, ri)
	require.NoError(t, err)

	startTime := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	ttCtx := now.TimeTravelingContext(ctx, startTime)

	// Advance ri.BranchList to c3 without advancing ri.graph (simulating a
	// failed UpdateCallback after repoImpl.Update succeeded).
	c3 := g.CommitGen(ctx, "file")
	mockRepo.MockBranches(ctx)
	mockRepo.MockLog(ctx, git.LogFromTo(c2, c3))
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())
	require.Equal(t, c3, ri.BranchList[0].Head)
	require.Equal(t, c2, ri.graph.Get(git.MainBranch).Hash)

	// Lagging replica advertises c1 (a strict ancestor of ri.graph's committed
	// head c2). Must still be suppressed even though c3 is not in ri.graph.
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())
	require.Equal(t, c3, ri.BranchList[0].Head)

	// Still suppressed just before the grace period elapses.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod - time.Second))
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())
	require.Equal(t, c3, ri.BranchList[0].Head)

	// Allowed once the grace period elapses.
	ttCtx.SetTime(startTime.Add(staleBranchRollbackGracePeriod))
	gitiles_testutils.MockBranches(t, urlMock, g.RepoUrl(), []*git.Branch{
		{Name: git.MainBranch, Head: c1},
	})
	mockRepo.MockLog(ctx, git.LogFromTo(c3, c1))
	require.NoError(t, ri.Update(ttCtx))
	require.True(t, urlMock.Empty())
	require.Equal(t, c1, ri.BranchList[0].Head)
}
