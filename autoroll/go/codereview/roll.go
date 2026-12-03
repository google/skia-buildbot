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
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff"
	github_api "github.com/google/go-github/v29/github"

	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/autoroll/go/recent_rolls"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/autoroll/go/state_machine"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/github"
	"go.skia.org/infra/go/gitiles"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/travisci"
)

const (
	// GitHubPRDurationForChecks is the duration after a PR is created that
	// checks should be looked at.
	GitHubPRDurationForChecks = time.Minute * 15

	// gerritWaitForLabelsTimeout is the maximum amount of time to wait for
	// Gerrit labels to match what we set after uploading or modifying a CL.
	gerritWaitForLabelsTimeout = 5 * time.Minute

	// gerritWaitForLabelsPollInterval is the polling interval when waiting for
	// Gerrit labels to match expectation.
	gerritWaitForLabelsPollInterval = 10 * time.Second
)

var (
	// sleep is used for waiting between Gerrit label polls and may be
	// overridden in tests.
	sleep = time.Sleep

	// Create exponential backoff config to use for Github calls.
	//
	// The below example demonstrates what a series of
	// retries will look like. retry_interval is 10 seconds,
	// randomization_factor is 0.5, multiplier is 2 and the max_interval is 3
	// minutes. For 5 tries the sequence will be (values in seconds) and
	// assuming we go over the max_elapsed_time on the 5th try:
	//
	//  attempt#      retry_interval      randomized_interval
	//  1              10                 [5,   15]
	//  2              20                 [10,  30]
	//  3              40                 [20,  60]
	//  4              60                 [30,  90]
	//  5             120                 backoff.Stop
	GithubBackOffConfig = &backoff.ExponentialBackOff{
		InitialInterval:     10 * time.Second,
		RandomizationFactor: 0.5,
		Multiplier:          2,
		MaxInterval:         3 * time.Minute,
		MaxElapsedTime:      5 * time.Minute,
		Clock:               backoff.SystemClock,
	}
)

// RollImpl describes the behavior of an autoroll CL.
type RollImpl interface {
	state_machine.RollCLImpl

	// Insert the roll into the DB.
	InsertIntoDB(ctx context.Context) error
}

// updateIssueFromGerrit loads details about the issue from the Gerrit API and
// updates the AutoRollIssue accordingly.
func updateIssueFromGerrit(ctx context.Context, cfg *config.GerritConfig, a *autoroll.AutoRollIssue, g gerrit.GerritInterface) (*gerrit.ChangeInfo, error) {
	info, err := g.GetIssueProperties(ctx, a.Issue)
	if err != nil {
		return nil, fmt.Errorf("Failed to get issue properties: %s", err)
	}
	if cfg.CanQueryTrybots() {
		// Use try results from the most recent non-trivial patchset.
		if len(info.Patchsets) == 0 {
			return nil, fmt.Errorf("Issue %d has no patchsets!", a.Issue)
		}
		nontrivial := info.GetNonTrivialPatchSets()
		if len(nontrivial) == 0 {
			msg := fmt.Sprintf("No non-trivial patchsets for %d; trivial patchsets:\n", a.Issue)
			for _, ps := range info.Patchsets {
				msg += fmt.Sprintf("  %+v\n", ps)
			}
			return nil, errors.New(msg)
		}
		tries, err := g.GetTrybotResults(ctx, a.Issue, nontrivial[len(nontrivial)-1].Number)
		if err != nil {
			return nil, fmt.Errorf("Failed to retrieve try results: %s", err)
		}
		tryResults, err := autoroll.TryResultsFromBuildbucket(tries)
		if err != nil {
			return nil, fmt.Errorf("Failed to process try results: %s", err)
		}
		a.TryResults = tryResults
	}
	if err := updateIssueFromGerritChangeInfo(a, info, g.Config()); err != nil {
		return nil, fmt.Errorf("Failed to convert issue format: %s", err)
	}
	return info, nil
}

