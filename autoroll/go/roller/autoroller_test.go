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
	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/autoroll/go/manual"
	manual_mocks "go.skia.org/infra/autoroll/go/manual/mocks"
	"go.skia.org/infra/autoroll/go/modes"
	modes_mocks "go.skia.org/infra/autoroll/go/modes/mocks"
	"go.skia.org/infra/autoroll/go/recent_rolls"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/autoroll/go/roller_cleanup"
	roller_cleanup_mocks "go.skia.org/infra/autoroll/go/roller_cleanup/mocks"
	"go.skia.org/infra/autoroll/go/status"
	"go.skia.org/infra/go/depot_tools"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/gcs"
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
