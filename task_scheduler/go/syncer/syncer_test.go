// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package syncer

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	cipd_git "go.skia.org/infra/bazel/external/cipd/git"
	depot_tools_testutils "go.skia.org/infra/go/depot_tools/testutils"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/git/repograph"
	git_testutils "go.skia.org/infra/go/git/testutils"
	"go.skia.org/infra/go/testutils"
	tcc_testutils "go.skia.org/infra/task_scheduler/go/task_cfg_cache/testutils"
	"go.skia.org/infra/task_scheduler/go/types"
)

var (
	// Use this as an expected error when you don't care about the actual
	// error which is returned.
	ERR_DONT_CARE = fmt.Errorf("DONTCARE")
)

func tempGitRepoSetup(t *testing.T) (context.Context, *git_testutils.GitBuilder, string, string) {
	ctx := cipd_git.UseGitFinder(context.Background())
	gb := git_testutils.GitInit(t, ctx)
	gb.Add(ctx, "codereview.settings", `CODE_REVIEW_SERVER: codereview.chromium.org
PROJECT: skia`)
	c1 := gb.CommitMsg(ctx, "initial commit")
	c2 := gb.CommitGen(ctx, "somefile")
	return ctx, gb, c1, c2
}

func tempGitRepoGclientTests(ctx context.Context, t *testing.T, cases map[types.RepoState]error) {
	tmp, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	defer testutils.RemoveAll(t, tmp)
	// Skip download-topics in gclient calls to avoid that network call.
	ctx = context.WithValue(ctx, SkipDownloadTopicsKey, true)
	cacheDir := path.Join(tmp, "cache")
	checkoutDir := path.Join(tmp, "checkout")
	require.NoError(t, os.MkdirAll(checkoutDir, os.ModePerm))
	depotTools := depot_tools_testutils.GetDepotTools(t, ctx)
	for rs, expectErr := range cases {
		c, err := tempGitRepoGclient(ctx, rs, depotTools, cacheDir, checkoutDir)
		if expectErr != nil {
			require.Error(t, err)
			if expectErr != ERR_DONT_CARE {
				require.EqualError(t, err, expectErr.Error())
			}
		} else {
			require.NoError(t, err)
			defer c.Delete()
			output, err := c.Git(ctx, "remote", "-v")
			gotRepo := "COULD NOT FIND REPO"
			for _, s := range strings.Split(output, "\n") {
				if strings.HasPrefix(s, git.DefaultRemote) {
					split := strings.Fields(s)
					require.Equal(t, 3, len(split))
					gotRepo = split[1]
					break
				}
			}
			require.Equal(t, rs.Repo, gotRepo)
			gotRevision, err := c.RevParse(ctx, "HEAD")
			require.NoError(t, err)
			require.Equal(t, rs.Revision, gotRevision)
			// If not a try job, we expect a clean checkout,
			// otherwise we expect a dirty checkout, from the
			// applied patch.
			_, err = c.Git(ctx, "diff", "--exit-code", "--no-patch", rs.Revision)
			if rs.IsTryJob() {
				require.NotNil(t, err)
			} else {
				require.NoError(t, err)
			}
		}
	}
}

func TestTempGitRepo(t *testing.T) {
	ctx, gb, c1, c2 := tempGitRepoSetup(t)
	defer gb.Cleanup()

	cases := map[types.RepoState]error{
		{
			Repo:     gb.RepoUrl(),
			Revision: c1,
		}: nil,
		{
			Repo:     gb.RepoUrl(),
			Revision: c2,
		}: nil,
	}
	tempGitRepoGclientTests(ctx, t, cases)
}

func TestTempGitRepoPatch(t *testing.T) {

	ctx, gb, _, c2 := tempGitRepoSetup(t)
	defer gb.Cleanup()

	issue := "12345"
	patchset := "3"
	gb.CreateFakeGerritCLGen(ctx, issue, patchset)

	cases := map[types.RepoState]error{
		{
			Patch: types.Patch{
				Server:   gb.RepoUrl(),
				Issue:    issue,
				Patchset: patchset,
			},
			Repo:     gb.RepoUrl(),
			Revision: c2,
		}: nil,
	}
	tempGitRepoGclientTests(ctx, t, cases)
}

