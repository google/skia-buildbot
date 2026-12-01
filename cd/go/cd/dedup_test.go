// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"go.skia.org/infra/go/exec"
	exec_testutils "go.skia.org/infra/go/exec/testutils"
	"go.skia.org/infra/go/gerrit"
	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/gerrit/rubberstamper"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/git/git_common"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/task_driver/go/td"
)

func TestValidateDedupTopic(t *testing.T) {
	for _, valid := range []string{
		"",
		"perfserver-prod",
		"promote_perfserver.prod/v1",
	} {
		require.NoError(t, ValidateDedupTopic(valid), "topic %q should be valid", valid)
	}

	for _, invalid := range []string{
		"has space",
		" leading",
		"trailing ",
		"   ",
		"has\ttab",
		"has\nnewline",
		"has,comma",
		"has%percent",
		`has"quote`,
		"has'singlequote",
		"has:colon",
		"has^caret",
		"has~tilde",
		"has?question",
		"has*star",
		"has[bracket",
		`has\backslash`,
		"has@{reflog",
		"has..dots",
		"trailing.",
		".leading",
		"foo.lock",
		"a//b",
		"/leading-slash",
		"trailing-slash/",
		"-leading-hyphen",
	} {
		require.Error(t, ValidateDedupTopic(invalid), "topic %q should be invalid", invalid)
	}
}

func TestParseGerritRepoURL(t *testing.T) {
	for _, tc := range []struct {
		name          string
		repoURL       string
		wantGerritURL string
		wantProject   string
		wantErr       bool
	}{
		{
			name:          "standard_dot_git",
			repoURL:       "https://skia.googlesource.com/k8s-config.git",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:          "trailing_newline_from_git_remote",
			repoURL:       "https://skia.googlesource.com/k8s-config.git\n",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:          "no_dot_git_and_trailing_slash",
			repoURL:       "https://skia.googlesource.com/k8s-config/",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:          "dot_git_with_trailing_slash",
			repoURL:       "https://skia.googlesource.com/k8s-config.git/",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:          "authenticated_a_prefix",
			repoURL:       "https://skia.googlesource.com/a/k8s-config.git",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:          "nested_project_path",
			repoURL:       "https://chromium.googlesource.com/chromium/src.git",
			wantGerritURL: "https://chromium-review.googlesource.com",
			wantProject:   "chromium/src",
		},
		{
			name:          "corp_mirror_host",
			repoURL:       "https://skia.git.corp.google.com/k8s-config.git",
			wantGerritURL: "https://skia-review.googlesource.com",
			wantProject:   "k8s-config",
		},
		{
			name:    "missing_project",
			repoURL: "https://skia.googlesource.com/",
			wantErr: true,
		},
		{
			name:    "only_auth_prefix",
			repoURL: "https://skia.googlesource.com/a/",
			wantErr: true,
		},
		{
			name:    "only_dot_git",
			repoURL: "https://skia.googlesource.com/.git",
			wantErr: true,
		},
		{
			name:    "non_googlesource_host",
			repoURL: "https://github.com/google/skia.git",
			wantErr: true,
		},
		{
			name:    "missing_scheme",
			repoURL: "skia.googlesource.com/k8s-config.git",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotGerrit, gotProject, err := ParseGerritRepoURL(tc.repoURL)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantGerritURL, gotGerrit)
			assert.Equal(t, tc.wantProject, gotProject)
		})
	}
}

func TestAppendTopicToPushTarget(t *testing.T) {
	assert.Equal(t,
		"HEAD:refs/for/main%ready,l=Auto-Submit+1,topic=perfserver-prod",
		appendTopicToPushTarget("HEAD:refs/for/main%ready,l=Auto-Submit+1", "perfserver-prod"),
	)
	assert.Equal(t,
		"HEAD:refs/for/main%topic=perfserver-prod",
		appendTopicToPushTarget("HEAD:refs/for/main", "perfserver-prod"),
	)
	assert.Equal(t,
		"HEAD:refs/for/main%topic=perfserver-prod",
		appendTopicToPushTarget("HEAD:refs/for/main%", "perfserver-prod"),
	)
	assert.Equal(t,
		"HEAD:refs/for/main%ready",
		appendTopicToPushTarget("HEAD:refs/for/main%ready", ""),
	)
}

