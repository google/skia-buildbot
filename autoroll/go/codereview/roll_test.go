// Copyright 2017 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package codereview

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/golang/protobuf/ptypes"
	github_api "github.com/google/go-github/v29/github"
	"github.com/stretchr/testify/require"
	buildbucketpb "go.chromium.org/luci/buildbucket/proto"
	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/autoroll/go/recent_rolls"
	rolls_mocks "go.skia.org/infra/autoroll/go/recent_rolls/mocks"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/ds"
	"go.skia.org/infra/go/ds/testutil"
	"go.skia.org/infra/go/gerrit"
	gerrit_mocks "go.skia.org/infra/go/gerrit/mocks"
	gerrit_testutils "go.skia.org/infra/go/gerrit/testutils"
	"go.skia.org/infra/go/github"
	"go.skia.org/infra/go/gitiles"
	gitiles_testutils "go.skia.org/infra/go/gitiles/testutils"
	"go.skia.org/infra/go/mockhttpclient"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/testutils"
)

func makeFakeRoll(t *testing.T, cfg *config.GerritConfig, issueNum int64, from, to string, dryRun bool) (*gerrit.ChangeInfo, *autoroll.AutoRollIssue) {
	// Gerrit API only has millisecond precision.
	now := time.Now().UTC().Round(time.Millisecond)
	description := fmt.Sprintf(`Roll src/third_party/skia/ %s..%s (42 commits).

blah blah
Tbr: some-reviewer
`, from[:12], to[:12])
	rev := &gerrit.Revision{
		ID:            "1",
		Number:        1,
		CreatedString: now.Format(gerrit.TimeFormat),
		Created:       now,
		Uploader: gerrit.Person{
			Email: "fake-deps-roller@chromium.org",
		},
	}
	roll := &gerrit.ChangeInfo{
		Created:       now,
		CreatedString: now.Format(gerrit.TimeFormat),
		Subject:       description,
		ChangeId:      fmt.Sprintf("%d", issueNum),
		Issue:         issueNum,
		Labels:        map[string]*gerrit.LabelEntry{},
		Owner: &gerrit.Person{
			Email: "fake-deps-roller@chromium.org",
		},
		Project: "skia",
		Revisions: map[string]*gerrit.Revision{
			"1": rev,
		},
		Patchsets:     []*gerrit.Revision{rev},
		Updated:       now,
		UpdatedString: now.Format(gerrit.TimeFormat),
	}
	gc, ok := GerritConfigs[cfg.Config]
	require.True(t, ok)
	cqLabels := gc.SetCqLabels
	if dryRun {
		cqLabels = gc.SetDryRunLabels
	}
	for k, v := range cqLabels {
		roll.Labels[k] = &gerrit.LabelEntry{
			All: []*gerrit.LabelDetail{{Value: v}},
		}
	}
	for k, v := range gc.SelfApproveLabels {
		roll.Labels[k] = &gerrit.LabelEntry{
			All: []*gerrit.LabelDetail{{Value: v}},
		}
	}
	return roll, &autoroll.AutoRollIssue{
		IsDryRun:    dryRun,
		Issue:       issueNum,
		RollingFrom: from,
		RollingTo:   to,
	}
}

