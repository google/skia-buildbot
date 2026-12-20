// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package roller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/codereview"
	"go.skia.org/infra/autoroll/go/commit_msg"
	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/autoroll/go/manual"
	manual_mocks "go.skia.org/infra/autoroll/go/manual/mocks"
	"go.skia.org/infra/autoroll/go/modes"
	modes_mocks "go.skia.org/infra/autoroll/go/modes/mocks"
	arb_notifier "go.skia.org/infra/autoroll/go/notifier"
	"go.skia.org/infra/autoroll/go/recent_rolls"
	recent_rolls_mocks "go.skia.org/infra/autoroll/go/recent_rolls/mocks"
	"go.skia.org/infra/autoroll/go/repo_manager"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/autoroll/go/roller_cleanup"
	roller_cleanup_mocks "go.skia.org/infra/autoroll/go/roller_cleanup/mocks"
	"go.skia.org/infra/autoroll/go/state_machine"
	"go.skia.org/infra/autoroll/go/status"
	"go.skia.org/infra/autoroll/go/strategy"
	strategy_mocks "go.skia.org/infra/autoroll/go/strategy/mocks"
	unthrottle_mocks "go.skia.org/infra/autoroll/go/unthrottle/mocks"
	"go.skia.org/infra/go/depot_tools"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/gcs"
	"go.skia.org/infra/go/gcs/mem_gcsclient"
	"go.skia.org/infra/go/gerrit"
	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	"go.skia.org/infra/go/git/git_common"
	"go.skia.org/infra/go/github"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/mockhttpclient"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/testutils"
)

func TestAutoRollerRolledPast(t *testing.T) {

	ctx := context.Background()
	r := &AutoRoller{}
	rev := func(id string) *revision.Revision {
		return &revision.Revision{Id: id}
	}
	r.lastRollRev = rev("0")
	r.nextRollRev = rev("1") // Pretend we're configured to roll one rev at a time.
	r.tipRev = rev("5")
	r.notRolledRevs = []*revision.Revision{
		rev("5"),
		rev("4"),
		rev("3"),
		rev("2"),
		rev("1"),
	}

	check := func(id string, expect bool) {
		got, err := r.RolledPast(ctx, &revision.Revision{Id: id})
		require.NoError(t, err)
		require.Equal(t, expect, got)
	}

	check("0", true)              // lastRollRev
	check("1", false)             // nextRollRev
	check("2", false)             // notRolledRev
	check("3", false)             // notRolledRev
	check("4", false)             // notRolledRev
	check("5", false)             // tipRev
	check("some other rev", true) // everything else
}

func TestDeleteCheckoutAndExit(t *testing.T) {
	// Create some files and directories to be deleted. Include both normal and
	// hidden files and dirs, with nested files.
	tmp := t.TempDir()
	dirs := []string{
		filepath.Join(tmp, ".hiddendir"),
		filepath.Join(tmp, "normaldir"),
	}
	files := []string{
		filepath.Join(tmp, ".hiddenfile"),
		filepath.Join(tmp, "normalfile"),
		filepath.Join(tmp, ".hiddendir", "nested"),
		filepath.Join(tmp, "normaldir", "nested"),
	}
	for _, dir := range dirs {
		require.NoError(t, os.MkdirAll(dir, os.ModePerm))
	}
	for _, file := range files {
		require.NoError(t, os.WriteFile(file, []byte("blahblah"), os.ModePerm))
	}

	// Create the roller.
	mockCleanup := &roller_cleanup_mocks.DB{}
	r := &AutoRoller{
		cleanup: mockCleanup,
		roller:  "my-roller",
		workdir: tmp,
	}
	ts := time.Unix(1715005596, 0) // Arbitrary timestamp.
	nowProvider := func() time.Time {
		return ts
	}
	ctx := context.WithValue(context.Background(), now.ContextKey, now.NowProvider(nowProvider))

	// Mock the request to clear the needs-cleanup bit.
	mockCleanup.On("RequestCleanup", ctx, &roller_cleanup.CleanupRequest{
		RollerID:      r.roller,
		NeedsCleanup:  false,
		User:          r.roller,
		Timestamp:     ts,
		Justification: "Deleted local data",
	}).Return(nil)

	// DeleteLocalData.
	require.NoError(t, r.DeleteLocalData(ctx))

	// Ensure that tmp still exists (for most rollers this is a mounted
	// directory which we cannot delete) but is empty.
	st, err := os.Stat(tmp)
	require.NoError(t, err)
	require.True(t, st.IsDir())

	// Use os.Stat for each of the listed files and directories rather than
	// os.ReadDir, just in case that doesn't return the hidden files and dirs.
	for _, dir := range dirs {
		_, err := os.Stat(dir)
		require.True(t, os.IsNotExist(err))
	}
	for _, file := range files {
		_, err := os.Stat(file)
		require.True(t, os.IsNotExist(err))
	}
}