func TestTargetBranchFromPushTarget(t *testing.T) {
	assert.Equal(t, "main", targetBranchFromPushTarget("HEAD:refs/for/main%ready,l=Auto-Submit+1"))
	assert.Equal(t, "release/v1", targetBranchFromPushTarget("HEAD:refs/for/refs/heads/release/v1%ready"))
	assert.Equal(t, "staging", targetBranchFromPushTarget("HEAD:refs/for/staging"))
	assert.Equal(t, "main", targetBranchFromPushTarget(""))
}

func TestMaybeUploadCL_Dedup(t *testing.T) {
	const (
		fakeGit          = "/path/to/fake/git"
		fakeChangeID     = "Change-Id: I1111222233334444555566667777888899990000"
		existingChangeID = "Iaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		olderChangeID    = "Ibbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		ownerEmail       = "louhi@example.com"
		project          = "k8s-config"
		topic            = "perfserver-prod"
		customTarget     = "HEAD:refs/for/main%ready,l=Auto-Submit+1,r=oncall@google.com"
	)

	setupGitCtx := func(ctx context.Context, mockExec *exec.CommandCollector) context.Context {
		ctx = git_common.WithGitFinder(ctx, func() (string, error) {
			return fakeGit, nil
		})
		mockExec.SetDelegateRun(func(_ context.Context, cmd *exec.Command) error {
			if len(cmd.Args) == 1 && cmd.Args[0] == "--version" {
				_, _ = cmd.CombinedOutput.Write([]byte("git version 2.40.0"))
				return nil
			}
			if len(cmd.Args) == 3 && cmd.Args[0] == "diff" && cmd.Args[1] == "--name-only" {
				_, _ = cmd.CombinedOutput.Write([]byte("perfserver.yml\n"))
				return nil
			}
			if len(cmd.Args) >= 1 && cmd.Args[0] == "push" {
				_, _ = cmd.CombinedOutput.Write([]byte("remote:   https://skia-review.googlesource.com/c/k8s-config/+/2002 Promote perfserver for 91216734f023 [NEW]\n"))
				return nil
			}
			return nil
		})
		ctx = td.WithExecRunFn(ctx, mockExec.Run)
		return rubberstamper.WithDeterministicChangeID(ctx, fakeChangeID)
	}

	t.Run("reuses_newest_open_cl_change_id_without_get_patch_or_full_diff", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			existingCL := &gerrit.ChangeInfo{
				Issue:    1001,
				ChangeId: existingChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Status:   gerrit.ChangeStatusNew,
			}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner("self"),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{existingCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(existingCL)).Return(existingCL, nil).Once()

			// Leave Owner empty to verify it defaults to "self".
			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\nChange-Id: " + existingChangeID},
				{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("multiple_open_cls_reuses_newest_including_issue_tiebreak_and_abandons_older_after_push", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			var events []string
			mockExec := exec.CommandCollector{}
			ctx = git_common.WithGitFinder(ctx, func() (string, error) {
				return fakeGit, nil
			})
			mockExec.SetDelegateRun(func(_ context.Context, cmd *exec.Command) error {
				switch {
				case len(cmd.Args) == 1 && cmd.Args[0] == "--version":
					_, _ = cmd.CombinedOutput.Write([]byte("git version 2.40.0"))
				case len(cmd.Args) == 3 && cmd.Args[0] == "diff" && cmd.Args[1] == "--name-only":
					_, _ = cmd.CombinedOutput.Write([]byte("perfserver.yml\n"))
				case len(cmd.Args) >= 1 && cmd.Args[0] == "push":
					events = append(events, "push")
					_, _ = cmd.CombinedOutput.Write([]byte("remote:   https://skia-review.googlesource.com/c/k8s-config/+/1002 Promote perfserver for 91216734f023\n"))
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mockExec.Run)
			ctx = rubberstamper.WithDeterministicChangeID(ctx, fakeChangeID)

			g := gerrit_mocks.NewGerritInterface(t)
			ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			olderCL := &gerrit.ChangeInfo{
				Issue:    1001,
				ChangeId: olderChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  ts,
				Status:   gerrit.ChangeStatusNew,
			}
			newerCL := &gerrit.ChangeInfo{
				Issue:    1002,
				ChangeId: existingChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  ts,
				Status:   gerrit.ChangeStatusNew,
			}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{olderCL, newerCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerCL)).Return(newerCL, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(olderCL, nil).Once()
			g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Once()
			g.On("Abandon", testutils.AnyContext, olderCL, "Superseded by https://skia-review.googlesource.com/c/k8s-config/+/1002 for topic perfserver-prod.").Run(func(_ mock.Arguments) {
				events = append(events, "abandon")
			}).Return(nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"push", "abandon"}, events)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\nChange-Id: " + existingChangeID},
				{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("push_failure_does_not_abandon_duplicate_open_cl", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = git_common.WithGitFinder(ctx, func() (string, error) {
				return fakeGit, nil
			})
			mockExec.SetDelegateRun(func(_ context.Context, cmd *exec.Command) error {
				switch {
				case len(cmd.Args) == 1 && cmd.Args[0] == "--version":
					_, _ = cmd.CombinedOutput.Write([]byte("git version 2.40.0"))
				case len(cmd.Args) == 3 && cmd.Args[0] == "diff" && cmd.Args[1] == "--name-only":
					_, _ = cmd.CombinedOutput.Write([]byte("perfserver.yml\n"))
				case len(cmd.Args) >= 1 && cmd.Args[0] == "push":
					return errors.New("push failed")
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mockExec.Run)
			ctx = rubberstamper.WithDeterministicChangeID(ctx, fakeChangeID)

			g := gerrit_mocks.NewGerritInterface(t)
			olderCL := &gerrit.ChangeInfo{
				Issue:    1001,
				ChangeId: olderChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			newerCL := &gerrit.ChangeInfo{
				Issue:    1002,
				ChangeId: existingChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{olderCL, newerCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerCL)).Return(newerCL, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(olderCL, nil).Once()
			// Abandon must NOT be called if git push fails.

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "push failed")
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("no_new_changes_push_error_is_non_fatal_when_reusing_cl_and_abandons_duplicates", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = git_common.WithGitFinder(ctx, func() (string, error) {
				return fakeGit, nil
			})
			mockExec.SetDelegateRun(func(_ context.Context, cmd *exec.Command) error {
				switch {
				case len(cmd.Args) == 1 && cmd.Args[0] == "--version":
					_, _ = cmd.CombinedOutput.Write([]byte("git version 2.40.0"))
				case len(cmd.Args) == 3 && cmd.Args[0] == "diff" && cmd.Args[1] == "--name-only":
					_, _ = cmd.CombinedOutput.Write([]byte("perfserver.yml\n"))
				case len(cmd.Args) >= 1 && cmd.Args[0] == "push":
					_, _ = cmd.CombinedOutput.Write([]byte(" ! [remote rejected] HEAD -> refs/for/main (no new changes)\n"))
					return errors.New("exit status 1")
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mockExec.Run)
			ctx = rubberstamper.WithDeterministicChangeID(ctx, fakeChangeID)

			g := gerrit_mocks.NewGerritInterface(t)
			olderCL := &gerrit.ChangeInfo{
				Issue:    1001,
				ChangeId: olderChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			newerCL := &gerrit.ChangeInfo{
				Issue:    1002,
				ChangeId: existingChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{olderCL, newerCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerCL)).Return(newerCL, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(olderCL, nil).Once()
			g.On("Url", int64(1002)).Return("https://skia-review.googlesource.com/c/1002").Once()
			g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Once()
			g.On("Abandon", testutils.AnyContext, olderCL, "Superseded by https://skia-review.googlesource.com/c/1002 for topic perfserver-prod.").Return(nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\nChange-Id: " + existingChangeID},
				{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("no_new_changes_push_error_without_reused_cl_returns_error", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = git_common.WithGitFinder(ctx, func() (string, error) {
				return fakeGit, nil
			})
			mockExec.SetDelegateRun(func(_ context.Context, cmd *exec.Command) error {
				switch {
				case len(cmd.Args) == 1 && cmd.Args[0] == "--version":
					_, _ = cmd.CombinedOutput.Write([]byte("git version 2.40.0"))
				case len(cmd.Args) == 3 && cmd.Args[0] == "diff" && cmd.Args[1] == "--name-only":
					_, _ = cmd.CombinedOutput.Write([]byte("perfserver.yml\n"))
				case len(cmd.Args) >= 1 && cmd.Args[0] == "push":
					_, _ = cmd.CombinedOutput.Write([]byte(" ! [remote rejected] HEAD -> refs/for/main (no new changes)\n"))
					return errors.New("exit status 1")
				}
				return nil
			})
			ctx = td.WithExecRunFn(ctx, mockExec.Run)
			ctx = rubberstamper.WithDeterministicChangeID(ctx, fakeChangeID)

			g := gerrit_mocks.NewGerritInterface(t)
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return(nil, nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "(no new changes)")
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("empty_change_id_candidate_is_not_reused_and_is_abandoned", func(t *testing.T) {
		t.Run("falls_back_to_next_open_cl_with_change_id", func(t *testing.T) {
			res := td.RunTestSteps(t, false, func(ctx context.Context) error {
				mockExec := exec.CommandCollector{}
				ctx = setupGitCtx(ctx, &mockExec)

				g := gerrit_mocks.NewGerritInterface(t)
				newerNoChangeID := &gerrit.ChangeInfo{
					Issue:   1002,
					Project: project,
					Branch:  git.MainBranch,
					Topic:   topic,
					Created: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
					Status:  gerrit.ChangeStatusNew,
				}
				olderWithChangeID := &gerrit.ChangeInfo{
					Issue:    1001,
					ChangeId: existingChangeID,
					Project:  project,
					Branch:   git.MainBranch,
					Topic:    topic,
					Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
					Status:   gerrit.ChangeStatusNew,
				}
				g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
					gerrit.SearchOwner(ownerEmail),
					gerrit.SearchProject(project),
					gerrit.SearchBranch(git.MainBranch),
					gerrit.SearchTopic(topic),
					gerrit.SearchStatus(gerrit.ChangeStatusOpen),
				).Return([]*gerrit.ChangeInfo{olderWithChangeID, newerNoChangeID}, nil).Once()
				g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerNoChangeID)).Return(newerNoChangeID, nil).Once()
				g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderWithChangeID)).Return(olderWithChangeID, nil).Once()
				g.On("Url", int64(1002)).Return("https://skia-review.googlesource.com/c/1002").Once()
				g.On("Abandon", testutils.AnyContext, newerNoChangeID, "Superseded by https://skia-review.googlesource.com/c/k8s-config/+/2002 for topic perfserver-prod.").Return(nil).Once()

				err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
					Gerrit:  g,
					Owner:   ownerEmail,
					Project: project,
					Topic:   topic,
				})
				require.NoError(t, err)

				exec_testutils.AssertCommandsMatch(t, [][]string{
					{fakeGit, "--version"},
					{fakeGit, "diff", "--name-only", "HEAD"},
					{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\nChange-Id: " + existingChangeID},
					{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
				}, mockExec.Commands())
				return nil
			})
			require.Empty(t, res.Errors)
			require.Empty(t, res.Exceptions)
		})

		t.Run("falls_back_to_random_change_id_when_none_have_change_id", func(t *testing.T) {
			res := td.RunTestSteps(t, false, func(ctx context.Context) error {
				mockExec := exec.CommandCollector{}
				ctx = setupGitCtx(ctx, &mockExec)

				g := gerrit_mocks.NewGerritInterface(t)
				noChangeIDCL := &gerrit.ChangeInfo{
					Issue:   1001,
					Project: project,
					Branch:  git.MainBranch,
					Topic:   topic,
					Status:  gerrit.ChangeStatusNew,
				}
				g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
					gerrit.SearchOwner(ownerEmail),
					gerrit.SearchProject(project),
					gerrit.SearchBranch(git.MainBranch),
					gerrit.SearchTopic(topic),
					gerrit.SearchStatus(gerrit.ChangeStatusOpen),
				).Return([]*gerrit.ChangeInfo{noChangeIDCL}, nil).Once()
				g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(noChangeIDCL)).Return(noChangeIDCL, nil).Once()
				g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Once()
				g.On("Abandon", testutils.AnyContext, noChangeIDCL, "Superseded by https://skia-review.googlesource.com/c/k8s-config/+/2002 for topic perfserver-prod.").Return(nil).Once()

				err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
					Gerrit:  g,
					Owner:   ownerEmail,
					Project: project,
					Topic:   topic,
				})
				require.NoError(t, err)

				exec_testutils.AssertCommandsMatch(t, [][]string{
					{fakeGit, "--version"},
					{fakeGit, "diff", "--name-only", "HEAD"},
					{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
					{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
				}, mockExec.Commands())
				return nil
			})
			require.Empty(t, res.Errors)
			require.Empty(t, res.Exceptions)
		})
	})

	t.Run("stale_search_index_closed_cl_is_skipped", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			// Search returns an open CL due to search index lag, but GetChange reveals it is already abandoned.
			staleSearchCL := &gerrit.ChangeInfo{Issue: 1001, ChangeId: existingChangeID, Project: project, Branch: git.MainBranch, Topic: topic, Status: gerrit.ChangeStatusNew}
			abandonedCL := &gerrit.ChangeInfo{Issue: 1001, ChangeId: existingChangeID, Project: project, Branch: git.MainBranch, Topic: topic, Status: gerrit.ChangeStatusAbandoned}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{staleSearchCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(staleSearchCL)).Return(abandonedCL, nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
				{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("abandon_already_closed_409_is_non_fatal", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			abandonErr  string
			needsLookup bool
			finalStatus string
		}{
			{
				name:       "change_is_abandoned_message",
				abandonErr: "Got status 409 Conflict (409); response:\nchange is abandoned",
			},
			{
				name:       "change_is_merged_message",
				abandonErr: "Got status 409 Conflict (409); response:\nchange is merged",
			},
			{
				name:        "generic_409_confirmed_closed_via_get_change",
				abandonErr:  "Got status 409 Conflict (409); response:\nconflict",
				needsLookup: true,
				finalStatus: gerrit.ChangeStatusMerged,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := td.RunTestSteps(t, false, func(ctx context.Context) error {
					mockExec := exec.CommandCollector{}
					ctx = setupGitCtx(ctx, &mockExec)

					g := gerrit_mocks.NewGerritInterface(t)
					olderCL := &gerrit.ChangeInfo{
						Issue:    1001,
						ChangeId: olderChangeID,
						Project:  project,
						Branch:   git.MainBranch,
						Topic:    topic,
						Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
						Status:   gerrit.ChangeStatusNew,
					}
					newerCL := &gerrit.ChangeInfo{
						Issue:    1002,
						ChangeId: existingChangeID,
						Project:  project,
						Branch:   git.MainBranch,
						Topic:    topic,
						Created:  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
						Status:   gerrit.ChangeStatusNew,
					}
					g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
						gerrit.SearchOwner(ownerEmail),
						gerrit.SearchProject(project),
						gerrit.SearchBranch(git.MainBranch),
						gerrit.SearchTopic(topic),
						gerrit.SearchStatus(gerrit.ChangeStatusOpen),
					).Return([]*gerrit.ChangeInfo{olderCL, newerCL}, nil).Once()
					g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerCL)).Return(newerCL, nil).Once()
					g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(olderCL, nil).Once()
					g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Maybe()
					g.On("Abandon", testutils.AnyContext, olderCL, mock.Anything).Return(errors.New(tc.abandonErr)).Once()
					if tc.needsLookup {
						g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(&gerrit.ChangeInfo{
							Issue:   1001,
							Project: project,
							Status:  tc.finalStatus,
						}, nil).Once()
					}

					err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
						Gerrit:  g,
						Owner:   ownerEmail,
						Project: project,
						Topic:   topic,
					})
					require.NoError(t, err)
					return nil
				})
				require.Empty(t, res.Errors)
				require.Empty(t, res.Exceptions)
			})
		}
	})

	t.Run("abandon_non_409_error_returns_error", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			olderCL := &gerrit.ChangeInfo{
				Issue:    1001,
				ChangeId: olderChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			newerCL := &gerrit.ChangeInfo{
				Issue:    1002,
				ChangeId: existingChangeID,
				Project:  project,
				Branch:   git.MainBranch,
				Topic:    topic,
				Created:  time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				Status:   gerrit.ChangeStatusNew,
			}
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return([]*gerrit.ChangeInfo{olderCL, newerCL}, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(newerCL)).Return(newerCL, nil).Once()
			g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(olderCL)).Return(olderCL, nil).Once()
			g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Once()
			g.On("Abandon", testutils.AnyContext, olderCL, mock.Anything).Return(errors.New("Got status 500 Internal Server Error (500)")).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "abandoning superseded CL 1001")
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("empty_push_target_defaults_to_rubberstamper_with_topic", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner("self"),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return(nil, nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", "", &CLDedupOptions{
				Gerrit:  g,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
				{fakeGit, "push", "origin", rubberstamper.PushRequestAutoSubmit + ",topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("custom_branch_in_push_target_used_for_search", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner("self"),
				gerrit.SearchProject(project),
				gerrit.SearchBranch("release/v1"),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return(nil, nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", "HEAD:refs/for/refs/heads/release/v1%ready", &CLDedupOptions{
				Gerrit:  g,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
				{fakeGit, "push", "origin", "HEAD:refs/for/refs/heads/release/v1%ready,topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("incomplete_dedup_options_returns_validation_error", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts *CLDedupOptions
		}{
			{
				name: "nil_gerrit",
				opts: &CLDedupOptions{Project: project, Topic: topic},
			},
			{
				name: "empty_project",
				opts: &CLDedupOptions{Gerrit: gerrit_mocks.NewGerritInterface(t), Topic: topic},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := td.RunTestSteps(t, false, func(ctx context.Context) error {
					mockExec := exec.CommandCollector{}
					ctx = setupGitCtx(ctx, &mockExec)

					err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, tc.opts)
					require.Error(t, err)
					assert.Empty(t, mockExec.Commands())
					return nil
				})
				require.Empty(t, res.Errors)
				require.Empty(t, res.Exceptions)
			})
		}
	})

	t.Run("no_open_cls_pushes_with_topic", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return(nil, nil).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", "HEAD:refs/for/main", &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
				{fakeGit, "push", "origin", "HEAD:refs/for/main%topic=" + topic},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("empty_dedup_topic_does_not_call_gerrit", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			// No expectations registered on g; any unexpected Gerrit call fails the test.
			g := gerrit_mocks.NewGerritInterface(t)

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   "",
			})
			require.NoError(t, err)

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
				{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
				{fakeGit, "push", "origin", customTarget},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("invalid_dedup_topic_returns_validation_error", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   "bad,topic",
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid dedup topic")
			assert.Empty(t, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("gerrit_search_error_prevents_commit_and_push", func(t *testing.T) {
		res := td.RunTestSteps(t, false, func(ctx context.Context) error {
			mockExec := exec.CommandCollector{}
			ctx = setupGitCtx(ctx, &mockExec)

			g := gerrit_mocks.NewGerritInterface(t)
			g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
				gerrit.SearchOwner(ownerEmail),
				gerrit.SearchProject(project),
				gerrit.SearchBranch(git.MainBranch),
				gerrit.SearchTopic(topic),
				gerrit.SearchStatus(gerrit.ChangeStatusOpen),
			).Return(nil, errors.New("gerrit unavailable")).Once()

			err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
				Gerrit:  g,
				Owner:   ownerEmail,
				Project: project,
				Topic:   topic,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "gerrit unavailable")

			exec_testutils.AssertCommandsMatch(t, [][]string{
				{fakeGit, "--version"},
				{fakeGit, "diff", "--name-only", "HEAD"},
			}, mockExec.Commands())
			return nil
		})
		require.Empty(t, res.Errors)
		require.Empty(t, res.Exceptions)
	})

	t.Run("stale_search_index_changed_topic_or_branch_is_skipped", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			details *gerrit.ChangeInfo
		}{
			{
				name: "changed_topic",
				details: &gerrit.ChangeInfo{
					Issue:    1001,
					ChangeId: existingChangeID,
					Project:  project,
					Branch:   git.MainBranch,
					Topic:    "other-topic",
					Status:   gerrit.ChangeStatusNew,
				},
			},
			{
				name: "changed_branch",
				details: &gerrit.ChangeInfo{
					Issue:    1001,
					ChangeId: existingChangeID,
					Project:  project,
					Branch:   "release/v1",
					Topic:    topic,
					Status:   gerrit.ChangeStatusNew,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := td.RunTestSteps(t, false, func(ctx context.Context) error {
					mockExec := exec.CommandCollector{}
					ctx = setupGitCtx(ctx, &mockExec)

					g := gerrit_mocks.NewGerritInterface(t)
					staleSearchCL := &gerrit.ChangeInfo{
						Issue:    1001,
						ChangeId: existingChangeID,
						Project:  project,
						Branch:   git.MainBranch,
						Topic:    topic,
						Status:   gerrit.ChangeStatusNew,
					}
					g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
						gerrit.SearchOwner(ownerEmail),
						gerrit.SearchProject(project),
						gerrit.SearchBranch(git.MainBranch),
						gerrit.SearchTopic(topic),
						gerrit.SearchStatus(gerrit.ChangeStatusOpen),
					).Return([]*gerrit.ChangeInfo{staleSearchCL}, nil).Once()
					g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(staleSearchCL)).Return(tc.details, nil).Once()

					err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
						Gerrit:  g,
						Owner:   ownerEmail,
						Project: project,
						Topic:   topic,
					})
					require.NoError(t, err)

					exec_testutils.AssertCommandsMatch(t, [][]string{
						{fakeGit, "--version"},
						{fakeGit, "diff", "--name-only", "HEAD"},
						{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
						{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
					}, mockExec.Commands())
					return nil
				})
				require.Empty(t, res.Errors)
				require.Empty(t, res.Exceptions)
			})
		}
	})

	t.Run("get_change_not_found_is_skipped_while_other_errors_fail", func(t *testing.T) {
		t.Run("not_found_skipped", func(t *testing.T) {
			res := td.RunTestSteps(t, false, func(ctx context.Context) error {
				mockExec := exec.CommandCollector{}
				ctx = setupGitCtx(ctx, &mockExec)

				g := gerrit_mocks.NewGerritInterface(t)
				deletedCL := &gerrit.ChangeInfo{
					Issue:    1001,
					ChangeId: existingChangeID,
					Project:  project,
					Branch:   git.MainBranch,
					Topic:    topic,
					Status:   gerrit.ChangeStatusNew,
				}
				g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
					gerrit.SearchOwner(ownerEmail),
					gerrit.SearchProject(project),
					gerrit.SearchBranch(git.MainBranch),
					gerrit.SearchTopic(topic),
					gerrit.SearchStatus(gerrit.ChangeStatusOpen),
				).Return([]*gerrit.ChangeInfo{deletedCL}, nil).Once()
				g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(deletedCL)).Return(nil, gerrit.ErrNotFound).Once()

				err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
					Gerrit:  g,
					Owner:   ownerEmail,
					Project: project,
					Topic:   topic,
				})
				require.NoError(t, err)

				exec_testutils.AssertCommandsMatch(t, [][]string{
					{fakeGit, "--version"},
					{fakeGit, "diff", "--name-only", "HEAD"},
					{fakeGit, "commit", "-a", "-m", "Promote perfserver\n\n" + fakeChangeID},
					{fakeGit, "push", "origin", customTarget + ",topic=" + topic},
				}, mockExec.Commands())
				return nil
			})
			require.Empty(t, res.Errors)
			require.Empty(t, res.Exceptions)
		})

		t.Run("other_error_fails", func(t *testing.T) {
			res := td.RunTestSteps(t, false, func(ctx context.Context) error {
				mockExec := exec.CommandCollector{}
				ctx = setupGitCtx(ctx, &mockExec)

				g := gerrit_mocks.NewGerritInterface(t)
				cl := &gerrit.ChangeInfo{
					Issue:    1001,
					ChangeId: existingChangeID,
					Project:  project,
					Branch:   git.MainBranch,
					Topic:    topic,
					Status:   gerrit.ChangeStatusNew,
				}
				g.On("Search", testutils.AnyContext, dedupSearchLimit, false,
					gerrit.SearchOwner(ownerEmail),
					gerrit.SearchProject(project),
					gerrit.SearchBranch(git.MainBranch),
					gerrit.SearchTopic(topic),
					gerrit.SearchStatus(gerrit.ChangeStatusOpen),
				).Return([]*gerrit.ChangeInfo{cl}, nil).Once()
				g.On("GetChange", testutils.AnyContext, gerrit.FullChangeId(cl)).Return(nil, errors.New("gerrit 500")).Once()

				err := MaybeUploadCL(ctx, "/tmp/checkout", "Promote perfserver", "", "", "", "", "", customTarget, &CLDedupOptions{
					Gerrit:  g,
					Owner:   ownerEmail,
					Project: project,
					Topic:   topic,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "gerrit 500")

				exec_testutils.AssertCommandsMatch(t, [][]string{
					{fakeGit, "--version"},
					{fakeGit, "diff", "--name-only", "HEAD"},
				}, mockExec.Commands())
				return nil
			})
			require.Empty(t, res.Errors)
			require.Empty(t, res.Exceptions)
		})
	})
}