func testGerritRoll(t *testing.T, cfg *config.GerritConfig) {
	t.Skip("skbug.com/12357")

	tmp, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	defer testutils.RemoveAll(t, tmp)

	testutil.InitDatastore(t, ds.KIND_AUTOROLL_ROLL)

	gc, ok := GerritConfigs[cfg.Config]
	require.True(t, ok)
	g := gerrit_testutils.NewGerritWithConfig(t, gc)
	ctx := context.Background()
	recent, err := recent_rolls.NewRecentRolls(ctx, recent_rolls.NewDatastoreRollsDB(ctx), "test-roller")
	require.NoError(t, err)

	// Upload and retrieve the roll.
	from := "abcde12345abcde12345abcde12345abcde12345"
	fromRev := &revision.Revision{
		Id:          from,
		Description: "rolling to abcd",
	}
	to := "fghij67890fghij67890fghij67890fghij67890"
	toRev := &revision.Revision{
		Id:          to,
		Description: "rolling to fghi",
	}
	ci, issue := makeFakeRoll(t, cfg, 123, from, to, false)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	urlMock := mockhttpclient.NewURLMock()
	client := urlMock.Client()
	gr, err := newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.False(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())
	g.AssertEmpty()
	require.Equal(t, toRev, gr.RollingTo())

	// Insert into DB.
	current := recent.CurrentRoll()
	require.Nil(t, current)
	require.NoError(t, gr.InsertIntoDB(ctx))
	current = recent.CurrentRoll()
	require.NotNil(t, current)
	require.Equal(t, current.Issue, ci.Issue)
	g.AssertEmpty()

	// Add a comment.
	msg := "Here's a comment"
	g.MockAddComment(ci, msg, nil)
	require.NoError(t, gr.AddComment(ctx, msg))
	g.AssertEmpty()
	require.False(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())

	// Set dry run.
	g.MockPost(ci, "Mode was changed to dry run", gc.SetDryRunLabels, nil)
	gerrit.SetLabels(ci, gc.SetDryRunLabels)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.SwitchToDryRun(ctx))
	g.AssertEmpty()
	require.True(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())

	// Set normal.
	g.MockPost(ci, "Mode was changed to normal", gc.SetCqLabels, nil)
	gerrit.SetLabels(ci, gc.SetCqLabels)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.SwitchToNormal(ctx))
	g.AssertEmpty()
	require.False(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())

	// Update.
	ci.Status = gerrit.ChangeStatusMerged
	// Landing a change adds an empty patchset.
	rev := &gerrit.Revision{
		Number:  int64(len(ci.Revisions) + 1),
		Created: time.Now(),
		Kind:    "",
	}
	ci.Revisions[fmt.Sprintf("%d", rev.Number)] = rev
	ci.Patchsets = append(ci.Patchsets, rev)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.Update(ctx))
	require.False(t, issue.IsDryRun)
	require.True(t, gr.IsFinished())
	require.True(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())
	require.Nil(t, recent.CurrentRoll())

	// Upload and retrieve another roll, dry run this time.
	ci, issue = makeFakeRoll(t, cfg, 124, from, to, true)
	g.MockGetIssueProperties(ci)
	var tryjob *buildbucketpb.Build
	if cfg.CanQueryTrybots() {
		ts, err := ptypes.TimestampProto(time.Now().UTC().Round(time.Millisecond))
		require.NoError(t, err)
		tryjob = &buildbucketpb.Build{
			Builder: &buildbucketpb.BuilderID{
				Project: "skia",
				Bucket:  "fake",
				Builder: "fake-builder",
			},
			Id:         99999,
			CreateTime: ts,
			Status:     buildbucketpb.Status_STARTED,
			Tags: []*buildbucketpb.StringPair{
				{
					Key:   "user_agent",
					Value: "cq",
				},
				{
					Key:   "cq_experimental",
					Value: "false",
				},
			},
		}
		g.MockGetTrybotResults(ci, 1, []*buildbucketpb.Build{tryjob})
	}
	gr, err = newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.True(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.False(t, gr.IsDryRunFinished())
	require.False(t, gr.IsDryRunSuccess())
	g.AssertEmpty()
	require.Equal(t, toRev, gr.RollingTo())

	// Insert into DB.
	current = recent.CurrentRoll()
	require.Nil(t, current)
	require.NoError(t, gr.InsertIntoDB(ctx))
	current = recent.CurrentRoll()
	require.NotNil(t, current)
	require.Equal(t, current.Issue, ci.Issue)
	g.AssertEmpty()

	// Success.
	if len(gc.DryRunSuccessLabels) > 0 {
		gerrit.SetLabels(ci, gc.DryRunSuccessLabels)
	}
	gerrit.UnsetLabels(ci, gc.DryRunActiveLabels)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		tryjob.Status = buildbucketpb.Status_SUCCESS
		g.MockGetTrybotResults(ci, 1, []*buildbucketpb.Build{tryjob})
	}
	require.NoError(t, gr.Update(ctx))
	require.True(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	require.False(t, gr.IsSuccess())
	require.True(t, gr.IsDryRunFinished())
	require.True(t, gr.IsDryRunSuccess())
	g.AssertEmpty()

	// Close for cleanup.
	ci.Status = gerrit.ChangeStatusAbandoned
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, []*buildbucketpb.Build{tryjob})
	}
	require.NoError(t, gr.Update(ctx))

	// Verify that all of the mutation functions handle a conflict (eg.
	// someone closed the CL) gracefully.

	// 1. SwitchToDryRun.
	ci, issue = makeFakeRoll(t, cfg, 125, from, to, false)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	gr, err = newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.NoError(t, gr.InsertIntoDB(ctx))
	url, reqBytes := g.MakePostRequest(ci, "Mode was changed to dry run", gc.SetDryRunLabels, nil)
	g.Mock.MockOnce(url, mockhttpclient.MockPostError("application/json", reqBytes, "CONFLICT", http.StatusConflict))
	ci.Status = gerrit.ChangeStatusAbandoned
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.SwitchToDryRun(ctx))
	require.True(t, gr.IsClosed())
	require.True(t, gr.IsFinished())
	g.AssertEmpty()

	// 2. SwitchToNormal
	ci, issue = makeFakeRoll(t, cfg, 126, from, to, false)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	gr, err = newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.NoError(t, gr.InsertIntoDB(ctx))
	url, reqBytes = g.MakePostRequest(ci, "Mode was changed to normal", gc.SetCqLabels, nil)
	g.Mock.MockOnce(url, mockhttpclient.MockPostError("application/json", reqBytes, "CONFLICT", http.StatusConflict))
	ci.Status = gerrit.ChangeStatusAbandoned
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.SwitchToNormal(ctx))
	require.True(t, gr.IsClosed())
	require.True(t, gr.IsFinished())
	g.AssertEmpty()

	// 3. Close.
	ci, issue = makeFakeRoll(t, cfg, 127, from, to, false)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	gr, err = newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.NoError(t, gr.InsertIntoDB(ctx))
	url = fmt.Sprintf("%s/a/changes/%d/abandon", gerrit_testutils.FakeGerritURL, ci.Issue)
	req := testutils.MarshalJSON(t, &struct {
		Message string `json:"message"`
	}{
		Message: "close it!",
	})
	g.Mock.MockOnce(url, mockhttpclient.MockPostError("application/json", []byte(req), "CONFLICT", http.StatusConflict))
	ci.Status = gerrit.ChangeStatusAbandoned
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.Close(ctx, autoroll.ROLL_RESULT_FAILURE, "close it!"))
	require.True(t, gr.IsClosed())
	require.True(t, gr.IsFinished())
	g.AssertEmpty()

	// Verify that we set the correct status when abandoning a CL.
	ci, issue = makeFakeRoll(t, cfg, 128, from, to, false)
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	gr, err = newGerritRoll(ctx, cfg, issue, g.Gerrit, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.NoError(t, gr.InsertIntoDB(ctx))
	url = fmt.Sprintf("%s/a/changes/%d/abandon", gerrit_testutils.FakeGerritURL, ci.Issue)
	req = testutils.MarshalJSON(t, &struct {
		Message string `json:"message"`
	}{
		Message: "close it!",
	})
	g.Mock.MockOnce(url, mockhttpclient.MockPostDialogue("application/json", []byte(req), nil))
	ci.Status = gerrit.ChangeStatusAbandoned
	g.MockGetIssueProperties(ci)
	if cfg.CanQueryTrybots() {
		g.MockGetTrybotResults(ci, 1, nil)
	}
	require.NoError(t, gr.Close(ctx, autoroll.ROLL_RESULT_DRY_RUN_SUCCESS, "close it!"))
	g.AssertEmpty()
	issue, err = recent.Get(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, issue.Result, autoroll.ROLL_RESULT_DRY_RUN_SUCCESS)
}

func TestGerritRoll(t *testing.T) {
	testGerritRoll(t, &config.GerritConfig{
		Url:     "???",
		Project: "???",
		Config:  config.GerritConfig_CHROMIUM,
	})
}

func TestGerritAndroidRoll(t *testing.T) {
	testGerritRoll(t, &config.GerritConfig{
		Url:     "???",
		Project: "???",
		Config:  config.GerritConfig_ANDROID,
	})
}