func TestRepoManagerInitFailed(t *testing.T) {
	// Ensure that we delete local data when repo manager creation fails.
	gerritConfig := &config.GerritConfig{
		Url:     "fake.gerrit.url",
		Project: "fake-gerrit-project",
	}
	cfg := &config.Config{
		RollerName:        "fake-roller",
		ChildDisplayName:  "child",
		ParentDisplayName: "parent",
		ParentWaterfall:   "fake",
		OwnerPrimary:      "me",
		OwnerSecondary:    "you",
		Contacts:          []string{"me@google.com"},
		ServiceAccount:    "fake-service-account@",
		Reviewer:          []string{"me@google.com"},
		CommitMsg:         &config.CommitMsgConfig{},
		CodeReview: &config.Config_Gerrit{
			Gerrit: gerritConfig,
		},
		Kubernetes: &config.KubernetesConfig{
			Cpu:    "1",
			Disk:   "128",
			Memory: "1",
			Image:  "fake-docker-image",
		},
		RepoManager: &config.Config_ParentChildRepoManager{
			ParentChildRepoManager: &config.ParentChildRepoManagerConfig{
				Parent: &config.ParentChildRepoManagerConfig_DepsLocalGerritParent{
					DepsLocalGerritParent: &config.DEPSLocalGerritParentConfig{
						DepsLocal: &config.DEPSLocalParentConfig{
							GitCheckout: &config.GitCheckoutParentConfig{
								GitCheckout: &config.GitCheckoutConfig{
									Branch:  "main",
									RepoUrl: "fake.parent.url",
								},
								Dep: &config.DependencyConfig{
									Primary: &config.VersionFileConfig{
										Id: "fake.child.url",
										File: []*config.VersionFileConfig_File{
											{
												Path: "DEPS",
											},
										},
									},
								},
							},
						},
						Gerrit: gerritConfig,
					},
				},
				Child: &config.ParentChildRepoManagerConfig_GitCheckoutChild{
					GitCheckoutChild: &config.GitCheckoutChildConfig{
						GitCheckout: &config.GitCheckoutConfig{
							Branch:  "main",
							RepoUrl: "fake.child.url",
						},
					},
				},
			},
		},
	}
	urlmock := mockhttpclient.NewURLMock()
	httpClient := urlmock.Client()
	chatbotCfgReader := func() string { return "" }
	gerritClient := &gerrit_mocks.GerritInterface{}
	githubClient := (*github.GitHub)(nil)
	workdir := t.TempDir()
	serverURL := ""
	gcsClient := gcs.GCSClient(nil)
	rollerName := cfg.RollerName
	local := true
	statusDB := status.DB(nil)
	manualRollDB := manual.DB(nil)
	cleanupDB := &roller_cleanup_mocks.DB{}

	// Set up mocks.
	nowProvider := func() time.Time {
		return time.Unix(1729524544, 0) // Arbitrary timestamp.
	}
	gitPath := "/path/to/fake/git"
	ctx := context.Background()
	ctx = git_common.WithGitFinder(ctx, func() (string, error) {
		return gitPath, nil
	})
	ctx = exec.NewContext(ctx, func(ctx context.Context, cmd *exec.Command) error {
		// Mocks needed for git_common.FindGit.
		if err := git_common.MocksForFindGit(ctx, cmd); err != nil {
			return err
		}

		// Fail all gclient commands. This ensures that RepoManager creation
		// will fail, as required by this test.
		isGclientCmd := false
		for _, arg := range append([]string{cmd.Name}, cmd.Args...) {
			if strings.Contains(arg, "gclient") {
				isGclientCmd = true
			}
		}
		if isGclientCmd {
			return errors.New("mocked gclient error")
		}

		// Misc Git mocks.
		sklog.Errorf("%s %v", cmd.Name, cmd.Args)
		if cmd.Name == gitPath {
			// This is for syncing depot tools. Create dummy ensure_bootstrap and return expected hash.
			if cmd.Args[0] == "clone" {
				dest := cmd.Args[len(cmd.Args)-1]
				if err := os.MkdirAll(dest, 0755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(dest, "ensure_bootstrap"), []byte("#!/bin/sh\n"), 0755); err != nil {
					return err
				}
				return nil
			}
			if cmd.Args[0] == "rev-parse" {
				depotToolsVersion, err := depot_tools.FindVersion()
				if err != nil {
					return err
				}
				_, err = cmd.CombinedOutput.Write([]byte(depotToolsVersion))
				return err
			}
		}

		return nil
	})
	ctx = context.WithValue(ctx, now.ContextKey, now.NowProvider(nowProvider))

	gerritClient.On("GetUserEmail", testutils.AnyContext).Return("me@google.com", nil)
	urlmock.Mock("https://chromiumdash.appspot.com/fetch_milestones", mockhttpclient.MockGetDialogue([]byte(`[
{"chromium_branch":"6778","milestone":131,"schedule_active":true,"schedule_phase":"beta"},
{"chromium_branch":"6723","milestone":130,"schedule_active":true,"schedule_phase":"stable"}
]`)))
	cleanupDB.On("RequestCleanup", testutils.AnyContext, &roller_cleanup.CleanupRequest{
		RollerID:      "fake-roller",
		NeedsCleanup:  false,
		User:          "fake-roller",
		Timestamp:     now.Now(ctx),
		Justification: "Deleted local data",
	}).Return(nil)

	// Attempt to create the roller, ensure that it fails.
	_, err := NewAutoRoller(ctx, cfg, nil, chatbotCfgReader, gerritClient, githubClient, workdir, serverURL, gcsClient, httpClient, rollerName, local, statusDB, recent_rolls.NewDatastoreRollsDB(ctx), manualRollDB, cleanupDB)
	require.ErrorContains(t, err, "mocked gclient error")

	// Ensure all of our mocks were called.
	gerritClient.AssertExpectations(t)
	require.True(t, urlmock.Empty())
	cleanupDB.AssertExpectations(t)
}