// updateIssueFromGerritChangeInfo updates the AutoRollIssue instance based on
// the given gerrit.ChangeInfo.
func updateIssueFromGerritChangeInfo(i *autoroll.AutoRollIssue, ci *gerrit.ChangeInfo, gc *gerrit.Config) error {
	if i.Issue != ci.Issue {
		return fmt.Errorf("CL ID %d differs from existing issue number %d!", ci.Issue, i.Issue)
	}
	i.CqFinished = !i.IsDryRun && !gc.CqRunning(ci)
	i.CqSuccess = !i.IsDryRun && gc.CqSuccess(ci)
	i.DryRunFinished = i.IsDryRun && !gc.DryRunRunning(ci)
	i.DryRunSuccess = i.IsDryRun && gc.DryRunSuccess(ci, gc.DryRunUsesTryjobResults && i.AllTrybotsSucceeded())

	ps := make([]int64, 0, len(ci.Patchsets))
	for _, p := range ci.Patchsets {
		ps = append(ps, p.Number)
	}
	i.Closed = ci.IsClosed()
	i.Committed = ci.Committed
	i.Created = ci.Created
	i.Modified = ci.Updated
	i.Patchsets = ps
	i.Subject = ci.Subject
	for idx, ps := range ci.Patchsets {
		if ps.Uploader.Email != ci.Owner.Email {
			if idx == len(ci.Patchsets)-1 && strings.Contains(ps.Uploader.Email, "gserviceaccount") {
				// Gerrit CLs are often rebased by the commit queue before submitting. We don't
				// consider this to be human intervention.
			} else {
				i.HumanIntervened = true
			}
			break
		}
	}
	i.Result = autoroll.RollResult(i)
	// TODO(borenet): If this validation fails, it's likely that it will
	// continue to fail indefinitely, resulting in a stuck roller.
	// Additionally, this AutoRollIssue instance persists in the AutoRoller
	// for its entire lifetime; it's possible to partially fail to update
	// it and end up in an inconsistent state.
	return i.Validate()
}

// gerritRoll is an implementation of RollImpl.
type gerritRoll struct {
	ci               *gerrit.ChangeInfo
	issue            *autoroll.AutoRollIssue
	issueUrl         string
	finishedCallback func(context.Context, RollImpl) error
	g                gerrit.GerritInterface
	gitiles          *gitiles.Repo
	recent           *recent_rolls.RecentRolls
	retrieveRoll     func(context.Context) (*gerrit.ChangeInfo, error)
	result           string
	rollingFrom      *revision.Revision
	rollingTo        *revision.Revision
}

// getLabels extracts the currently-set label values from the given ChangeInfo.
func getLabels(ci *gerrit.ChangeInfo) map[string][]int {
	rv := make(map[string][]int, len(ci.Labels))
	for k, entry := range ci.Labels {
		vals := make([]int, 0, len(entry.All))
		for _, detail := range entry.All {
			vals = append(vals, detail.Value)
		}
		rv[k] = vals
	}
	return rv
}

// checkLabels checks whether the labels on the ChangeInfo match expectation,
// logging a warning if they do not.
func checkLabels(ci *gerrit.ChangeInfo, expected map[string]int) bool {
	actual := getLabels(ci)
	for k, wantVal := range expected {
		if !slices.Contains(actual[k], wantVal) {
			sklog.Warningf("Labels on CL %d do not match expectation; wanted %v, have %v", ci.Issue, expected, actual)
			return false
		}
	}
	return true
}