func testUpdateFromGerritChangeInfo(t *testing.T, cfg *gerrit.Config) {

	now := time.Now()

	a := &autoroll.AutoRollIssue{
		Issue:       123,
		RollingFrom: "abc123",
		RollingTo:   "def456",
	}

	// Ensure that we don't overwrite the issue number.
	require.EqualError(t, updateIssueFromGerritChangeInfo(a, &gerrit.ChangeInfo{}, cfg), "CL ID 0 differs from existing issue number 123!")

	// Normal, in-progress CL.
	rev := &gerrit.Revision{
		ID:            "1",
		Number:        1,
		Created:       now,
		CreatedString: now.Format(gerrit.TimeFormat),
		Uploader: gerrit.Person{
			Email: "fake@chromium.org",
		},
	}
	ci := &gerrit.ChangeInfo{
		Created:       now,
		CreatedString: now.Format(gerrit.TimeFormat),
		Subject:       "roll the deps",
		ChangeId:      fmt.Sprintf("%d", a.Issue),
		Issue:         a.Issue,
		Labels:        map[string]*gerrit.LabelEntry{},
		Owner: &gerrit.Person{
			Email: "fake@chromium.org",
		},
		Project: "skia",
		Revisions: map[string]*gerrit.Revision{
			rev.ID: rev,
		},
		Patchsets:     []*gerrit.Revision{rev},
		Status:        gerrit.ChangeStatusNew,
		Updated:       now,
		UpdatedString: now.Format(gerrit.TimeFormat),
	}
	gerrit.SetLabels(ci, cfg.SelfApproveLabels)
	gerrit.SetLabels(ci, cfg.SetCqLabels)
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	expect := &autoroll.AutoRollIssue{
		Created:     now,
		Issue:       123,
		Modified:    now,
		Patchsets:   []int64{1},
		Result:      autoroll.ROLL_RESULT_IN_PROGRESS,
		RollingFrom: "abc123",
		RollingTo:   "def456",
		Subject:     "roll the deps",
	}
	if !cfg.HasCq {
		expect.CqFinished = true
		expect.Result = autoroll.ROLL_RESULT_FAILURE
	}
	assertdeep.Equal(t, expect, a)

	// CQ failed.
	if len(cfg.CqFailureLabels) > 0 {
		gerrit.SetLabels(ci, cfg.CqFailureLabels)
	}
	gerrit.UnsetLabels(ci, cfg.CqActiveLabels)
	expect.CqFinished = true
	expect.Result = autoroll.ROLL_RESULT_FAILURE
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// CQ succeeded.
	if len(cfg.CqFailureLabels) > 0 {
		gerrit.UnsetLabels(ci, cfg.CqFailureLabels)
	}
	if len(cfg.CqSuccessLabels) > 0 {
		gerrit.SetLabels(ci, cfg.CqSuccessLabels)
	} else {
		gerrit.UnsetLabels(ci, cfg.CqActiveLabels)
	}
	ci.Committed = true
	ci.Status = gerrit.ChangeStatusMerged
	expect.Closed = true
	expect.Committed = true
	expect.CqSuccess = true
	expect.Result = autoroll.ROLL_RESULT_SUCCESS
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// CL was abandoned while CQ was running.
	if len(cfg.CqSuccessLabels) > 0 {
		gerrit.UnsetLabels(ci, cfg.CqSuccessLabels)
	} else {
		gerrit.SetLabels(ci, cfg.CqActiveLabels)
	}
	ci.Committed = false
	ci.Status = gerrit.ChangeStatusAbandoned
	expect.Committed = false
	expect.CqFinished = true // Not really, but the CL is finished.
	expect.CqSuccess = false
	expect.Result = autoroll.ROLL_RESULT_FAILURE
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// Dry run active.
	ci.Status = gerrit.ChangeStatusNew
	gerrit.UnsetLabels(ci, cfg.SetCqLabels)
	gerrit.SetLabels(ci, cfg.SetDryRunLabels)
	expect.Closed = false
	expect.CqFinished = false
	expect.IsDryRun = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_IN_PROGRESS
	if !cfg.HasCq {
		expect.DryRunFinished = true
		expect.DryRunSuccess = true
		expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	}
	a.IsDryRun = true
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// Dry run failed.
	if len(cfg.DryRunFailureLabels) > 0 {
		gerrit.SetLabels(ci, cfg.DryRunFailureLabels)
	}
	gerrit.UnsetLabels(ci, cfg.DryRunActiveLabels)
	expect.DryRunFinished = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	expect.TryResults = []*autoroll.TryResult{
		{
			Builder:  "fake",
			Category: autoroll.TRYBOT_CATEGORY_CQ,
			Result:   autoroll.TRYBOT_RESULT_FAILURE,
			Status:   autoroll.TRYBOT_STATUS_COMPLETED,
		},
	}
	if !cfg.HasCq {
		expect.DryRunSuccess = true
		expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	}
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// The CL was abandoned while the dry run was running.
	expect.TryResults[0].Result = ""
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_SCHEDULED
	ci.Status = gerrit.ChangeStatusAbandoned
	expect.Closed = true
	expect.DryRunFinished = true
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// The CL was landed while the dry run was running.
	ci.Committed = true
	ci.Status = gerrit.ChangeStatusMerged
	expect.Committed = true
	expect.DryRunSuccess = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// Dry run success.
	if len(cfg.DryRunSuccessLabels) > 0 {
		gerrit.SetLabels(ci, cfg.DryRunSuccessLabels)
	}
	ci.Committed = false
	ci.Status = gerrit.ChangeStatusNew
	expect.Closed = false
	expect.Committed = false
	expect.CqFinished = false
	expect.CqSuccess = false
	expect.DryRunSuccess = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)

	// A human uploaded their own patch set.
	newPatchSet := &gerrit.Revision{
		ID:            "2",
		Number:        2,
		Created:       now,
		CreatedString: now.Format(gerrit.TimeFormat),
		Uploader: gerrit.Person{
			Email: "some-other-person@chromium.org",
		},
	}
	ci.Revisions[newPatchSet.ID] = newPatchSet
	ci.Patchsets = append(ci.Patchsets, newPatchSet)
	ci.Labels = map[string]*gerrit.LabelEntry{}
	gerrit.SetLabels(ci, cfg.CqActiveLabels)
	ci.Committed = false
	ci.Status = gerrit.ChangeStatusNew
	expect.Closed = false
	expect.Committed = false
	expect.CqFinished = false
	expect.CqSuccess = false
	if cfg.HasCq {
		expect.DryRunSuccess = false
	} else {
		expect.DryRunSuccess = true
	}
	expect.HumanIntervened = true
	expect.Patchsets = append(expect.Patchsets, 2)
	expect.Result = autoroll.ROLL_RESULT_HUMAN_INTERVENED
	expect.TryResults = nil
	a.TryResults = nil
	require.NoError(t, updateIssueFromGerritChangeInfo(a, ci, cfg))
	assertdeep.Equal(t, expect, a)
}

func TestUpdateFromGerritChangeInfoAndroid(t *testing.T) {
	testUpdateFromGerritChangeInfo(t, gerrit.ConfigAndroid)
}

func TestUpdateFromGerritChangeInfoANGLE(t *testing.T) {
	testUpdateFromGerritChangeInfo(t, gerrit.ConfigANGLE)
}

func TestUpdateFromGerritChangeInfoChromium(t *testing.T) {
	testUpdateFromGerritChangeInfo(t, gerrit.ConfigChromium)
}

func TestUpdateFromGerritChangeInfoChromiumNoCQ(t *testing.T) {
	testUpdateFromGerritChangeInfo(t, gerrit.ConfigChromiumNoCQ)
}