func TestUpdateModeAndBacklogMetrics(t *testing.T) {
	const rollerName = "catapult-autoroll"

	updateModeAndBacklogMetrics(rollerName, modes.ModeStopped, 5)
	require.Equal(t, int64(1), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeStopped),
	}).Get())
	require.Equal(t, int64(0), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeRunning),
	}).Get())
	require.Equal(t, int64(0), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeDryRun),
	}).Get())
	require.Equal(t, int64(0), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeOffline),
	}).Get())
	require.Equal(t, int64(5), metrics2.GetInt64Metric("autoroll_not_rolled_revs", map[string]string{
		"roller": rollerName,
	}).Get())

	// Transition back to running with 0 pending commits and verify old mode is zeroed.
	updateModeAndBacklogMetrics(rollerName, modes.ModeRunning, 0)
	require.Equal(t, int64(0), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeStopped),
	}).Get())
	require.Equal(t, int64(1), metrics2.GetInt64Metric("autoroll_mode", map[string]string{
		"roller": rollerName,
		"mode":   string(modes.ModeRunning),
	}).Get())
	require.Equal(t, int64(0), metrics2.GetInt64Metric("autoroll_not_rolled_revs", map[string]string{
		"roller": rollerName,
	}).Get())
}

func TestTruncateError(t *testing.T) {
	makeLines := func(n int) []string {
		lines := make([]string, n)
		for i := 0; i < n; i++ {
			lines[i] = fmt.Sprintf("line %d", i+1)
		}
		return lines
	}

	// Short errors (<= maxErrorLines+1) are not truncated.
	require.Equal(t, "", truncateError(""))
	short := strings.Join(makeLines(100), "\n")
	require.Equal(t, short, truncateError(short))
	exact101 := strings.Join(makeLines(101), "\n")
	require.Equal(t, exact101, truncateError(exact101))

	// Longer errors keep the first 50 and last 50 lines and replace the middle.
	longLines := makeLines(150)
	longStr := strings.Join(longLines, "\n")
	got := truncateError(longStr)
	gotLines := strings.Split(got, "\n")
	require.Len(t, gotLines, 101)
	require.Equal(t, longLines[:50], gotLines[:50])
	require.Equal(t, "[...truncated 50 lines...]", gotLines[50])
	require.Equal(t, longLines[100:], gotLines[51:])

	// Calling truncateError again on an already-truncated error is a no-op.
	require.Equal(t, got, truncateError(got))
}