// newGerritRoll obtains a gerritRoll instance from the given Gerrit issue
// number.
func newGerritRoll(ctx context.Context, cfg *config.GerritConfig, issue *autoroll.AutoRollIssue, g gerrit.GerritInterface, client *http.Client, recent *recent_rolls.RecentRolls, issueUrlBase string, rollingFrom, rollingTo *revision.Revision, waitForLabels bool, cb func(context.Context, RollImpl) error) (RollImpl, error) {
	var expectedLabels map[string]int
	if waitForLabels {
		expectedLabels = gerrit.MergeLabels(g.Config().SelfApproveLabels, g.Config().SetCqLabels)
		if issue.IsDryRun {
			expectedLabels = g.Config().SetDryRunLabels
		}
	}
	r := &gerritRoll{
		issue:            issue,
		issueUrl:         fmt.Sprintf("%s%d", issueUrlBase, issue.Issue),
		finishedCallback: cb,
		g:                g,
		recent:           recent,
		retrieveRoll: func(ctx context.Context) (*gerrit.ChangeInfo, error) {
			return updateIssueFromGerrit(ctx, cfg, issue, g)
		},
		rollingFrom: rollingFrom,
		rollingTo:   rollingTo,
	}
	if err := r.retrieve(ctx, expectedLabels); err != nil {
		return nil, err
	}
	gitilesRepo, err := gitiles.NewRepoWithClient(g.GetRepoUrl()+"/"+r.ci.Project, client)
	if err != nil {
		return nil, err
	}
	r.gitiles = gitilesRepo
	return r, nil
}