func TestUpdateFromGitHubPullRequest(t *testing.T) {

	now := time.Now()

	intPtr := func(v int) *int {
		return &v
	}
	stringPtr := func(v string) *string {
		return &v
	}
	boolPtr := func(v bool) *bool {
		return &v
	}

	a := &autoroll.AutoRollIssue{
		Issue:       123,
		RollingFrom: "abc123",
		RollingTo:   "def456",
	}

	rollerLogin := "fake"
	commits := []*github_api.RepositoryCommit{
		{
			Author: &github_api.User{
				Login: &rollerLogin,
			},
		},
	}

	// Ensure that we don't overwrite the issue number.
	require.EqualError(t, updateIssueFromGitHubPullRequest(a, &github_api.PullRequest{}, commits), "Pull request number 0 differs from existing issue number 123!")

	// Normal, in-progress CL.
	waitingLabel := github.AUTOSUBMIT_LABEL
	pr := &github_api.PullRequest{
		Number:    intPtr(int(a.Issue)),
		State:     stringPtr(""),
		Commits:   intPtr(1),
		Title:     stringPtr("roll the deps"),
		CreatedAt: &now,
		UpdatedAt: &now,
		Labels:    []*github_api.Label{{Name: &waitingLabel}},
		User: &github_api.User{
			Login: &rollerLogin,
		},
	}
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	expect := &autoroll.AutoRollIssue{
		Created:     now,
		Issue:       123,
		Modified:    now,
		Patchsets:   []int64{1},
		Result:      autoroll.ROLL_RESULT_IN_PROGRESS,
		RollingFrom: "abc123",
		RollingTo:   "def456",
		Subject:     "roll the deps",
	}
	assertdeep.Equal(t, expect, a)

	// Fail if waitingLabel is dropped for some reason.
	pr.Labels = []*github_api.Label{}
	expect.CqFinished = true
	expect.CqSuccess = false
	expect.Result = autoroll.ROLL_RESULT_FAILURE
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// CQ failed.
	pr.State = &github.CLOSED_STATE
	expect.Closed = true // if the CQ fails, we close the PR.
	expect.CqFinished = true
	expect.CqSuccess = false
	expect.Result = autoroll.ROLL_RESULT_FAILURE
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// CQ succeeded.
	pr.Merged = boolPtr(true)
	expect.Closed = true
	expect.Committed = true
	expect.CqFinished = true
	expect.CqSuccess = true
	expect.Result = autoroll.ROLL_RESULT_SUCCESS
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// CL was abandoned while CQ was running.
	// (the above includes this case)

	// Dry run active.
	pr.Merged = boolPtr(false)
	pr.State = stringPtr("")
	expect.TryResults = []*autoroll.TryResult{
		{
			Builder:  "fake",
			Category: autoroll.TRYBOT_CATEGORY_CQ,
			Status:   autoroll.TRYBOT_STATUS_SCHEDULED,
		},
	}
	expect.Closed = false
	expect.Committed = false
	expect.CqFinished = false
	expect.CqSuccess = false
	expect.IsDryRun = true
	expect.DryRunFinished = false
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_IN_PROGRESS
	a.IsDryRun = true
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Set Created to now and add try results. Dry run should still be running because
	// PR is not older than 15 mins.
	now = time.Now()
	pr.CreatedAt = &now
	pr.UpdatedAt = &now
	expect.Created = now
	expect.Modified = now
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Merged dry-run PR finishes as success immediately even before 15 mins.
	pr.State = &github.CLOSED_STATE
	pr.Merged = boolPtr(true)
	expect.Closed = true
	expect.Committed = true
	expect.DryRunFinished = true
	expect.DryRunSuccess = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	pr.State = stringPtr("")
	pr.Merged = boolPtr(false)
	expect.Closed = false
	expect.Committed = false

	// Closed, unmerged dry-run PR fails immediately even before 15 mins
	// (whether checks are pending or green).
	pr.State = &github.CLOSED_STATE
	expect.Closed = true
	expect.DryRunFinished = true
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	expect.TryResults[0].Result = ""
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_SCHEDULED
	pr.State = stringPtr("")
	expect.Closed = false

	// Dry run fails immediately if PR has merge conflicts (dirty), even before
	// 15 mins and even with pending or empty try results.
	pr.MergeableState = stringPtr(github.MERGEABLE_STATE_DIRTY)
	expect.DryRunFinished = true
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	savedTryResults := expect.TryResults
	expect.TryResults = nil
	a.TryResults = nil
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	expect.TryResults = savedTryResults
	a.TryResults = savedTryResults

	// Dry run with dirty mergeable state fails even if PR is > 15 mins old and
	// previously-run trybots succeeded.
	before16Mins := now.Add(-16 * time.Minute)
	pr.CreatedAt = &before16Mins
	pr.UpdatedAt = &before16Mins
	expect.Created = before16Mins
	expect.Modified = before16Mins
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	pr.MergeableState = stringPtr(github.MERGEABLE_STATE_CLEAN)

	// Dry run failed.
	expect.DryRunFinished = true
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_FAILURE
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	expect.TryResults[0].Created = before16Mins
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Dry run fails fast when one check fails while dependent checks remain unfinished.
	expect.TryResults = append(expect.TryResults, &autoroll.TryResult{
		Builder:  "downstream",
		Category: autoroll.TRYBOT_CATEGORY_CQ,
		Status:   autoroll.TRYBOT_STATUS_STARTED,
		Created:  before16Mins,
	})
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Dry run stays in progress when one check succeeded and another is still running.
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.DryRunFinished = false
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_IN_PROGRESS
	a.TryResults = expect.TryResults
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// CL was abandoned while dry run was still running.
	expect.TryResults = expect.TryResults[:1]
	expect.TryResults[0].Result = ""
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_SCHEDULED
	a.TryResults = expect.TryResults
	pr.State = &github.CLOSED_STATE
	expect.Closed = true
	expect.DryRunFinished = true
	expect.DryRunSuccess = false
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_FAILURE
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Closed, unmerged PR with all checks green or empty still reports failure (matching Gerrit).
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	savedTryResults = expect.TryResults
	expect.TryResults = nil
	a.TryResults = nil
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
	expect.TryResults = savedTryResults
	expect.TryResults[0].Result = ""
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_SCHEDULED
	a.TryResults = expect.TryResults

	// CL was landed while dry run was still running.
	pr.Merged = boolPtr(true)
	expect.Committed = true
	expect.CqSuccess = false
	expect.DryRunFinished = true
	expect.DryRunSuccess = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// Dry run success.
	pr.Merged = boolPtr(false)
	pr.State = stringPtr("")
	expect.Closed = false
	expect.Committed = false
	expect.CqFinished = false
	expect.CqSuccess = false
	expect.DryRunSuccess = true
	expect.Result = autoroll.ROLL_RESULT_DRY_RUN_SUCCESS
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)

	// A human added their own commit.
	pr.Merged = boolPtr(false)
	pr.State = stringPtr("")
	expect.Closed = false
	expect.Committed = false
	expect.CqFinished = false
	expect.CqSuccess = false
	expect.DryRunSuccess = true
	expect.HumanIntervened = true
	expect.Result = autoroll.ROLL_RESULT_HUMAN_INTERVENED
	expect.TryResults[0].Result = autoroll.TRYBOT_RESULT_SUCCESS
	expect.TryResults[0].Status = autoroll.TRYBOT_STATUS_COMPLETED
	otherEmail := "some-other-user@chromium.org"
	commits = append(commits, &github_api.RepositoryCommit{
		Author: &github_api.User{
			Email: &otherEmail,
		},
	})
	require.NoError(t, updateIssueFromGitHubPullRequest(a, pr, commits))
	assertdeep.Equal(t, expect, a)
}

func TestGetAndCheckLabels(t *testing.T) {
	ci := &gerrit.ChangeInfo{
		Issue: 123,
		Labels: map[string]*gerrit.LabelEntry{
			gerrit.LabelCodeReview: {
				All: []*gerrit.LabelDetail{
					{Value: 0},
					{Value: 1},
				},
			},
			gerrit.LabelCommitQueue: {
				All: []*gerrit.LabelDetail{
					{Value: 2},
				},
			},
		},
	}
	assertdeep.Equal(t, map[string][]int{
		gerrit.LabelCodeReview:  {0, 1},
		gerrit.LabelCommitQueue: {2},
	}, getLabels(ci))

	require.True(t, checkLabels(ci, nil))
	require.True(t, checkLabels(ci, map[string]int{
		gerrit.LabelCodeReview:  1,
		gerrit.LabelCommitQueue: 2,
	}))
	require.False(t, checkLabels(ci, map[string]int{
		gerrit.LabelCodeReview:  1,
		gerrit.LabelCommitQueue: 1,
	}))
	require.False(t, checkLabels(ci, map[string]int{
		"Bot-Commit": 1,
	}))
}