func TestRequestCleanup(t *testing.T) {
	ts := time.Unix(1715005596, 0)
	ctx := context.WithValue(context.Background(), now.ContextKey, now.NowProvider(func() time.Time {
		return ts
	}))
	const reason = "Safety throttled due to CL upload failures"

	tests := []struct {
		name          string
		k8sCfg        *config.KubernetesConfig
		expectCall    bool
		mockReturnErr error
		expectErr     string
	}{
		{
			name:       "WithLocalCheckoutDisk",
			k8sCfg:     &config.KubernetesConfig{Disk: "50Gi"},
			expectCall: true,
		},
		{
			name:          "WithLocalCheckoutDisk_Error",
			k8sCfg:        &config.KubernetesConfig{Disk: "50Gi"},
			expectCall:    true,
			mockReturnErr: errors.New("firestore failure"),
			expectErr:     "firestore failure",
		},
		{
			name:       "WithoutLocalCheckoutDisk",
			k8sCfg:     &config.KubernetesConfig{Disk: ""},
			expectCall: false,
		},
		{
			name:       "NilKubernetesConfig",
			k8sCfg:     nil,
			expectCall: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockCleanup := roller_cleanup_mocks.NewDB(t)
			r := &AutoRoller{
				cfg:     &config.Config{Kubernetes: tc.k8sCfg},
				cleanup: mockCleanup,
				roller:  "my-roller",
			}
			if tc.expectCall {
				mockCleanup.On("RequestCleanup", ctx, &roller_cleanup.CleanupRequest{
					RollerID:      "my-roller",
					NeedsCleanup:  true,
					User:          "my-roller",
					Timestamp:     ts,
					Justification: reason,
				}).Return(tc.mockReturnErr).Once()
			}

			err := r.RequestCleanup(ctx, reason)
			if tc.expectErr != "" {
				require.ErrorContains(t, err, tc.expectErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUnthrottlePreservesCleanupThrottle(t *testing.T) {
	ctx := context.Background()
	gcsClient := mem_gcsclient.New("test-bucket")
	newThrottler := func(name string, d time.Duration) *state_machine.Throttler {
		th, err := state_machine.NewThrottler(ctx, gcsClient, "roller/"+name, d, 1)
		require.NoError(t, err)
		require.NoError(t, th.Inc(ctx))
		require.True(t, th.IsThrottled())
		return th
	}

	r := &AutoRoller{
		cleanupThrottle:       newThrottler("cleanup", cleanupCooldown),
		dryRunSuccessThrottle: newThrottler("dry_run_success", time.Hour),
		failureThrottle:       newThrottler("failure", time.Hour),
		safetyThrottle:        newThrottler("safety", time.Hour),
		successThrottle:       newThrottler("success", time.Hour),
		uploadFailureThrottle: newThrottler("upload_failure", time.Hour),
	}

	require.NoError(t, r.unthrottle(ctx))
	require.False(t, r.dryRunSuccessThrottle.IsThrottled())
	require.False(t, r.failureThrottle.IsThrottled())
	require.False(t, r.safetyThrottle.IsThrottled())
	require.False(t, r.successThrottle.IsThrottled())
	require.False(t, r.uploadFailureThrottle.IsThrottled())
	require.True(t, r.cleanupThrottle.IsThrottled())
}

func TestManualCleanupBypassesCleanupThrottle(t *testing.T) {
	ts := time.Unix(1715005596, 0)
	ctx := context.WithValue(context.Background(), now.ContextKey, now.NowProvider(func() time.Time {
		return ts
	}))
	tmp := t.TempDir()
	staleFile := filepath.Join(tmp, "stale")
	require.NoError(t, os.WriteFile(staleFile, []byte("data"), os.ModePerm))

	gcsClient := mem_gcsclient.New("test-bucket")
	cleanupThrottle, err := state_machine.NewThrottler(ctx, gcsClient, "my-roller/cleanup_counter", cleanupCooldown, 1)
	require.NoError(t, err)
	require.NoError(t, cleanupThrottle.Inc(ctx))
	require.True(t, cleanupThrottle.IsThrottled())

	mockCleanup := roller_cleanup_mocks.NewDB(t)
	mockCleanup.On("History", ctx, "my-roller", 1).Return([]*roller_cleanup.CleanupRequest{
		{
			RollerID:      "my-roller",
			NeedsCleanup:  true,
			User:          "human@google.com",
			Timestamp:     ts,
			Justification: "Manual UI cleanup",
		},
	}, nil).Once()
	mockCleanup.On("RequestCleanup", ctx, &roller_cleanup.CleanupRequest{
		RollerID:      "my-roller",
		NeedsCleanup:  false,
		User:          "my-roller",
		Timestamp:     ts,
		Justification: "Deleted local data",
	}).Return(nil).Once()

	r := &AutoRoller{
		cleanup:         mockCleanup,
		cleanupThrottle: cleanupThrottle,
		roller:          "my-roller",
		workdir:         tmp,
	}

	// Verify AutoRoller's cleanup check executes manual cleanup requests even
	// while cleanupThrottle is active.
	cleanedUp, err := r.cleanupIfNeeded(ctx)
	require.NoError(t, err)
	require.True(t, cleanedUp)
	_, err = os.Stat(staleFile)
	require.True(t, os.IsNotExist(err))
}

func TestHandleManualRolls_SkipsNoOpPut(t *testing.T) {
	ctx := context.Background()
	const rollerName = "fake-roller"
	const gerritURL = "https://fake-review.googlesource.com"

	makeChangeInfo := func(issueNum int64, labels map[string]int, status string) *gerrit.ChangeInfo {
		ci := &gerrit.ChangeInfo{
			Issue:   issueNum,
			Project: "fake-project",
			Status:  status,
			Labels:  map[string]*gerrit.LabelEntry{},
			Owner:   &gerrit.Person{Email: "roller@example.com"},
		}
		gerrit.SetLabels(ci, labels)
		return ci
	}

	setup := func(t *testing.T) (*AutoRoller, *gerrit_mocks.GerritInterface, *manual_mocks.DB) {
		mockGerrit := gerrit_mocks.NewGerritInterface(t)
		mockGerrit.On("GetUserEmail", testutils.AnyContext).Return("roller@example.com", nil).Once()
		mockGerrit.On("Config").Return(gerrit.ConfigAndroid).Maybe()
		mockGerrit.On("GetRepoUrl").Return("https://fake.googlesource.com").Maybe()

		cr, err := codereview.NewGerrit(&config.GerritConfig{
			Url:     gerritURL,
			Project: "fake-project",
			Config:  config.GerritConfig_ANDROID,
		}, mockGerrit, mockhttpclient.NewURLMock().Client())
		require.NoError(t, err)

		mockModes := modes_mocks.NewModeHistory(t)
		mockModes.On("CurrentMode").Return(&modes.ModeChange{Mode: modes.ModeRunning})

		mockManualDB := manual_mocks.NewDB(t)
		r := &AutoRoller{
			cfg:          &config.Config{RollerName: rollerName},
			codereview:   cr,
			lastRollRev:  &revision.Revision{Id: "rev0"},
			nextRollRev:  &revision.Revision{Id: "rev1"},
			tipRev:       &revision.Revision{Id: "rev2"},
			manualRollDB: mockManualDB,
			modeHistory:  mockModes,
		}
		return r, mockGerrit, mockManualDB
	}

	t.Run("unchanged STATUS_STARTED dry run skips Put", func(t *testing.T) {
		r, mockGerrit, mockManualDB := setup(t)
		req := &manual.ManualRollRequest{
			Id:       "req-1",
			Revision: "rev1",
			Status:   manual.STATUS_STARTED,
			Url:      gerritURL + "/c/123",
			DryRun:   true,
		}
		mockManualDB.On("GetIncomplete", rollerName).Return([]*manual.ManualRollRequest{req}, nil).Once()
		ci := makeChangeInfo(123, gerrit.ConfigAndroid.SetDryRunLabels, gerrit.ChangeStatusNew)
		mockGerrit.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()

		require.NoError(t, r.handleManualRolls(ctx))
		require.Equal(t, manual.STATUS_STARTED, req.Status)
		require.Equal(t, manual.RESULT_UNKNOWN, req.Result)
	})

	t.Run("unchanged STATUS_STARTED non-dry run skips Put", func(t *testing.T) {
		r, mockGerrit, mockManualDB := setup(t)
		req := &manual.ManualRollRequest{
			Id:       "req-2",
			Revision: "rev1",
			Status:   manual.STATUS_STARTED,
			Url:      gerritURL + "/c/124",
			DryRun:   false,
		}
		mockManualDB.On("GetIncomplete", rollerName).Return([]*manual.ManualRollRequest{req}, nil).Once()
		ci := makeChangeInfo(124, gerrit.ConfigAndroid.SetCqLabels, gerrit.ChangeStatusNew)
		mockGerrit.On("GetIssueProperties", testutils.AnyContext, int64(124)).Return(ci, nil).Once()

		require.NoError(t, r.handleManualRolls(ctx))
		require.Equal(t, manual.STATUS_STARTED, req.Status)
		require.Equal(t, manual.RESULT_UNKNOWN, req.Result)
	})

	t.Run("completed STATUS_STARTED dry run calls Put", func(t *testing.T) {
		r, mockGerrit, mockManualDB := setup(t)
		req := &manual.ManualRollRequest{
			Id:       "req-3",
			Revision: "rev1",
			Status:   manual.STATUS_STARTED,
			Url:      gerritURL + "/c/125",
			DryRun:   true,
		}
		mockManualDB.On("GetIncomplete", rollerName).Return([]*manual.ManualRollRequest{req}, nil).Once()
		ci := makeChangeInfo(125, gerrit.ConfigAndroid.DryRunSuccessLabels, gerrit.ChangeStatusNew)
		mockGerrit.On("GetIssueProperties", testutils.AnyContext, int64(125)).Return(ci, nil).Once()
		mockManualDB.On("Put", req).Return(nil).Once()

		require.NoError(t, r.handleManualRolls(ctx))
		require.Equal(t, manual.STATUS_COMPLETE, req.Status)
		require.Equal(t, manual.RESULT_SUCCESS, req.Result)
	})

	t.Run("changed Url on STATUS_STARTED roll calls Put", func(t *testing.T) {
		r, mockGerrit, mockManualDB := setup(t)
		req := &manual.ManualRollRequest{
			Id:       "req-4",
			Revision: "rev1",
			Status:   manual.STATUS_STARTED,
			Url:      "https://old-review.googlesource.com/c/126",
			DryRun:   true,
		}
		mockManualDB.On("GetIncomplete", rollerName).Return([]*manual.ManualRollRequest{req}, nil).Once()
		ci := makeChangeInfo(126, gerrit.ConfigAndroid.SetDryRunLabels, gerrit.ChangeStatusNew)
		mockGerrit.On("GetIssueProperties", testutils.AnyContext, int64(126)).Return(ci, nil).Once()
		mockManualDB.On("Put", req).Return(nil).Once()

		require.NoError(t, r.handleManualRolls(ctx))
		require.Equal(t, manual.STATUS_STARTED, req.Status)
		require.Equal(t, gerritURL+"/c/126", req.Url)
	})
}

type fakeUpdateRepoManager struct {
	repo_manager.RepoManager
	lastRollRev     *revision.Revision
	tipRev          *revision.Revision
	notRolledRevs   []*revision.Revision
	createRollCalls int
	createRollErr   error
	updateErr       error
}

func (f *fakeUpdateRepoManager) Update(
	context.Context,
) (*revision.Revision, *revision.Revision, []*revision.Revision, error) {
	if f.updateErr != nil {
		return nil, nil, nil, f.updateErr
	}
	return f.lastRollRev, f.tipRev, f.notRolledRevs, nil
}

func (f *fakeUpdateRepoManager) CreateNewRoll(
	_ context.Context,
	_, _ *revision.Revision,
	_ []*revision.Revision,
	_ []string,
	_, _ bool,
	_ string,
) (int64, error) {
	f.createRollCalls++
	if f.createRollErr != nil {
		return 0, f.createRollErr
	}
	return 0, errors.New("unexpected CreateNewRoll")
}

type memStatusDB struct {
	st *status.AutoRollStatus
}

func (m *memStatusDB) Get(context.Context, string) (*status.AutoRollStatus, error) {
	return m.st, nil
}

func (m *memStatusDB) Set(_ context.Context, _ string, st *status.AutoRollStatus) error {
	m.st = st
	return nil
}

func (m *memStatusDB) Close() error { return nil }

type tickTestHarness struct {
	roller           *AutoRoller
	rm               *fakeUpdateRepoManager
	curMode          modes.Mode
	curBatchSize     int
	pendingBatchSize int
}

func newTickTestHarness(
	t *testing.T,
	initialMode modes.Mode,
	initialBatchSize int,
	lastRollRev *revision.Revision,
	notRolledRevs []*revision.Revision,
) *tickTestHarness {
	t.Helper()
	ctx := context.Background()
	const rollerName = "test-roller"

	rm := &fakeUpdateRepoManager{
		lastRollRev:   lastRollRev,
		tipRev:        notRolledRevs[0],
		notRolledRevs: notRolledRevs,
	}
	h := &tickTestHarness{
		rm:               rm,
		curMode:          initialMode,
		curBatchSize:     initialBatchSize,
		pendingBatchSize: initialBatchSize,
	}

	mockGerrit := gerrit_mocks.NewGerritInterface(t)
	mockGerrit.On("GetUserEmail", testutils.AnyContext).Return("roller@example.com", nil).Once()
	mockGerrit.On("Config").Return(gerrit.ConfigAndroid).Maybe()
	mockGerrit.On("GetRepoUrl").Return("https://fake.googlesource.com").Maybe()
	cr, err := codereview.NewGerrit(&config.GerritConfig{
		Url:     "https://fake-review.googlesource.com",
		Project: "fake-project",
		Config:  config.GerritConfig_ANDROID,
	}, mockGerrit, mockhttpclient.NewURLMock().Client())
	require.NoError(t, err)

	gcsClient := mem_gcsclient.New("test-bucket")
	newThrottler := func(name string) *state_machine.Throttler {
		key := rollerName + "/" + name
		th, err := state_machine.NewThrottler(ctx, gcsClient, key, time.Hour, 5)
		require.NoError(t, err)
		return th
	}
	notifier, err := arb_notifier.New(ctx, "child", "parent", "", nil, nil, nil, nil)
	require.NoError(t, err)
	statusCache, err := status.NewCache(ctx, &memStatusDB{}, rollerName)
	require.NoError(t, err)

	mockRecentDB := recent_rolls_mocks.NewDB(t)
	mockRecentDB.On("GetRolls", testutils.AnyContext, rollerName, "").
		Return(nil, "", nil).Once()
	recent, err := recent_rolls.NewRecentRolls(ctx, mockRecentDB, rollerName)
	require.NoError(t, err)

	mockCleanup := roller_cleanup_mocks.NewDB(t)
	mockCleanup.On("History", testutils.AnyContext, rollerName, 1).Return(nil, nil).Maybe()

	mockThrottle := unthrottle_mocks.NewThrottle(t)
	mockThrottle.On("Get", testutils.AnyContext, rollerName).Return(false, nil).Maybe()

	mockModes := modes_mocks.NewModeHistory(t)
	mockModes.On("Update", testutils.AnyContext).Return(nil).Maybe()
	mockModes.On("CurrentMode").Return(func() *modes.ModeChange {
		return &modes.ModeChange{Mode: h.curMode}
	}).Maybe()

	mockStrategy := strategy_mocks.NewStrategyHistory(t)
	mockStrategy.On("CurrentStrategy").Return(func() *strategy.StrategyChange {
		return &strategy.StrategyChange{BatchSize: h.curBatchSize}
	}).Maybe()
	mockStrategy.On("Update", testutils.AnyContext).Return(func(context.Context) error {
		h.curBatchSize = h.pendingBatchSize
		return nil
	}).Maybe()

	strat, err := strategy.GetNextRollStrategy(initialBatchSize)
	require.NoError(t, err)
	nextRollRev := strat.GetNextRollRev(notRolledRevs)
	if nextRollRev == nil {
		nextRollRev = lastRollRev
	}

	commitMsgBuilder, err := commit_msg.NewBuilder(
		&config.CommitMsgConfig{BuiltIn: config.CommitMsgConfig_DEFAULT},
		"child", "parent", "https://autoroll.skia.org", "", "", nil)
	require.NoError(t, err)

	metricTags := map[string]string{"roller": t.Name()}
	r := &AutoRoller{
		cfg: &config.Config{
			RollerName:       rollerName,
			ChildDisplayName: "child",
		},
		cleanup:               mockCleanup,
		cleanupThrottle:       newThrottler("cleanup"),
		codereview:            cr,
		commitMsgBuilder:      commitMsgBuilder,
		dryRunSuccessThrottle: newThrottler("dry_run_success"),
		failureThrottle:       newThrottler("failure"),
		lastRollRev:           lastRollRev,
		modeHistory:           mockModes,
		nextRollRev:           nextRollRev,
		notifier:              notifier,
		notRolledRevs:         notRolledRevs,
		recent:                recent,
		reportedRevs:          map[string]time.Time{},
		rm:                    rm,
		roller:                rollerName,
		rollUploadAttempts:    metrics2.GetCounter("test_roll_upload_attempts", metricTags),
		rollUploadFailures:    metrics2.GetCounter("test_roll_upload_failures", metricTags),
		safetyThrottle:        newThrottler("safety"),
		status:                statusCache,
		batchSize:             initialBatchSize,
		strategy:              strat,
		strategyHistory:       mockStrategy,
		successThrottle:       newThrottler("success"),
		throttle:              mockThrottle,
		tipRev:                notRolledRevs[0],
		uploadFailureThrottle: newThrottler("upload_failure"),
	}
	sm, err := state_machine.New(ctx, r, notifier, gcsClient, rollerName)
	require.NoError(t, err)
	r.sm = sm
	h.roller = r
	return h
}

// TestUpdateRepos_BlockedBatchWindow verifies that when all revisions within
// the configured batch size are invalid while newer valid revisions exist,
// UpdateRepos updates roller revision state without failing transitions so
// F_WAIT_FOR_LAND / F_CLOSE_STOPPED do not deadlock and UI shows invalid revs
func TestUpdateRepos_BlockedBatchWindow(t *testing.T) {
	ctx := context.Background()
	revPrev := &revision.Revision{Id: "R_prev"}
	rev0 := &revision.Revision{Id: "R0"}
	rev1Invalid := &revision.Revision{Id: "R1", InvalidReason: "broken"}
	rev2Valid := &revision.Revision{Id: "R2"}

	rm := &fakeUpdateRepoManager{
		lastRollRev:   rev0,
		tipRev:        rev2Valid,
		notRolledRevs: []*revision.Revision{rev2Valid, rev1Invalid},
	}
	r := &AutoRoller{
		cfg:           &config.Config{RollerName: "test-roller"},
		rm:            rm,
		batchSize:     1,
		strategy:      strategy.StrategyBatchSize(1),
		lastRollRev:   revPrev,
		nextRollRev:   revPrev,
		tipRev:        revPrev,
		notRolledRevs: []*revision.Revision{rev0},
		reportedRevs:  map[string]time.Time{},
	}

	require.NoError(t, r.UpdateRepos(ctx))
	require.Equal(t, "R0", r.lastRollRev.Id)
	require.Equal(t, "R0", r.nextRollRev.Id)
	require.Equal(t, "R2", r.tipRev.Id)
	require.Len(t, r.notRolledRevs, 2)
	require.Equal(t, "broken", r.notRolledRevs[1].InvalidReason)
	rolledPast, err := r.RolledPast(ctx, rev0)
	require.NoError(t, err)
	require.True(t, rolledPast)

	// Once a valid revision enters the window, nextRollRev advances to R1
	rev1Valid := &revision.Revision{Id: "R1"}
	rm.notRolledRevs = []*revision.Revision{rev2Valid, rev1Valid}
	require.NoError(t, r.UpdateRepos(ctx))
	require.Equal(t, "R1", r.nextRollRev.Id)
}

// TestTick_BlockedBatchWindow verifies Tick surfaces a blocked batch window in
// idle states, omits it when stopped, and keeps all-invalid queues non-error
func TestTick_BlockedBatchWindow(t *testing.T) {
	ctx := context.Background()
	rev0 := &revision.Revision{Id: "R0"}
	rev1Invalid := &revision.Revision{Id: "R1", InvalidReason: "broken"}
	rev2Valid := &revision.Revision{Id: "R2"}
	notRolled := []*revision.Revision{rev2Valid, rev1Invalid}

	t.Run("normal idle surfaces blocked error", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeRunning, 1, rev0, notRolled)
		err := h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
		require.Contains(t, h.roller.status.Get().Error, "batch size 1")
		require.Equal(t, 0, h.rm.createRollCalls)
	})

	t.Run("dry run idle surfaces blocked error", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeDryRun, 1, rev0, notRolled)
		// Tick 1 transitions S_NORMAL_IDLE -> S_DRY_RUN_IDLE via F_NOOP and
		// still surfaces the blocked batch window from startup state
		err := h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_DRY_RUN_IDLE, h.roller.sm.Current())
		require.Contains(t, h.roller.status.Get().Error, "batch size 1")
		// Tick 2 runs F_UPDATE_REPOS in S_DRY_RUN_IDLE and keeps surfacing it
		err = h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_DRY_RUN_IDLE, h.roller.sm.Current())
		require.Contains(t, h.roller.status.Get().Error, "batch size 1")
		require.Equal(t, 0, h.rm.createRollCalls)
	})

	t.Run("stopped does not surface blocked error", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeStopped, 1, rev0, notRolled)
		// Tick 1 transitions S_NORMAL_IDLE -> S_STOPPED; Tick 2 runs UpdateRepos
		// while stopped without failing Tick
		require.NoError(t, h.roller.Tick(ctx))
		require.Equal(t, state_machine.S_STOPPED, h.roller.sm.Current())
		require.NoError(t, h.roller.Tick(ctx))
		require.Equal(t, state_machine.S_STOPPED, h.roller.sm.Current())
		require.Equal(t, "R0", h.roller.nextRollRev.Id)
		require.Empty(t, h.roller.status.Get().Error)
		require.Equal(t, 0, h.rm.createRollCalls)
	})

	t.Run("all invalid revisions stay non-error", func(t *testing.T) {
		rev2Invalid := &revision.Revision{Id: "R2", InvalidReason: "no cipd"}
		allInvalid := []*revision.Revision{rev2Invalid, rev1Invalid}
		for _, bs := range []int{0, 1} {
			h := newTickTestHarness(t, modes.ModeRunning, bs, rev0, allInvalid)
			require.NoError(t, h.roller.Tick(ctx))
			require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
			require.Empty(t, h.roller.status.Get().Error)
			require.Equal(t, 0, h.rm.createRollCalls)
		}
	})
}

