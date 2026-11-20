// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package gitiles_common

import (
	"errors"
	"testing"

	lru "github.com/hashicorp/golang-lru"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/go/depot_tools/deps_parser"
	"go.skia.org/infra/go/git"
	gitiles_mocks "go.skia.org/infra/go/gitiles/mocks"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/go/vcsinfo"
)

const (
	testRepoURL = "https://example.googlesource.com/repo.git"
	testDepID   = "https://example.googlesource.com/dep.git"
	testHash1   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHash2   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testHash3   = "cccccccccccccccccccccccccccccccccccccccc"
	testDepRev1 = "1111111111111111111111111111111111111111"
	testDepRev2 = "2222222222222222222222222222222222222222"
)

func testGitilesConfigWithDeps() *config.GitilesConfig {
	return &config.GitilesConfig{
		Branch:  git.MainBranch,
		RepoUrl: testRepoURL,
		Dependencies: []*config.VersionFileConfig{
			{
				Id: testDepID,
				File: []*config.VersionFileConfig_File{
					{Path: deps_parser.DepsFileName},
				},
			},
		},
	}
}

func makeDepsFile(depRev string) []byte {
	return []byte(`deps = { "dep": "` + testDepID + `@` + depRev + `" }`)
}

func TestGetPinnedRevs_CachesFullCommitHash(t *testing.T) {
	mockRepo := &gitiles_mocks.GitilesRepo{}
	repo, err := NewGitilesRepo(t.Context(), testGitilesConfigWithDeps(), mockRepo)
	require.NoError(t, err)

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(makeDepsFile(testDepRev1), nil).Once()

	deps1, err := repo.GetPinnedRevs(t.Context(), testHash1)
	require.NoError(t, err)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, deps1)

	// Mutate the returned map to ensure the cached copy is isolated.
	deps1[testDepID] = "mutated"

	deps2, err := repo.GetPinnedRevs(t.Context(), testHash1)
	require.NoError(t, err)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, deps2)
	mockRepo.AssertExpectations(t)
}

func TestGetPinnedRevs_DoesNotCacheNonCommitHashRefs(t *testing.T) {
	mockRepo := &gitiles_mocks.GitilesRepo{}
	repo, err := NewGitilesRepo(t.Context(), testGitilesConfigWithDeps(), mockRepo)
	require.NoError(t, err)

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, git.MainBranch).Return(makeDepsFile(testDepRev1), nil).Once()
	deps1, err := repo.GetPinnedRevs(t.Context(), git.MainBranch)
	require.NoError(t, err)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, deps1)

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, git.MainBranch).Return(makeDepsFile(testDepRev2), nil).Once()
	deps2, err := repo.GetPinnedRevs(t.Context(), git.MainBranch)
	require.NoError(t, err)
	require.Equal(t, map[string]string{testDepID: testDepRev2}, deps2)
	mockRepo.AssertExpectations(t)
}

func TestGetPinnedRevs_DoesNotCacheErrors(t *testing.T) {
	mockRepo := &gitiles_mocks.GitilesRepo{}
	repo, err := NewGitilesRepo(t.Context(), testGitilesConfigWithDeps(), mockRepo)
	require.NoError(t, err)

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(nil, errors.New("transient error")).Once()
	_, err = repo.GetPinnedRevs(t.Context(), testHash1)
	require.Error(t, err)

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(makeDepsFile(testDepRev1), nil).Once()
	deps, err := repo.GetPinnedRevs(t.Context(), testHash1)
	require.NoError(t, err)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, deps)
	mockRepo.AssertExpectations(t)
}

func TestGetPinnedRevs_LRUEviction(t *testing.T) {
	mockRepo := &gitiles_mocks.GitilesRepo{}
	repo, err := NewGitilesRepo(t.Context(), testGitilesConfigWithDeps(), mockRepo)
	require.NoError(t, err)

	smallCache, err := lru.New(2)
	require.NoError(t, err)
	repo.pinnedRevsCache = smallCache

	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(makeDepsFile(testDepRev1), nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash2).Return(makeDepsFile(testDepRev2), nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash3).Return(makeDepsFile(testDepRev1), nil).Once()

	_, err = repo.GetPinnedRevs(t.Context(), testHash1)
	require.NoError(t, err)
	_, err = repo.GetPinnedRevs(t.Context(), testHash2)
	require.NoError(t, err)
	// Accessing hash3 evicts hash1 (least recently used).
	_, err = repo.GetPinnedRevs(t.Context(), testHash3)
	require.NoError(t, err)

	// hash2 is still cached; hash1 must be fetched again.
	_, err = repo.GetPinnedRevs(t.Context(), testHash2)
	require.NoError(t, err)
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(makeDepsFile(testDepRev1), nil).Once()
	_, err = repo.GetPinnedRevs(t.Context(), testHash1)
	require.NoError(t, err)
	mockRepo.AssertExpectations(t)
}

func TestGetRevision_CachesDetailsByFullCommitHash(t *testing.T) {
	mockRepo := &gitiles_mocks.GitilesRepo{}
	mockRepo.On("URL").Return(testRepoURL)
	repo, err := NewGitilesRepo(t.Context(), testGitilesConfigWithDeps(), mockRepo)
	require.NoError(t, err)

	commit1 := &vcsinfo.LongCommit{
		ShortCommit: &vcsinfo.ShortCommit{Hash: testHash1, Subject: "commit 1"},
	}
	commit2 := &vcsinfo.LongCommit{
		ShortCommit: &vcsinfo.ShortCommit{Hash: testHash2, Subject: "commit 2"},
	}

	// Branch lookup is never served from cache, but populates the cache for the resolved hash.
	mockRepo.On("Details", testutils.AnyContext, git.MainBranch).Return(commit1, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash1).Return(makeDepsFile(testDepRev1), nil).Once()
	rev, err := repo.GetRevision(t.Context(), git.MainBranch)
	require.NoError(t, err)
	require.Equal(t, testHash1, rev.Id)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, rev.Dependencies)

	// Subsequent lookup by commit hash hits both detailsCache and pinnedRevsCache.
	rev2, err := repo.GetRevision(t.Context(), testHash1)
	require.NoError(t, err)
	require.Equal(t, testHash1, rev2.Id)
	require.Equal(t, map[string]string{testDepID: testDepRev1}, rev2.Dependencies)

	// Subsequent branch lookup still fetches fresh commit details from Gitiles.
	mockRepo.On("Details", testutils.AnyContext, git.MainBranch).Return(commit2, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, deps_parser.DepsFileName, testHash2).Return(makeDepsFile(testDepRev2), nil).Once()
	rev3, err := repo.GetRevision(t.Context(), git.MainBranch)
	require.NoError(t, err)
	require.Equal(t, testHash2, rev3.Id)
	require.Equal(t, map[string]string{testDepID: testDepRev2}, rev3.Dependencies)
	mockRepo.AssertExpectations(t)
}