func TestGerritRollWaitForLabels(t *testing.T) {
	ts := time.Unix(1700000000, 0).UTC()
	ctx := now.TimeTravelingContext(context.Background(), ts)
	origSleep := sleep
	t.Cleanup(func() {
		sleep = origSleep
	})
	sleep = func(d time.Duration) {
		ts = ts.Add(d)
		ctx.SetTime(ts)
	}

	cfg := &config.GerritConfig{
		Url:     "https://fake-skia-review.googlesource.com",
		Project: "skia",
		Config:  config.GerritConfig_CHROMIUM,
	}
	gc := GerritConfigs[cfg.Config]
	g := gerrit_mocks.NewGerritInterface(t)
	g.On("Config").Return(gc)
	g.On("GetRepoUrl").Return(cfg.Url)

	db := rolls_mocks.NewDB(t)
	db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return(nil, "", nil).Once()
	recent, err := recent_rolls.NewRecentRolls(ctx, db, "test-roller")
	require.NoError(t, err)

	mockDBPut := func(issue *autoroll.AutoRollIssue) {
		db.On("Put", testutils.AnyContext, "test-roller", issue).Return(nil).Once()
		db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return([]*autoroll.AutoRollIssue{issue}, "", nil).Once()
	}

	from := "abcde12345abcde12345abcde12345abcde12345"
	fromRev := &revision.Revision{Id: from}
	to := "fghij67890fghij67890fghij67890fghij67890"
	toRev := &revision.Revision{Id: to}
	urlMock := mockhttpclient.NewURLMock()
	client := urlMock.Client()

	// 1. newGerritRoll waits when labels do not match on the first poll, and
	// succeeds immediately once they match on the second poll.
	ci, issue := makeFakeRoll(t, cfg, 123, from, to, false)
	ciMissingCQ, _ := makeFakeRoll(t, cfg, 123, from, to, false)
	gerrit.UnsetLabels(ciMissingCQ, gc.SetCqLabels)

	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciMissingCQ, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()

	gr, err := newGerritRoll(ctx, cfg, issue, g, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.False(t, gr.IsFinished())
	mockDBPut(issue)
	require.NoError(t, gr.InsertIntoDB(ctx))
	g.AssertExpectations(t)

	// 2. SwitchToDryRun waits until dry run labels are present.
	g.On("SendToDryRun", testutils.AnyContext, ci, "Mode was changed to dry run").Return(nil).Once()
	// First poll still has normal CQ labels (replication lag).
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	// Second poll has dry run labels.
	ciDryRun, _ := makeFakeRoll(t, cfg, 123, from, to, true)
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciDryRun, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	mockDBPut(issue)

	require.NoError(t, gr.SwitchToDryRun(ctx))
	require.True(t, issue.IsDryRun)
	require.False(t, gr.IsDryRunFinished())
	g.AssertExpectations(t)

	// 3. SwitchToNormal waits until normal CQ labels are present.
	g.On("SendToCQ", testutils.AnyContext, ciDryRun, "Mode was changed to normal").Return(nil).Once()
	// First poll still has dry run labels (replication lag).
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciDryRun, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	// Second poll has normal CQ labels.
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	mockDBPut(issue)

	require.NoError(t, gr.SwitchToNormal(ctx))
	require.False(t, issue.IsDryRun)
	require.False(t, gr.IsFinished())
	g.AssertExpectations(t)

	// 4. RemoveFromCQ waits until NoCqLabels are present.
	g.On("RemoveFromCQ", testutils.AnyContext, ci, "Removing CL from commit queue").Return(nil).Once()
	// First poll still has Commit-Queue+2.
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	// Second poll has Commit-Queue: 0.
	ciNoCQ, _ := makeFakeRoll(t, cfg, 123, from, to, false)
	gerrit.SetLabels(ciNoCQ, gc.NoCqLabels)
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciNoCQ, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	mockDBPut(issue)

	require.NoError(t, gr.RemoveFromCQ(ctx))
	g.AssertExpectations(t)

	// 5. Update does not wait for labels even when CQ labels are unset (e.g.
	// when a dry run or CQ attempt finishes).
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciMissingCQ, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	mockDBPut(issue)

	require.NoError(t, gr.Update(ctx))
	require.True(t, gr.IsFinished())
	g.AssertExpectations(t)

	// 6. Close does not wait for labels.
	g.On("Abandon", testutils.AnyContext, ciMissingCQ, "close it!").Return(nil).Once()
	ciAbandoned, _ := makeFakeRoll(t, cfg, 123, from, to, false)
	gerrit.UnsetLabels(ciAbandoned, gc.SetCqLabels)
	ciAbandoned.Status = gerrit.ChangeStatusAbandoned
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ciAbandoned, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(123), int64(1)).Return(nil, nil).Once()
	mockDBPut(issue)

	require.NoError(t, gr.Close(ctx, autoroll.ROLL_RESULT_FAILURE, "close it!"))
	require.True(t, gr.IsClosed())
	g.AssertExpectations(t)

	// 7. newGerritRoll with waitForLabels=false does not wait for CQ labels
	// even if CQ labels are unset and CqFinished/DryRunFinished are false.
	ciNoWait, issueNoWait := makeFakeRoll(t, cfg, 125, from, to, true)
	gerrit.UnsetLabels(ciNoWait, gc.SetDryRunLabels)
	g.On("GetIssueProperties", testutils.AnyContext, int64(125)).Return(ciNoWait, nil).Once()
	g.On("GetTrybotResults", testutils.AnyContext, int64(125), int64(1)).Return(nil, nil).Once()

	grNoWait, err := newGerritRoll(ctx, cfg, issueNoWait, g, client, recent, "http://issue/", fromRev, toRev, false, nil)
	require.NoError(t, err)
	require.True(t, grNoWait.IsDryRunFinished())
	g.AssertExpectations(t)

	// 8. Timeout when labels never match expectation moves on without error.
	ciNeverMatch, issueNeverMatch := makeFakeRoll(t, cfg, 124, from, to, false)
	gerrit.UnsetLabels(ciNeverMatch, gc.SetCqLabels)
	expectedPolls := int(gerritWaitForLabelsTimeout/gerritWaitForLabelsPollInterval) + 1
	g.On("GetIssueProperties", testutils.AnyContext, int64(124)).Return(ciNeverMatch, nil).Times(expectedPolls)
	g.On("GetTrybotResults", testutils.AnyContext, int64(124), int64(1)).Return(nil, nil).Times(expectedPolls)

	grTimeout, err := newGerritRoll(ctx, cfg, issueNeverMatch, g, client, recent, "http://issue/", fromRev, toRev, true, nil)
	require.NoError(t, err)
	require.True(t, grTimeout.IsFinished())
	g.AssertExpectations(t)
}