// TestTick_BatchSizeChangeRecomputesNextRollRev verifies changing BatchSize in
// Tick recomputes nextRollRev before F_NOOP or F_UPLOAD_ROLL transitions that
// skip UpdateRepos
func TestTick_BatchSizeChangeRecomputesNextRollRev(t *testing.T) {
	ctx := context.Background()
	rev0 := &revision.Revision{Id: "R0"}
	rev1Invalid := &revision.Revision{Id: "R1", InvalidReason: "broken"}
	rev2Valid := &revision.Revision{Id: "R2"}
	notRolled := []*revision.Revision{rev2Valid, rev1Invalid}

	t.Run("increase batch size from stopped clears stale blocked state", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeStopped, 1, rev0, notRolled)
		require.NoError(t, h.roller.Tick(ctx))
		require.NoError(t, h.roller.Tick(ctx))
		require.Equal(t, state_machine.S_STOPPED, h.roller.sm.Current())
		require.Equal(t, "R0", h.roller.nextRollRev.Id)

		// Resume with unlimited batch size; S_STOPPED -> S_NORMAL_IDLE is F_NOOP
		h.curMode = modes.ModeRunning
		h.pendingBatchSize = 0
		require.NoError(t, h.roller.Tick(ctx))
		require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
		require.Equal(t, "R2", h.roller.nextRollRev.Id)
		require.Empty(t, h.roller.status.Get().Error)
	})

	t.Run("decrease batch size while idle blocks upload", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeRunning, 0, rev0, notRolled)
		require.Equal(t, "R2", h.roller.nextRollRev.Id)

		// Tightening to batch size 1 must prevent S_NORMAL_IDLE -> F_UPLOAD_ROLL
		h.pendingBatchSize = 1
		err := h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
		require.Equal(t, "R0", h.roller.nextRollRev.Id)
		require.Contains(t, h.roller.status.Get().Error, "batch size 1")
		require.Equal(t, 0, h.rm.createRollCalls)
	})

	t.Run("decrease batch size from stopped blocks upload after resume", func(t *testing.T) {
		h := newTickTestHarness(t, modes.ModeStopped, 0, rev0, notRolled)
		require.NoError(t, h.roller.Tick(ctx))
		require.Equal(t, state_machine.S_STOPPED, h.roller.sm.Current())
		require.Equal(t, "R2", h.roller.nextRollRev.Id)

		// Resume and tighten to batch size 1 in the same tick; neither F_NOOP nor
		// the following idle tick may upload across invalid R1
		h.curMode = modes.ModeRunning
		h.pendingBatchSize = 1
		err := h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
		require.Equal(t, "R0", h.roller.nextRollRev.Id)
		require.Equal(t, 0, h.rm.createRollCalls)

		err = h.roller.Tick(ctx)
		require.ErrorContains(t, err, "batch size 1")
		require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
		require.Equal(t, 0, h.rm.createRollCalls)
	})
}