// See documentation for RollImpl interface.
func (r *gerritRoll) InsertIntoDB(ctx context.Context) error {
	return r.recent.Add(ctx, r.issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) AddComment(ctx context.Context, msg string) error {
	return r.g.AddComment(ctx, r.ci, msg)
}

// Helper function for modifying a roll CL which might fail due to the CL being
// closed by a human or some other process, in which case we don't want to error
// out.
func (r *gerritRoll) withModify(ctx context.Context, action string, expectedLabels map[string]int, fn func() error) error {
	if err := fn(); err != nil {
		// It's possible that somebody abandoned the CL (or the CL
		// landed) while we were working. If that's the case, log an
		// error and move on.
		if err2 := r.Update(ctx); err2 != nil {
			return fmt.Errorf("Failed to %s with error:\n%s\nAnd failed to update it with error:\n%s", action, err, err2)
		}
		if r.ci.IsClosed() {
			sklog.Errorf("Attempted to %s but it is already closed! Error: %s", action, err)
			return nil
		}
		return err
	}
	return r.update(ctx, expectedLabels)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) Close(ctx context.Context, result, msg string) error {
	r.result = result
	if r.IsClosed() {
		sklog.Infof("Issue %d is already closed; skipping abandon.", r.ci.Issue)
		return r.Update(ctx)
	}
	sklog.Infof("Closing issue %d (result %q) with message: %s", r.ci.Issue, result, msg)
	return r.withModify(ctx, "close the CL", nil, func() error {
		return r.g.Abandon(ctx, r.ci, msg)
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsClosed() bool {
	return r.issue.Closed
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsFinished() bool {
	return r.IsClosed() || r.issue.CqFinished
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsSuccess() bool {
	return r.issue.CqSuccess
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsCommitted() bool {
	return r.issue.Committed
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsDryRunFinished() bool {
	return r.issue.DryRunFinished
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsDryRunSuccess() bool {
	return r.issue.DryRunSuccess
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IsManual() bool {
	return r.issue.Manual
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) Result() string {
	return autoroll.RollResult(r.issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) RollingTo() *revision.Revision {
	return r.rollingTo
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) RollingFrom() *revision.Revision {
	return r.rollingFrom
}

func errorIfHumanIntervened(issue *autoroll.AutoRollIssue) error {
	if issue.HumanIntervened {
		return skerr.Fmt("refusing to make changes to this CL because a human intervened")
	}
	return nil
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) SwitchToDryRun(ctx context.Context) error {
	if err := errorIfHumanIntervened(r.issue); err != nil {
		return skerr.Wrap(err)
	}
	return r.withModify(ctx, "switch the CL to dry run", r.g.Config().SetDryRunLabels, func() error {
		if err := r.g.SendToDryRun(ctx, r.ci, "Mode was changed to dry run"); err != nil {
			return skerr.Wrap(err)
		}
		r.issue.IsDryRun = true
		return nil
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) SwitchToNormal(ctx context.Context) error {
	if err := errorIfHumanIntervened(r.issue); err != nil {
		return skerr.Wrap(err)
	}
	return r.withModify(ctx, "switch the CL out of dry run", r.g.Config().SetCqLabels, func() error {
		if err := r.g.SendToCQ(ctx, r.ci, "Mode was changed to normal"); err != nil {
			return err
		}
		r.issue.IsDryRun = false
		return nil
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) RemoveFromCQ(ctx context.Context) error {
	return r.withModify(ctx, "remove CQ labels", r.g.Config().NoCqLabels, func() error {
		return r.g.RemoveFromCQ(ctx, r.ci, "Removing CL from commit queue")
	})
}

// maybeRebaseCL determines whether the CL needs to be rebased and does so if
// necessary. Returns true if the CL was abandoned due to a merge conflict,
// which guards against calling SendToCQ/SendToDryRun if Gerrit returns a stale
// open status immediately after Abandon.
func (r *gerritRoll) maybeRebaseCL(ctx context.Context) (bool, error) {
	abandoned := false
	head, err := r.gitiles.Details(ctx, r.ci.Branch)
	if err != nil {
		return abandoned, skerr.Wrap(err)
	}
	rollCommit, err := r.g.GetCommit(ctx, r.ci.Issue, r.ci.Patchsets[len(r.ci.Patchsets)-1].ID)
	if err != nil {
		return abandoned, skerr.Wrap(err)
	}
	if len(rollCommit.Parents) == 0 {
		sklog.Errorf("Commit %s returned by Gerrit.GetCommit has no parents.", rollCommit.Commit)
	} else if rollCommit.Parents[0].Commit != head.Hash {
		sklog.Infof("HEAD is %s and CL is based on %s; attempting rebase.", head.Hash, rollCommit.Parents[0].Commit)
		if err := r.g.Rebase(ctx, r.ci, "", false); err != nil {
			if strings.Contains(err.Error(), gerrit.ErrMergeConflict) {
				if err2 := r.g.Abandon(ctx, r.ci, "Failed to rebase due to merge conflict; closing CL."); err2 != nil {
					return abandoned, skerr.Wrapf(err, "failed to rebase due to merge conflict and failed to abandon CL with: %s", err2)
				}
				abandoned = true
			} else if strings.Contains(err.Error(), gerrit.ErrCannotRebaseMergeCommits) {
				// Ignore this error; ideally we shouldn't have tried to rebase
				// the CL.
				sklog.Warningf("Cannot rebase merge commit; details: %+v", rollCommit)
			} else {
				return abandoned, skerr.Wrap(err)
			}
		}
		return abandoned, r.Update(ctx)
	}
	return abandoned, nil
}

// retry rebases the CL if needed and invokes send, returning an error without
// calling send if the CL is closed or abandoned due to a merge conflict.
func (r *gerritRoll) retry(ctx context.Context, action string, expectedLabels map[string]int, isDryRun bool, send func() error) error {
	if err := errorIfHumanIntervened(r.issue); err != nil {
		return skerr.Wrap(err)
	}
	if r.IsClosed() {
		return skerr.Fmt("failed to %s: CL %d is already closed", action, r.ci.Issue)
	}
	abandoned, err := r.maybeRebaseCL(ctx)
	if err != nil {
		if abandoned {
			return skerr.Wrapf(err, "failed to %s: CL %d was abandoned due to merge conflict, and failed to update CL", action, r.ci.Issue)
		}
		if err2 := r.Update(ctx); err2 != nil {
			return skerr.Wrapf(err, "failed to %s and failed to update CL with: %s", action, err2)
		}
		return skerr.Wrap(err)
	}
	if abandoned {
		return skerr.Fmt("failed to %s: CL %d was abandoned due to merge conflict", action, r.ci.Issue)
	}
	if r.IsClosed() {
		return skerr.Fmt("failed to %s: CL %d is closed", action, r.ci.Issue)
	}
	if err := send(); err != nil {
		if err2 := r.Update(ctx); err2 != nil {
			return skerr.Wrapf(err, "failed to %s and failed to update CL with: %s", action, err2)
		}
		return skerr.Wrap(err)
	}
	r.issue.IsDryRun = isDryRun
	r.issue.Attempt++
	r.issue.AttemptStart = time.Now()
	return r.update(ctx, expectedLabels)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) RetryCQ(ctx context.Context) error {
	return r.retry(ctx, "retry the CQ", r.g.Config().SetCqLabels, false, func() error {
		return r.g.SendToCQ(ctx, r.ci, "CQ failed but there are no new commits. Retrying...")
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) RetryDryRun(ctx context.Context) error {
	return r.retry(ctx, "retry the CQ (dry run)", r.g.Config().SetDryRunLabels, true, func() error {
		return r.g.SendToDryRun(ctx, r.ci, "Dry run failed but there are no new commits. Retrying...")
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) Update(ctx context.Context) error {
	return r.update(ctx, nil)
}

func (r *gerritRoll) update(ctx context.Context, expectedLabels map[string]int) error {
	alreadyClosed := r.IsClosed()
	if err := r.retrieve(ctx, expectedLabels); err != nil {
		return err
	}
	if r.result != "" {
		r.issue.Result = r.result
	}
	if err := r.recent.Update(ctx, r.issue); err != nil {
		return err
	}
	if r.IsClosed() && !alreadyClosed && r.finishedCallback != nil {
		return r.finishedCallback(ctx, r)
	}
	return nil
}

func (r *gerritRoll) retrieve(ctx context.Context, expectedLabels map[string]int) error {
	start := now.Now(ctx)
	for {
		ci, err := r.retrieveRoll(ctx)
		if err != nil {
			return err
		}
		r.ci = ci
		if r.IsClosed() || checkLabels(r.ci, expectedLabels) {
			return nil
		}
		if now.Now(ctx).Sub(start) >= gerritWaitForLabelsTimeout {
			sklog.Warningf("Labels on CL %d still do not match expectation after %s; moving on...", r.ci.Issue, gerritWaitForLabelsTimeout)
			return nil
		}
		sleep(gerritWaitForLabelsPollInterval)
	}
}

// See documentation for state_machine.RollClImpl interface.
func (r *gerritRoll) Attempt() int {
	return r.issue.Attempt
}

// See documentation for state_machine.RollClImpl interface.
func (r *gerritRoll) AttemptStart() time.Time {
	return r.issue.AttemptStart
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IssueID() string {
	return fmt.Sprintf("%d", r.issue.Issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *gerritRoll) IssueURL() string {
	return r.issueUrl
}

// githubRoll is an implementation of RollImpl.
// TODO(rmistry): Add tests after a code-review abstraction later exists.
type githubRoll struct {
	finishedCallback func(context.Context, RollImpl) error
	g                *github.GitHub
	issue            *autoroll.AutoRollIssue
	issueUrl         string
	pullRequest      *github_api.PullRequest
	recent           *recent_rolls.RecentRolls
	result           string
	retrieveRoll     func(context.Context) (*github_api.PullRequest, error)
	rollingFrom      *revision.Revision
	rollingTo        *revision.Revision
	t                *travisci.TravisCI
}

// updateIssueFromGitHub loads details about the pull request from the GitHub
// API and updates the AutoRollIssue accordingly.
func updateIssueFromGitHub(ctx context.Context, a *autoroll.AutoRollIssue, g *github.GitHub, checksWaitFor []string) (*github_api.PullRequest, error) {

	// Retrieve the pull request from github using exponential backoff.
	var pullRequest *github_api.PullRequest
	var err error
	getPullRequestFunc := func() error {
		pullRequest, err = g.GetPullRequest(int(a.Issue))
		return err
	}
	if err := backoff.Retry(getPullRequestFunc, GithubBackOffConfig); err != nil {
		return nil, skerr.Wrapf(err, "Failed to get pull request for %d", a.Issue)
	}

	// Get all checks for this pull request using exponential backoff.
	var checks []*github.Check
	getChecksFunc := func() error {
		checks, err = g.GetChecks(pullRequest.Head.GetSHA())
		return err
	}
	if err := backoff.Retry(getChecksFunc, GithubBackOffConfig); err != nil {
		return nil, skerr.Wrapf(err, "Failed to get checks for %d", a.Issue)
	}
	if a.IsDryRun && len(checksWaitFor) > 0 {
		// Ignore checksWaitFor checks (eg. tree-status) during dry runs because the PR
		// will not be submitted.
		filteredChecks := make([]*github.Check, 0, len(checks))
		for _, check := range checks {
			if !slices.Contains(checksWaitFor, check.Name) {
				filteredChecks = append(filteredChecks, check)
			}
		}
		checks = filteredChecks
		checksWaitFor = nil
	}
	// Convert checks to try results.
	a.TryResults = autoroll.TryResultsFromGithubChecks(checks, checksWaitFor)

	// Retrieve all commits for this pull request using exponential backoff.
	var commits []*github_api.RepositoryCommit
	getCommitsFunc := func() error {
		commits, err = g.ListCommits(ctx, *pullRequest.Number)
		return err
	}
	if err := backoff.Retry(getCommitsFunc, GithubBackOffConfig); err != nil {
		return nil, skerr.Wrapf(err, "Failed to get commits for %d", a.Issue)
	}

	// Update the issue.
	if err := updateIssueFromGitHubPullRequest(a, pullRequest, commits); err != nil {
		return nil, fmt.Errorf("Failed to convert issue format: %s", err)
	}

	return pullRequest, nil
}

// updateIssueFromGitHubPullRequest updates the AutoRollIssue instance based on the
// given PullRequest.
func updateIssueFromGitHubPullRequest(i *autoroll.AutoRollIssue, pullRequest *github_api.PullRequest, commits []*github_api.RepositoryCommit) error {
	prNum := int64(pullRequest.GetNumber())
	if i.Issue != prNum {
		return fmt.Errorf("Pull request number %d differs from existing issue number %d!", prNum, i.Issue)
	}
	doesWaitingForTreeLabelExist := false
	for _, l := range pullRequest.Labels {
		if l.GetName() == github.AUTOSUBMIT_LABEL {
			doesWaitingForTreeLabelExist = true
			break
		}
	}

	isDirty := pullRequest.GetMergeableState() == github.MERGEABLE_STATE_DIRTY
	if i.IsDryRun {
		i.CqFinished = false
		i.CqSuccess = false
		// Merged, closed (unmerged), and merge-conflicted PRs are final states
		// and don't need to wait for GitHubPRDurationForChecks.
		if pullRequest.GetMerged() {
			i.DryRunFinished = true
			i.DryRunSuccess = true
		} else if isDirty || pullRequest.GetState() == github.CLOSED_STATE {
			i.DryRunFinished = true
			i.DryRunSuccess = false
		} else if time.Since(pullRequest.GetCreatedAt()) > GitHubPRDurationForChecks {
			// The roller should not be looking at github checks to determine when the dry run passes,
			// it should be relying on the project's "commit queue" to do this instead.
			// Flutter's merge bot does not handle dry runs yet. https://github.com/flutter/flutter/issues/61955
			// has been filed to add this functionality.
			//
			// Sometimes the github API does not return the correct number of checks, try to workaround
			// this by only looking at a PR if it is > GITHUB_PR_DURATION_FOR_CHECKS old (Flutter's merge
			// bot waits for 1 hour).
			//
			// Failing fast via AtleastOneTrybotFailure relies on GitHub.GetChecks returning only
			// the latest run per check name (ListCheckRunsForRef default filter=latest) and latest
			// status per context, since GitHub TryResults include the check ID in Builder.
			i.DryRunFinished = len(i.TryResults) > 0 && (i.AllTrybotsFinished() || i.AtleastOneTrybotFailure())
			i.DryRunSuccess = i.DryRunFinished && len(i.TryResults) > 0 && i.AllTrybotsSucceeded()
		} else {
			i.DryRunFinished = false
			i.DryRunSuccess = false
		}
	} else {
		i.CqFinished = pullRequest.GetState() == github.CLOSED_STATE || pullRequest.GetMerged() || !doesWaitingForTreeLabelExist || isDirty
		i.CqSuccess = pullRequest.GetMerged()
		i.DryRunFinished = false
		i.DryRunSuccess = false
	}

	ps := make([]int64, 0, *pullRequest.Commits)
	for i := 1; i <= *pullRequest.Commits; i++ {
		ps = append(ps, int64(i))
	}
	i.Closed = pullRequest.GetState() == github.CLOSED_STATE
	i.Committed = pullRequest.GetMerged()
	i.Created = pullRequest.GetCreatedAt()
	i.Modified = pullRequest.GetUpdatedAt()
	i.Patchsets = ps
	i.Subject = pullRequest.GetTitle()
	prAuthor := pullRequest.GetUser().GetLogin()
	if prAuthor == "" {
		sklog.Warningf("Pull request has no author: %+v", pullRequest)
	}
	for _, commit := range commits {
		commitAuthor := commit.GetAuthor().GetLogin()
		if commitAuthor == "" {
			sklog.Warningf("Commit has no author: %+v", commit)
		}
		if commitAuthor != prAuthor {
			i.HumanIntervened = true
			break
		}
	}
	i.Result = autoroll.RollResult(i)

	// TODO(borenet): If this validation fails, it's likely that it will
	// continue to fail indefinitely, resulting in a stuck roller.
	// Additionally, this AutoRollIssue instance persists in the AutoRoller
	// for its entire lifetime; it's possible to partially fail to update
	// it and end up in an inconsistent state.
	return i.Validate()
}

// newGithubRoll obtains a githubRoll instance from the given Gerrit issue number.
func newGithubRoll(ctx context.Context, issue *autoroll.AutoRollIssue, g *github.GitHub, recent *recent_rolls.RecentRolls, issueUrlBase string, config *config.GitHubConfig, rollingFrom, rollingTo *revision.Revision, cb func(context.Context, RollImpl) error) (RollImpl, error) {
	pullRequest, err := updateIssueFromGitHub(ctx, issue, g, config.ChecksWaitFor)
	if err != nil {
		return nil, err
	}
	return &githubRoll{
		finishedCallback: cb,
		g:                g,
		issue:            issue,
		issueUrl:         fmt.Sprintf("%s%d", issueUrlBase, issue.Issue),
		pullRequest:      pullRequest,
		recent:           recent,
		retrieveRoll: func(ctx context.Context) (*github_api.PullRequest, error) {
			return updateIssueFromGitHub(ctx, issue, g, config.ChecksWaitFor)
		},
		rollingFrom: rollingFrom,
		rollingTo:   rollingTo,
	}, nil
}

// See documentation for state_machine.RollImpl interface.
func (r *githubRoll) InsertIntoDB(ctx context.Context) error {
	return r.recent.Add(ctx, r.issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) AddComment(ctx context.Context, msg string) error {
	return r.g.AddComment(r.pullRequest.GetNumber(), msg)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) Close(ctx context.Context, result, msg string) error {
	r.result = result
	if r.IsClosed() {
		sklog.Infof("Pull request %d is already closed; skipping close.", r.pullRequest.GetNumber())
		return r.Update(ctx)
	}
	sklog.Infof("Closing pull request %d (result %q) with message: %s", r.pullRequest.GetNumber(), result, msg)
	return r.withModify(ctx, "close the pull request", func() error {
		if err := r.g.AddComment(r.pullRequest.GetNumber(), msg); err != nil {
			return err
		}
		_, err := r.g.ClosePullRequest(r.pullRequest.GetNumber())
		return err
	})
}

// Helper function for modifying a roll CL which might fail due to the CL being
// closed by a human or some other process, in which case we don't want to error
// out.
func (r *githubRoll) withModify(ctx context.Context, action string, fn func() error) error {
	if err := fn(); err != nil {
		// It's possible that somebody abandoned the CL (or the CL
		// landed) while we were working. If that's the case, log an
		// error and move on.
		if err2 := r.Update(ctx); err2 != nil {
			return fmt.Errorf("Failed to %s with error:\n%s\nAnd failed to update it with error:\n%s", action, err, err2)
		}
		if r.pullRequest.GetState() == github.CLOSED_STATE {
			sklog.Errorf("Attempted to %s but it is already closed! Error: %s", action, err)
			return nil
		}
		return err
	}
	return r.Update(ctx)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) Update(ctx context.Context) error {
	alreadyClosed := r.IsClosed()
	pullRequest, err := r.retrieveRoll(ctx)
	if err != nil {
		return err
	}
	r.pullRequest = pullRequest
	if r.result != "" {
		r.issue.Result = r.result
	}
	if err := r.recent.Update(ctx, r.issue); err != nil {
		return err
	}
	if r.IsClosed() && !alreadyClosed && r.finishedCallback != nil {
		return r.finishedCallback(ctx, r)
	}
	return nil
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsClosed() bool {
	return r.issue.Closed
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsFinished() bool {
	return r.issue.CqFinished
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsSuccess() bool {
	return r.issue.CqSuccess
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsCommitted() bool {
	return r.issue.Committed
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsDryRunFinished() bool {
	return r.issue.DryRunFinished
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsDryRunSuccess() bool {
	return r.issue.DryRunSuccess
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IsManual() bool {
	return r.issue.Manual
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) Result() string {
	return autoroll.RollResult(r.issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) RollingTo() *revision.Revision {
	return r.rollingTo
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) RollingFrom() *revision.Revision {
	return r.rollingFrom
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) SwitchToDryRun(ctx context.Context) error {
	return r.withModify(ctx, "switch the CL to dry run", func() error {
		if err := r.g.RemoveLabel(r.pullRequest.GetNumber(), github.AUTOSUBMIT_LABEL); err != nil {
			return err
		}
		r.issue.IsDryRun = true
		return nil
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) SwitchToNormal(ctx context.Context) error {
	return r.withModify(ctx, "switch the CL out of dry run", func() error {
		if err := r.g.AddLabel(r.pullRequest.GetNumber(), github.AUTOSUBMIT_LABEL); err != nil {
			return err
		}
		r.issue.IsDryRun = false
		return nil
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) RemoveFromCQ(ctx context.Context) error {
	return r.withModify(ctx, "remove CQ labels", func() error {
		return r.g.RemoveLabel(r.pullRequest.GetNumber(), github.AUTOSUBMIT_LABEL)
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) RetryCQ(ctx context.Context) error {
	return r.withModify(ctx, "re-trigger checks and re-apply the waiting for green label", func() error {
		if err := r.g.ReRequestLatestCheckSuite(r.pullRequest.Head.GetSHA()); err != nil {
			return err
		}
		if err := r.g.AddLabel(r.pullRequest.GetNumber(), github.AUTOSUBMIT_LABEL); err != nil {
			return err
		}
		r.issue.IsDryRun = false
		r.issue.Attempt++
		r.issue.AttemptStart = time.Now()
		return nil
	})
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) RetryDryRun(ctx context.Context) error {
	return r.withModify(ctx, "re-trigger checks", func() error {
		if err := r.g.ReRequestLatestCheckSuite(r.pullRequest.Head.GetSHA()); err != nil {
			return err
		}
		r.issue.IsDryRun = true
		r.issue.Attempt++
		r.issue.AttemptStart = time.Now()
		return nil
	})
}

// See documentation for state_machine.RollClImpl interface.
func (r *githubRoll) Attempt() int {
	return r.issue.Attempt
}

// See documentation for state_machine.RollClImpl interface.
func (r *githubRoll) AttemptStart() time.Time {
	return r.issue.AttemptStart
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IssueID() string {
	return fmt.Sprintf("%d", r.issue.Issue)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *githubRoll) IssueURL() string {
	return r.issueUrl
}
