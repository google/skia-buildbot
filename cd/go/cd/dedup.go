// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cd

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
)

const (
	dedupSearchLimit  = 50
	dedupDefaultOwner = "self"
)

var (
	dedupTopicSegmentRegex = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// CLDedupOptions configures Gerrit open-CL deduplication by topic.
type CLDedupOptions struct {
	Gerrit gerrit.GerritInterface
	// Owner is the Gerrit search owner qualifier. Defaults to "self" when empty
	// so searches always match the authenticated Gerrit account.
	Owner   string
	Project string
	Topic   string
}

// ValidateDedupTopic validates a Gerrit topic name used for CL deduplication.
// Topics are embedded in both Git push refspecs (,topic=...) and unquoted
// Gerrit search queries (topic:...), so each slash-delimited segment must
// satisfy git check-ref-format and Gerrit query syntax.
func ValidateDedupTopic(topic string) error {
	if topic == "" {
		return nil
	}
	if strings.HasPrefix(topic, "-") {
		return skerr.Fmt("invalid dedup topic %q: must not start with '-'", topic)
	}
	for _, seg := range strings.Split(topic, "/") {
		if seg == "" || !dedupTopicSegmentRegex.MatchString(seg) ||
			strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") ||
			strings.HasSuffix(strings.ToLower(seg), ".lock") || strings.Contains(seg, "..") {
			return skerr.Fmt("invalid dedup topic %q: segments must match [A-Za-z0-9._-]+ without leading/trailing '.', '..', or '.lock'", topic)
		}
	}
	return nil
}

// ParseGerritRepoURL derives the Gerrit host URL and project name from a
// googlesource.com Git remote URL (e.g.
// "https://skia.googlesource.com/k8s-config.git" ->
// "https://skia-review.googlesource.com", "k8s-config").
func ParseGerritRepoURL(repoURL string) (string, string, error) {
	repoURL = strings.TrimSpace(repoURL)
	gerritURL, err := gerrit.GerritURLFromRepoURL(repoURL)
	if err != nil {
		return "", "", skerr.Wrap(err)
	}
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", "", skerr.Wrap(err)
	}
	project := strings.TrimPrefix(u.Path, "/a/")
	project = strings.Trim(project, "/")
	project = strings.TrimSuffix(project, ".git")
	project = strings.Trim(project, "/")
	if project == "" {
		return "", "", skerr.Fmt("repo URL %q is missing a project path", repoURL)
	}
	return gerritURL, project, nil
}

func targetBranchFromPushTarget(pushTarget string) string {
	const marker = "refs/for/"
	idx := strings.Index(pushTarget, marker)
	if idx < 0 {
		return git.MainBranch
	}
	branch := pushTarget[idx+len(marker):]
	if pct := strings.IndexByte(branch, '%'); pct >= 0 {
		branch = branch[:pct]
	}
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" {
		return git.MainBranch
	}
	return branch
}

func appendTopicToPushTarget(pushTarget, topic string) string {
	if topic == "" {
		return pushTarget
	}
	if strings.Contains(pushTarget, "%") {
		if strings.HasSuffix(pushTarget, "%") {
			return pushTarget + "topic=" + topic
		}
		return pushTarget + ",topic=" + topic
	}
	return pushTarget + "%topic=" + topic
}

func isNewerCL(a, b *gerrit.ChangeInfo) bool {
	if !a.Created.Equal(b.Created) {
		return a.Created.After(b.Created)
	}
	return a.Issue > b.Issue
}

// IsNoNewChangesPushError reports whether a git push error is Gerrit's
// "(no new changes)" rejection.
func IsNoNewChangesPushError(output string, err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(output), "(no new changes)") ||
		strings.Contains(strings.ToLower(err.Error()), "(no new changes)")
}

func isAlreadyClosedAbandonError(ctx context.Context, g gerrit.GerritInterface, cl *gerrit.ChangeInfo, err error) bool {
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "change is abandoned") || strings.Contains(lower, "change is merged") {
		return true
	}
	if strings.Contains(err.Error(), "(409)") || strings.Contains(lower, "409 conflict") {
		latest, getErr := g.GetChange(ctx, gerrit.FullChangeId(cl))
		if getErr == nil && latest.IsClosed() {
			return true
		}
	}
	return false
}

func abandonSupersededCLs(ctx context.Context, g gerrit.GerritInterface, cls []*gerrit.ChangeInfo, msg string) error {
	var errs []error
	for _, cl := range cls {
		sklog.Infof("Abandoning open CL %s: %s", g.Url(cl.Issue), msg)
		if err := g.Abandon(ctx, cl, msg); err != nil {
			if isAlreadyClosedAbandonError(ctx, g, cl, err) {
				sklog.Infof("Skipping abandon for already-closed CL %s: %s", g.Url(cl.Issue), err)
				continue
			}
			errs = append(errs, skerr.Wrapf(err, "abandoning superseded CL %d", cl.Issue))
		}
	}
	return errors.Join(errs...)
}

// findOpenCLsForDedup searches for open CLs in dedup.Topic and returns the
// newest confirmed-open CL whose Change-Id should be reused (if any), along
// with any extra confirmed-open duplicates to abandon after push.
func findOpenCLsForDedup(ctx context.Context, pushTarget string, dedup *CLDedupOptions) (*gerrit.ChangeInfo, []*gerrit.ChangeInfo, error) {
	owner := dedup.Owner
	if owner == "" {
		owner = dedupDefaultOwner
	}
	branch := targetBranchFromPushTarget(pushTarget)
	openCLs, err := dedup.Gerrit.Search(ctx, dedupSearchLimit, false,
		gerrit.SearchOwner(owner),
		gerrit.SearchProject(dedup.Project),
		gerrit.SearchBranch(branch),
		gerrit.SearchTopic(dedup.Topic),
		gerrit.SearchStatus(gerrit.ChangeStatusOpen),
	)
	if err != nil {
		return nil, nil, skerr.Wrapf(err, "searching open CLs for topic %q", dedup.Topic)
	}
	if len(openCLs) == 0 {
		return nil, nil, nil
	}

	sorted := slices.Clone(openCLs)
	sort.Slice(sorted, func(i, j int) bool {
		return isNewerCL(sorted[i], sorted[j])
	})

	var reuseCL *gerrit.ChangeInfo
	var duplicatesToAbandon []*gerrit.ChangeInfo
	for _, cl := range sorted {
		// Gerrit search is eventually consistent, so reload each candidate
		// before reusing its Change-Id or abandoning it.
		details, err := dedup.Gerrit.GetChange(ctx, gerrit.FullChangeId(cl))
		if err != nil {
			if errors.Is(err, gerrit.ErrNotFound) {
				continue
			}
			return nil, nil, skerr.Wrapf(err, "checking status of CL %d", cl.Issue)
		}
		if details.Status != gerrit.ChangeStatusNew || details.Topic != dedup.Topic || details.Branch != branch {
			continue
		}
		if reuseCL == nil && details.ChangeId != "" {
			reuseCL = details
			continue
		}
		duplicatesToAbandon = append(duplicatesToAbandon, details)
	}
	return reuseCL, duplicatesToAbandon, nil
}