func setupGerritRollForTest(t *testing.T, status string, committed, dryRun bool) (RollImpl, *gerrit_mocks.GerritInterface, *rolls_mocks.DB, *mockhttpclient.URLMock, *config.GerritConfig, *gerrit.ChangeInfo, *autoroll.AutoRollIssue) {
	t.Helper()
	ctx := context.Background()
	cfg := &config.GerritConfig{
		Url:     "https://fake-skia-review.googlesource.com",
		Project: "skia",
		Config:  config.GerritConfig_ANDROID,
	}
	gc := GerritConfigs[cfg.Config]
	from := "abcde12345abcde12345abcde12345abcde12345"
	to := "fghij67890fghij67890fghij67890fghij67890"

	g := gerrit_mocks.NewGerritInterface(t)
	g.On("Config").Return(gc)
	g.On("GetRepoUrl").Return(cfg.Url)

	db := rolls_mocks.NewDB(t)
	db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return(nil, "", nil).Once()
	recent, err := recent_rolls.NewRecentRolls(ctx, db, "test-roller")
	require.NoError(t, err)

	ci, issue := makeFakeRoll(t, cfg, 123, from, to, dryRun)
	ci.Branch = "main"
	ci.Status = status
	ci.Committed = committed
	g.On("GetIssueProperties", testutils.AnyContext, int64(123)).Return(ci, nil).Once()

	urlMock := mockhttpclient.NewURLMock()
	gr, err := newGerritRoll(ctx, cfg, issue, g, urlMock.Client(), recent, "http://issue/", &revision.Revision{Id: from}, &revision.Revision{Id: to}, false, nil)
	require.NoError(t, err)
	return gr, g, db, urlMock, cfg, ci, issue
}

func mockGitilesHead(t *testing.T, urlMock *mockhttpclient.URLMock, cfg *config.GerritConfig, ci *gerrit.ChangeInfo, commitHash string) {
	t.Helper()
	gitiles_testutils.MockGetCommit(t, urlMock, cfg.Url+"/"+ci.Project, ci.Branch, &gitiles.Commit{
		Commit: commitHash,
		Author: &gitiles.Author{
			Name:  "Author",
			Email: "author@example.com",
			Time:  time.Now().UTC().Format(gitiles.DateFormatNoTZ),
		},
		Committer: &gitiles.Author{
			Name:  "Committer",
			Email: "committer@example.com",
			Time:  time.Now().UTC().Format(gitiles.DateFormatNoTZ),
		},
		Message: "Commit on main",
	})
}

func mockGerritUpdate(t *testing.T, g *gerrit_mocks.GerritInterface, db *rolls_mocks.DB, cfg *config.GerritConfig, issue *autoroll.AutoRollIssue, status string, committed, dryRun bool) {
	t.Helper()
	ciUpdated, _ := makeFakeRoll(t, cfg, issue.Issue, issue.RollingFrom, issue.RollingTo, dryRun)
	ciUpdated.Branch = "main"
	ciUpdated.Status = status
	ciUpdated.Committed = committed
	g.On("GetIssueProperties", testutils.AnyContext, issue.Issue).Return(ciUpdated, nil).Once()
	db.On("Put", testutils.AnyContext, "test-roller", issue).Return(nil).Once()
	db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return([]*autoroll.AutoRollIssue{issue}, "", nil).Once()
}

func TestGerritRollRetryAfterMergeConflict(t *testing.T) {
	ctx := context.Background()

	runTest := func(t *testing.T, dryRun bool) {
		gr, g, db, urlMock, cfg, ci, issue := setupGerritRollForTest(t, gerrit.ChangeStatusNew, false, dryRun)

		// Mock gitiles HEAD moving ahead of the roll commit's parent so rebase is attempted.
		mockGitilesHead(t, urlMock, cfg, ci, "new-head-hash")
		g.On("GetCommit", testutils.AnyContext, int64(123), "1").Return(&gerrit.CommitInfo{
			Commit: "roll-commit-hash",
			Parents: []*gerrit.CommitInfo{
				{Commit: "old-parent-hash"},
			},
		}, nil).Once()
		g.On("Rebase", testutils.AnyContext, ci, "", false).Return(errors.New("409: Change 123 could not be rebased due to a " + gerrit.ErrMergeConflict)).Once()
		g.On("Abandon", testutils.AnyContext, ci, "Failed to rebase due to merge conflict; closing CL.").Return(nil).Once()
		mockGerritUpdate(t, g, db, cfg, issue, gerrit.ChangeStatusAbandoned, false, dryRun)

		// Neither SendToDryRun nor SendToCQ is mocked; calling either would fail the test.
		var err error
		if dryRun {
			err = gr.RetryDryRun(ctx)
		} else {
			err = gr.RetryCQ(ctx)
		}
		require.Error(t, err)
		require.Contains(t, err.Error(), "abandoned due to merge conflict")
		require.True(t, gr.IsClosed())
		require.Equal(t, 0, gr.Attempt())
		g.AssertExpectations(t)
		db.AssertExpectations(t)
		require.True(t, urlMock.Empty())
	}

	t.Run("RetryDryRun", func(t *testing.T) {
		runTest(t, true)
	})
	t.Run("RetryCQ", func(t *testing.T) {
		runTest(t, false)
	})
}

func TestGerritRollRetryClosedCL(t *testing.T) {
	ctx := context.Background()

	t.Run("already closed on entry", func(t *testing.T) {
		gr, g, db, urlMock, _, _, _ := setupGerritRollForTest(t, gerrit.ChangeStatusAbandoned, false, false)
		require.True(t, gr.IsClosed())

		err := gr.RetryCQ(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "already closed")
		require.Equal(t, 0, gr.Attempt())
		g.AssertExpectations(t)
		db.AssertExpectations(t)
		require.True(t, urlMock.Empty())
	})

	t.Run("closed concurrently before rebase", func(t *testing.T) {
		gr, g, db, urlMock, cfg, ci, issue := setupGerritRollForTest(t, gerrit.ChangeStatusNew, false, false)

		mockGitilesHead(t, urlMock, cfg, ci, "new-head-hash")
		g.On("GetCommit", testutils.AnyContext, int64(123), "1").Return(&gerrit.CommitInfo{
			Commit: "roll-commit-hash",
			Parents: []*gerrit.CommitInfo{
				{Commit: "old-parent-hash"},
			},
		}, nil).Once()
		g.On("Rebase", testutils.AnyContext, ci, "", false).Return(errors.New("409: change is abandoned")).Once()
		mockGerritUpdate(t, g, db, cfg, issue, gerrit.ChangeStatusAbandoned, false, false)

		err := gr.RetryCQ(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "change is abandoned")
		require.True(t, gr.IsClosed())
		require.Equal(t, 0, gr.Attempt())
		g.AssertExpectations(t)
		db.AssertExpectations(t)
		require.True(t, urlMock.Empty())
	})

	t.Run("closed concurrently before send", func(t *testing.T) {
		gr, g, db, urlMock, cfg, ci, issue := setupGerritRollForTest(t, gerrit.ChangeStatusNew, false, true)

		mockGitilesHead(t, urlMock, cfg, ci, "same-head-hash")
		g.On("GetCommit", testutils.AnyContext, int64(123), "1").Return(&gerrit.CommitInfo{
			Commit: "roll-commit-hash",
			Parents: []*gerrit.CommitInfo{
				{Commit: "same-head-hash"},
			},
		}, nil).Once()
		g.On("SendToDryRun", testutils.AnyContext, ci, "Dry run failed but there are no new commits. Retrying...").Return(errors.New("409: change is abandoned")).Once()
		mockGerritUpdate(t, g, db, cfg, issue, gerrit.ChangeStatusAbandoned, false, true)

		err := gr.RetryDryRun(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "change is abandoned")
		require.True(t, gr.IsClosed())
		require.Equal(t, 0, gr.Attempt())
		g.AssertExpectations(t)
		db.AssertExpectations(t)
		require.True(t, urlMock.Empty())
	})
}