func TestTempGitRepoParallel(t *testing.T) {

	ctx, gb, c1, _ := tcc_testutils.SetupTestRepo(t)
	defer gb.Cleanup()

	tmp, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	defer testutils.RemoveAll(t, tmp)

	repos, err := repograph.NewLocalMap(ctx, []string{gb.RepoUrl()}, tmp)
	require.NoError(t, err)

	s, err := New(ctx, repos, depot_tools_testutils.GetDepotTools(t, ctx), tmp, DefaultNumWorkers, true)
	require.NoError(t, err)
	defer testutils.AssertCloses(t, s)
	rs := types.RepoState{
		Repo:     gb.RepoUrl(),
		Revision: c1,
	}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			require.NoError(t, s.TempGitRepo(ctx, rs, func(g *git.TempCheckout) error {
				return nil
			}))
		}()
	}
	wg.Wait()
}

func TestNew_TempDirUnderWorkdirAndCleanedOnStartup(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	wantTmpDir := filepath.Join(wd, "tmp", "task-scheduler-syncer")
	staleFile := filepath.Join(wantTmpDir, "stale-checkout", "file.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(staleFile), os.ModePerm))
	require.NoError(t, os.WriteFile(staleFile, []byte("stale"), 0644))

	s, err := New(ctx, nil, "", wd, 1, false)
	require.NoError(t, err)
	defer testutils.AssertCloses(t, s)

	require.Equal(t, wantTmpDir, s.tmpDir)
	info, err := os.Stat(wantTmpDir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	_, err = os.Stat(staleFile)
	require.True(t, os.IsNotExist(err))
}

func TestNew_EmptyWorkdirReturnsError(t *testing.T) {
	_, err := New(context.Background(), nil, "", "", 1, false)
	require.ErrorContains(t, err, "workdir must be non-empty")
}

func TestCleanupGitCaches_RemovesShallowAndStaleWorkerDirs(t *testing.T) {
	wd := t.TempDir()
	mustWrite := func(rel string) string {
		p := filepath.Join(wd, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), os.ModePerm))
		require.NoError(t, os.WriteFile(p, []byte("data"), 0644))
		return p
	}

	// Active workers 0 and 1: shallow mirrors should be removed in full.
	shallow0 := mustWrite("cache/0/skia.googlesource.com-skia/shallow")
	mustWrite("cache/0/skia.googlesource.com-skia/HEAD")
	full0 := mustWrite("cache/0/skia.googlesource.com-full/HEAD")
	dirNamedShallow := mustWrite("cache/0/dir-named-shallow/shallow/nested")
	shallow1 := mustWrite("cache/1/dawn.googlesource.com-dawn/shallow")
	workerFile1 := mustWrite("cache/1/lockfile.lock")

	// Stale workers >= numWorkers (2): entire worker dir should be removed.
	stale2 := mustWrite("cache/2/skia.googlesource.com-skia/HEAD")
	stale19 := mustWrite("cache/19/old-repo/HEAD")

	// Non-numeric / non-canonical entries should be ignored.
	nonNumeric := mustWrite("cache/other/repo/shallow")
	leadingZero := mustWrite("cache/01/repo/shallow")
	topFile := mustWrite("cache/README")

	s, err := New(context.Background(), nil, "", wd, 2, true)
	require.NoError(t, err)

	// Renames into .trash happen synchronously before New returns.
	require.NoDirExists(t, filepath.Dir(shallow0))
	require.NoDirExists(t, filepath.Dir(shallow1))
	require.NoDirExists(t, filepath.Join(wd, "cache/2"))
	require.NoDirExists(t, filepath.Join(wd, "cache/19"))
	require.NoFileExists(t, stale2)
	require.NoFileExists(t, stale19)

	// Close waits for the background removal of cache/.trash.
	require.NoError(t, s.Close())
	require.NoDirExists(t, filepath.Join(wd, "cache", gitCacheTrashDir))

	require.FileExists(t, full0)
	require.FileExists(t, dirNamedShallow)
	require.FileExists(t, workerFile1)
	require.FileExists(t, nonNumeric)
	require.FileExists(t, leadingZero)
	require.FileExists(t, topFile)
}