func TestAbandonSupersededCLs_ContinuesAfterErrorAndJoinsFailures(t *testing.T) {
	ctx := context.Background()
	g := gerrit_mocks.NewGerritInterface(t)
	cl1 := &gerrit.ChangeInfo{Issue: 1001, Project: "k8s-config", Status: gerrit.ChangeStatusNew}
	cl2 := &gerrit.ChangeInfo{Issue: 1002, Project: "k8s-config", Status: gerrit.ChangeStatusNew}
	cl3 := &gerrit.ChangeInfo{Issue: 1003, Project: "k8s-config", Status: gerrit.ChangeStatusNew}
	const msg = "Superseded by newer CL."

	g.On("Url", int64(1001)).Return("https://skia-review.googlesource.com/c/1001").Once()
	g.On("Url", int64(1002)).Return("https://skia-review.googlesource.com/c/1002").Once()
	g.On("Url", int64(1003)).Return("https://skia-review.googlesource.com/c/1003").Once()
	g.On("Abandon", testutils.AnyContext, cl1, msg).Return(errors.New("Got status 500 Internal Server Error (500)")).Once()
	g.On("Abandon", testutils.AnyContext, cl2, msg).Return(nil).Once()
	g.On("Abandon", testutils.AnyContext, cl3, msg).Return(errors.New("Got status 503 Service Unavailable (503)")).Once()

	err := abandonSupersededCLs(ctx, g, []*gerrit.ChangeInfo{cl1, cl2, cl3}, msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "abandoning superseded CL 1001")
	assert.Contains(t, err.Error(), "abandoning superseded CL 1003")
}