func TestGerritRollCloseAlreadyClosed(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		status    string
		committed bool
		closeRes  string
		closeMsg  string
	}{
		{
			name:      "already abandoned",
			status:    gerrit.ChangeStatusAbandoned,
			committed: false,
			closeRes:  autoroll.ROLL_RESULT_FAILURE,
			closeMsg:  "Commit queue failed; closing this roll.",
		},
		{
			name:      "already merged",
			status:    gerrit.ChangeStatusMerged,
			committed: true,
			closeRes:  autoroll.ROLL_RESULT_DRY_RUN_SUCCESS,
			closeMsg:  "Repo has passed rev; will open a new dry run.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gr, g, db, _, cfg, _, issue := setupGerritRollForTest(t, tc.status, tc.committed, true)
			require.True(t, gr.IsClosed())

			// Abandon is not mocked; calling it on an already-closed CL would fail the test.
			mockGerritUpdate(t, g, db, cfg, issue, tc.status, tc.committed, true)

			require.NoError(t, gr.Close(ctx, tc.closeRes, tc.closeMsg))
			require.True(t, gr.IsClosed())
			require.Equal(t, tc.closeRes, issue.Result)
			g.AssertExpectations(t)
			db.AssertExpectations(t)
		})
	}
}

func useFastGitHubBackOff(t *testing.T) {
	t.Helper()
	origBackOff := GithubBackOffConfig
	GithubBackOffConfig = &backoff.ExponentialBackOff{
		InitialInterval:     time.Millisecond,
		RandomizationFactor: 0,
		Multiplier:          1.5,
		MaxInterval:         5 * time.Millisecond,
		MaxElapsedTime:      50 * time.Millisecond,
		Clock:               backoff.SystemClock,
	}
	t.Cleanup(func() {
		GithubBackOffConfig = origBackOff
	})
}

func newTestGitHubPR(prNum int, headSHA, title, state string, merged bool, createdAt time.Time) *github_api.PullRequest {
	commitsCount := 1
	login := "roller-bot"
	updatedAt := time.Now().UTC().Round(time.Second)
	return &github_api.PullRequest{
		Number:    &prNum,
		State:     &state,
		Merged:    &merged,
		Commits:   &commitsCount,
		Title:     &title,
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
		Head:      &github_api.PullRequestBranch{SHA: &headSHA},
		User:      &github_api.User{Login: &login},
	}
}

func mockGitHubPRFetch(t *testing.T, urlMock *mockhttpclient.URLMock, pr *github_api.PullRequest, checkRuns []*github_api.CheckRun, statuses []github_api.RepoStatus) {
	t.Helper()
	login := pr.GetUser().GetLogin()
	prNum := pr.GetNumber()
	headSHA := pr.Head.GetSHA()
	urlMock.MockOnce(fmt.Sprintf("https://api.github.com/repos/owner/repo/pulls/%d", prNum), mockhttpclient.MockGetDialogue([]byte(testutils.MarshalJSON(t, pr))))
	urlMock.MockOnce(fmt.Sprintf("https://api.github.com/repos/owner/repo/commits/%s/check-runs", headSHA), mockhttpclient.MockGetDialogue([]byte(testutils.MarshalJSON(t, &github_api.ListCheckRunsResults{CheckRuns: checkRuns}))))
	urlMock.MockOnce(fmt.Sprintf("https://api.github.com/repos/owner/repo/commits/%s/status", headSHA), mockhttpclient.MockGetDialogue([]byte(testutils.MarshalJSON(t, &github_api.CombinedStatus{Statuses: statuses}))))
	urlMock.MockOnce(fmt.Sprintf("https://api.github.com/repos/owner/repo/pulls/%d/commits?per_page=50", prNum), mockhttpclient.MockGetDialogue([]byte(testutils.MarshalJSON(t, []*github_api.RepositoryCommit{
		{Author: &github_api.User{Login: &login}},
	}))))
}

func TestGithubRollCloseAlreadyClosed(t *testing.T) {
	useFastGitHubBackOff(t)

	ctx := context.Background()
	from := "abcde12345abcde12345abcde12345abcde12345"
	fromRev := &revision.Revision{Id: from}
	to := "fghij67890fghij67890fghij67890fghij67890"
	toRev := &revision.Revision{Id: to}
	ghCfg := &config.GitHubConfig{
		RepoOwner: "owner",
		RepoName:  "repo",
	}

	for _, tc := range []struct {
		name     string
		merged   bool
		closeRes string
		closeMsg string
	}{
		{
			name:     "already closed",
			merged:   false,
			closeRes: autoroll.ROLL_RESULT_FAILURE,
			closeMsg: "Commit queue failed; closing this roll.",
		},
		{
			name:     "already merged",
			merged:   true,
			closeRes: autoroll.ROLL_RESULT_DRY_RUN_SUCCESS,
			closeMsg: "Repo has passed rev; will open a new dry run.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			urlMock := mockhttpclient.NewURLMock()
			ghClient, err := github.NewGitHub(ctx, ghCfg.RepoOwner, ghCfg.RepoName, urlMock.Client())
			require.NoError(t, err)

			db := rolls_mocks.NewDB(t)
			db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return(nil, "", nil).Once()
			recent, err := recent_rolls.NewRecentRolls(ctx, db, "test-roller")
			require.NoError(t, err)

			createdAt := time.Now().UTC().Add(-time.Hour).Round(time.Second)
			pr := newTestGitHubPR(123, "deadbeef", "Roll deps", github.CLOSED_STATE, tc.merged, createdAt)

			issue := &autoroll.AutoRollIssue{
				Issue:       int64(pr.GetNumber()),
				IsDryRun:    true,
				RollingFrom: from,
				RollingTo:   to,
			}
			mockGitHubPRFetch(t, urlMock, pr, nil, nil)
			gr, err := newGithubRoll(ctx, issue, ghClient, recent, "https://github.com/owner/repo/pull/", ghCfg, fromRev, toRev, nil)
			require.NoError(t, err)
			require.True(t, gr.IsClosed())

			// Neither AddComment nor ClosePullRequest is mocked; calling either
			// on an already-closed PR would fail the test.
			mockGitHubPRFetch(t, urlMock, pr, nil, nil)
			db.On("Put", testutils.AnyContext, "test-roller", issue).Return(nil).Once()
			db.On("GetRolls", testutils.AnyContext, "test-roller", "").Return([]*autoroll.AutoRollIssue{issue}, "", nil).Once()

			require.NoError(t, gr.Close(ctx, tc.closeRes, tc.closeMsg))
			require.True(t, gr.IsClosed())
			require.Equal(t, tc.closeRes, issue.Result)
			db.AssertExpectations(t)
			require.True(t, urlMock.Empty())
		})
	}
}