func TestCleanupGitCaches_RemovesPreExistingTrash(t *testing.T) {
	wd := t.TempDir()
	leftover := filepath.Join(wd, "cache", gitCacheTrashDir, "old-mirror", "objects")
	require.NoError(t, os.MkdirAll(filepath.Dir(leftover), os.ModePerm))
	require.NoError(t, os.WriteFile(leftover, []byte("partial"), 0644))
	full := filepath.Join(wd, "cache/0/skia/HEAD")
	require.NoError(t, os.MkdirAll(filepath.Dir(full), os.ModePerm))
	require.NoError(t, os.WriteFile(full, []byte("ref"), 0644))

	s, err := New(context.Background(), nil, "", wd, 2, true)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	require.NoDirExists(t, filepath.Join(wd, "cache", gitCacheTrashDir))
	require.FileExists(t, full)
}

func TestCleanupGitCaches_ErrorIsNonFatal(t *testing.T) {
	wd := t.TempDir()
	// Make cache root a regular file so ReadDir fails; New should still succeed.
	cacheFile := filepath.Join(wd, "cache")
	require.NoError(t, os.WriteFile(cacheFile, []byte("not a dir"), 0644))

	s, err := New(context.Background(), nil, "", wd, 2, true)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.FileExists(t, cacheFile)
}

func TestCleanupGitCaches_SkippedWhenUseGitCacheFalse(t *testing.T) {
	wd := t.TempDir()
	shallow := filepath.Join(wd, "cache/0/skia/shallow")
	stale := filepath.Join(wd, "cache/5/skia/HEAD")
	trash := filepath.Join(wd, "cache", gitCacheTrashDir, "leftover")
	require.NoError(t, os.MkdirAll(filepath.Dir(shallow), os.ModePerm))
	require.NoError(t, os.WriteFile(shallow, []byte("abc"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), os.ModePerm))
	require.NoError(t, os.WriteFile(stale, []byte("ref"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Dir(trash), os.ModePerm))
	require.NoError(t, os.WriteFile(trash, []byte("old"), 0644))

	s, err := New(context.Background(), nil, "", wd, 2, false)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	require.FileExists(t, shallow)
	require.FileExists(t, stale)
	require.FileExists(t, trash)
}

func TestCleanupGitCaches_MissingCacheDir(t *testing.T) {
	wd := t.TempDir()
	s, err := New(context.Background(), nil, "", wd, 2, true)
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

func TestBuildGclientSyncCmd(t *testing.T) {
	postSubmit := types.RepoState{
		Repo:     "https://skia.googlesource.com/skia.git",
		Revision: "abc123",
	}
	cmd, target := buildGclientSyncCmd("vpython3", "/dt/gclient.py", postSubmit, "skia", "skia", false, true)
	require.Equal(t, "skia@abc123", target)
	require.Equal(t, []string{
		"vpython3", "-u", "/dt/gclient.py", "sync",
		"--revision", "skia@abc123",
		"--reset", "--force", "--nohooks", "--noprehooks",
		"--jobs", "8",
		"--download-topics",
	}, cmd)

	tryjob := types.RepoState{
		Repo:     "https://skia.googlesource.com/skia.git",
		Revision: "abc123",
		Patch: types.Patch{
			Server:   "https://skia-review.googlesource.com",
			Issue:    "12345",
			Patchset: "3",
		},
	}
	cmd, target = buildGclientSyncCmd("vpython3", "/dt/gclient.py", tryjob, "skia", "patchrepo", true, false)
	require.Equal(t, "patchrepo@abc123:refs/changes/45/12345/3", target)
	require.Equal(t, []string{
		"vpython3", "-u", "/dt/gclient.py", "sync",
		"--revision", "skia@abc123",
		"--reset", "--force", "--nohooks", "--noprehooks",
		"--jobs", "8",
		"--shallow",
		"--patch-ref", "patchrepo@abc123:refs/changes/45/12345/3",
	}, cmd)
}