// TestTick_SafetyThrottledKeepsUploadError verifies that the CL upload error
// stays on the status page while the roller sits in safety throttled (neither
// error-free ticks nor transient sync errors replace it) and is cleared once
// the roller leaves the throttle
func TestTick_SafetyThrottledKeepsUploadError(t *testing.T) {
	ctx := context.Background()
	rev0 := &revision.Revision{Id: "R0"}
	rev1 := &revision.Revision{Id: "R1"}
	const uploadErr = "could not upload to Gerrit: reviewer account not found"

	h := newTickTestHarness(t, modes.ModeRunning, 0, rev0, []*revision.Revision{rev1})
	h.rm.createRollErr = errors.New(uploadErr)
	const throttled = state_machine.S_NORMAL_SAFETY_THROTTLED
	for i := 0; i < 10 && h.roller.sm.Current() != throttled; i++ {
		_ = h.roller.Tick(ctx)
	}
	require.Equal(t, throttled, h.roller.sm.Current())
	uploads := h.rm.createRollCalls

	// Further throttled ticks succeed without uploading and keep the error
	require.NoError(t, h.roller.Tick(ctx))
	require.Equal(t, throttled, h.roller.sm.Current())
	require.Equal(t, uploads, h.rm.createRollCalls)
	require.Contains(t, h.roller.status.Get().Error, uploadErr)

	// A transient sync error does not hide the upload error
	h.rm.updateErr = errors.New("fatal: The remote end hung up unexpectedly")
	_ = h.roller.Tick(ctx)
	require.Equal(t, throttled, h.roller.sm.Current())
	require.Contains(t, h.roller.status.Get().Error, uploadErr)
	h.rm.updateErr = nil

	// Leaving the throttle with nothing to roll clears the error
	require.NoError(t, h.roller.safetyThrottle.Reset(ctx))
	h.rm.tipRev = rev0
	h.rm.notRolledRevs = nil
	require.NoError(t, h.roller.Tick(ctx))
	require.Equal(t, state_machine.S_NORMAL_IDLE, h.roller.sm.Current())
	require.Equal(t, "", h.roller.status.Get().Error)
}