func TestUpdateIssueFromGitHubDryRunChecks(t *testing.T) {
	useFastGitHubBackOff(t)

	int64Ptr := func(v int64) *int64 { return &v }
	strPtr := func(v string) *string { return &v }
	ctx := context.Background()

	createdAt := time.Now().UTC().Add(-time.Hour).Round(time.Second)
	autosubmitLabel := github.AUTOSUBMIT_LABEL
	startedAt := github_api.Timestamp{Time: createdAt}

	runCase := func(t *testing.T, isDryRun bool, prState string, checkRuns []*github_api.CheckRun, statuses []github_api.RepoStatus, checksWaitFor []string) *autoroll.AutoRollIssue {
		t.Helper()
		urlMock := mockhttpclient.NewURLMock()
		ghClient, err := github.NewGitHub(ctx, "owner", "repo", urlMock.Client())
		require.NoError(t, err)

		pr := newTestGitHubPR(123, "deadbeef", "Canary roll Skia", prState, false, createdAt)
		if !isDryRun {
			pr.Labels = []*github_api.Label{{Name: &autosubmitLabel}}
		}
		mockGitHubPRFetch(t, urlMock, pr, checkRuns, statuses)

		issue := &autoroll.AutoRollIssue{
			Issue:    int64(pr.GetNumber()),
			IsDryRun: isDryRun,
		}
		_, err = updateIssueFromGitHub(ctx, issue, ghClient, checksWaitFor)
		require.NoError(t, err)
		require.True(t, urlMock.Empty())
		return issue
	}

	t.Run("fails fast on action_required with unfinished downstream checks", func(t *testing.T) {
		issue := runCase(t, true, github.OPEN_STATE,
			[]*github_api.CheckRun{
				{ID: int64Ptr(1), Name: strPtr("Presubmit"), Conclusion: strPtr(github.CHECK_STATE_ACTION_REQUIRED), StartedAt: &startedAt},
				{ID: int64Ptr(2), Name: strPtr("Dashboard Checks"), StartedAt: &startedAt},
				{ID: int64Ptr(3), Name: strPtr("Merge Queue Guard"), StartedAt: &startedAt},
				{ID: int64Ptr(4), Name: strPtr("Google testing"), Conclusion: strPtr(github.CHECK_STATE_SKIPPED), StartedAt: &startedAt},
			},
			[]github_api.RepoStatus{
				{ID: int64Ptr(5), Context: strPtr("flutter-gold"), State: strPtr(github.CHECK_STATE_PENDING), CreatedAt: &createdAt},
				{ID: int64Ptr(6), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_SUCCESS), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.True(t, issue.DryRunFinished)
		require.False(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_FAILURE, issue.Result)
	})

	t.Run("ignores failing checksWaitFor while other dry-run checks are running", func(t *testing.T) {
		issue := runCase(t, true, github.OPEN_STATE,
			[]*github_api.CheckRun{
				{ID: int64Ptr(1), Name: strPtr("Presubmit"), StartedAt: &startedAt},
			},
			[]github_api.RepoStatus{
				{ID: int64Ptr(2), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_FAILURE), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.False(t, issue.DryRunFinished)
		require.False(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_IN_PROGRESS, issue.Result)
		require.Len(t, issue.TryResults, 1)
		require.Equal(t, "Presubmit #1", issue.TryResults[0].Builder)
	})

	t.Run("succeeds dry run when all other checks pass even if checksWaitFor fails", func(t *testing.T) {
		issue := runCase(t, true, github.OPEN_STATE,
			[]*github_api.CheckRun{
				{ID: int64Ptr(1), Name: strPtr("Presubmit"), Conclusion: strPtr(github.CHECK_STATE_SUCCESS), StartedAt: &startedAt},
				{ID: int64Ptr(2), Name: strPtr("Dashboard Checks"), Conclusion: strPtr(github.CHECK_STATE_SUCCESS), StartedAt: &startedAt},
				{ID: int64Ptr(3), Name: strPtr("Merge Queue Guard"), Conclusion: strPtr(github.CHECK_STATE_SUCCESS), StartedAt: &startedAt},
			},
			[]github_api.RepoStatus{
				{ID: int64Ptr(4), Context: strPtr("flutter-gold"), State: strPtr(github.CHECK_STATE_SUCCESS), CreatedAt: &createdAt},
				{ID: int64Ptr(5), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_FAILURE), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.True(t, issue.DryRunFinished)
		require.True(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_SUCCESS, issue.Result)
	})

	t.Run("does not finish dry run when only checksWaitFor checks exist", func(t *testing.T) {
		issue := runCase(t, true, github.OPEN_STATE,
			nil,
			[]github_api.RepoStatus{
				{ID: int64Ptr(1), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_SUCCESS), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.Empty(t, issue.TryResults)
		require.False(t, issue.DryRunFinished)
		require.False(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_IN_PROGRESS, issue.Result)
	})

	t.Run("closed unmerged PR with only checksWaitFor check fails", func(t *testing.T) {
		issue := runCase(t, true, github.CLOSED_STATE,
			nil,
			[]github_api.RepoStatus{
				{ID: int64Ptr(1), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_FAILURE), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.Empty(t, issue.TryResults)
		require.True(t, issue.DryRunFinished)
		require.False(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_FAILURE, issue.Result)
	})

	t.Run("closed unmerged PR with all checks passing fails", func(t *testing.T) {
		issue := runCase(t, true, github.CLOSED_STATE,
			[]*github_api.CheckRun{
				{ID: int64Ptr(1), Name: strPtr("Presubmit"), Conclusion: strPtr(github.CHECK_STATE_SUCCESS), StartedAt: &startedAt},
			},
			nil,
			[]string{"tree-status"},
		)
		require.True(t, issue.DryRunFinished)
		require.False(t, issue.DryRunSuccess)
		require.Equal(t, autoroll.ROLL_RESULT_DRY_RUN_FAILURE, issue.Result)
	})

	t.Run("normal roll preserves checksWaitFor as started when failing", func(t *testing.T) {
		issue := runCase(t, false, github.OPEN_STATE,
			nil,
			[]github_api.RepoStatus{
				{ID: int64Ptr(1), Context: strPtr("tree-status"), State: strPtr(github.CHECK_STATE_FAILURE), CreatedAt: &createdAt},
			},
			[]string{"tree-status"},
		)
		require.Len(t, issue.TryResults, 1)
		require.Equal(t, "tree-status #1", issue.TryResults[0].Builder)
		require.Equal(t, autoroll.TRYBOT_STATUS_STARTED, issue.TryResults[0].Status)
		require.Empty(t, issue.TryResults[0].Result)
	})
}
