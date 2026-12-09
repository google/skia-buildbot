// Copyright 2025 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff"
	"go.temporal.io/sdk/temporal"

	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/gitiles"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
)

// BuildInfo fromt the ChromiumDash response.
type BuildInfo struct {
	// Browser contains "chrome", "edge", or "safari".
	Browser string `json:"browser"`

	// Channel contains "stable", "dev", or "technology-preview".
	// (When we receive the data from Chromium Dash, channel names are spelled
	// as "Stable", "Dev", etc, but we normalize it to all lowercase letters.)
	Channel string `json:"channel"`

	// Platform contains "windows", "mac", or "android".
	// (When we receive the data from Chromium Dash, platform names are spelled
	// as "Windows", "Mac", etc, but we normalize it to all lowercase letters.)
	Platform string `json:"platform"`

	// Version contains the latest Chrome build version e.g. `136.0.7103.153`
	Version string `json:"version"`
}

const (
	// chromiumDashUrl response contains the latest Chrome build versions.
	chromiumDashUrl = "https://chromiumdash.appspot.com/fetch_releases"
	// cbbRefInfoRepo is the root of the build info files in the chromium/src.
	cbbRefInfoRepo = "testing/perf/cbb_ref_info/%s/%s/%s.json"
	// cbbCommitMessage provides a default commit message.
	cbbCommitMessage = "Update CBB autoroll for the builds refs\n\nNo-try: true"
	// clCommitNumber to get CL commit number from `git cl status` output.
	// e.g. "  Cr-Commit-Position: refs/heads/main@{#99999}"
	// match[1] == "99999"
	clCommitNumber = ".*Cr-Commit-Position: refs/heads/main@{#(\\d+)}"

	// maxConsecutivePollErrors is the number of consecutive transient GetChange
	// errors tolerated in waitForSubmitCl before failing.
	maxConsecutivePollErrors = 10
)

var (
	// Keys match ChromiumDash and values match the cbb_ref_info subdirectories in chromium/src.
	cbbChannels = map[string]string{
		"Dev":    "dev",
		"Stable": "stable",
	}
	cbbPlatforms = map[string]string{
		"Android": "android",
		"Mac":     "mac",
		"Windows": "windows",
	}

	clCommitNumberRe = regexp.MustCompile(clCommitNumber)

	// errPatchsetNotVisible signals that Gerrit has not yet surfaced the
	// newly published patchset after PublishChangeEdit.
	errPatchsetNotVisible = errors.New("published patchset not yet visible")

	// Backoff and polling intervals, exposed as package variables so unit tests
	// can override them without real sleeps.
	gerritRetryInitialInterval = time.Second
	gerritRetryMaxInterval     = 16 * time.Second
	gerritRetryMaxElapsedTime  = time.Minute
	clSubmitPollInterval       = 10 * time.Second

	// transientGerritErrorSubstrings matches HTTP error strings formatted by
	// go/gerrit for eventual-consistency and transient server failures.
	transientGerritErrorSubstrings = []string{
		"404 not found",
		"(404)",
		"resource not found:",
		"no edit exists",
		"(500)",
		"(502)",
		"(503)",
		"(504)",
		": 500 ",
		": 502 ",
		": 503 ",
		": 504 ",
		"500 internal server error",
		"502 bad gateway",
		"503 service unavailable",
		"504 gateway timeout",
	}
)

// PendingReleaseCL identifies an uploaded CBB ref-info CL awaiting submission.
type PendingReleaseCL struct {
	ChangeID string      `json:"change_id"`
	Builds   []BuildInfo `json:"builds"`
}

// GetChromeReleasesInfoActivity detects new Chrome releases, submits their info
// to the main branch, and returns a commit position.
// Kept for Temporal replay compatibility of in-flight workflows; new runs use
// DetectAndUploadReleasesActivity followed by WaitForClSubmissionActivity.
func GetChromeReleasesInfoActivity(ctx context.Context, otherBrowsers []BuildInfo, isDev bool) (*ChromeReleaseInfo, error) {
	client, pending, err := detectAndUploadReleases(ctx, otherBrowsers, isDev)
	if err != nil || pending == nil {
		return nil, err
	}
	return waitForSubmitCl(ctx, client.gerritClient, pending.ChangeID, pending.Builds)
}

// DetectAndUploadReleasesActivity detects new browser releases against
// chromium/src HEAD, uploads a Gerrit CL with the updated ref files, and hands
// it to rubber-stamper for submission. Returns nil when no new builds are
// detected or when running in dev mode.
func DetectAndUploadReleasesActivity(ctx context.Context, otherBrowsers []BuildInfo, isDev bool) (*PendingReleaseCL, error) {
	_, pending, err := detectAndUploadReleases(ctx, otherBrowsers, isDev)
	return pending, err
}

// WaitForClSubmissionActivity polls an already-uploaded Gerrit CL until
// rubber-stamper submits it, then returns the resulting commit position.
func WaitForClSubmissionActivity(ctx context.Context, pending *PendingReleaseCL) (*ChromeReleaseInfo, error) {
	if pending == nil || pending.ChangeID == "" {
		return nil, nil
	}
	client, err := NewGitChromium(ctx)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	return waitForSubmitCl(ctx, client.gerritClient, pending.ChangeID, pending.Builds)
}

func detectAndUploadReleases(ctx context.Context, otherBrowsers []BuildInfo, isDev bool) (*gitClient, *PendingReleaseCL, error) {
	chromeBuilds, err := getChromeBuilds(ctx, httpClient, chromiumDashUrl)
	if err != nil {
		return nil, nil, skerr.Wrap(err)
	}

	builds := make([]BuildInfo, 0, len(chromeBuilds)+len(otherBrowsers))
	builds = append(builds, chromeBuilds...)
	builds = append(builds, otherBrowsers...)

	client, err := NewGitChromium(ctx)
	if err != nil {
		return nil, nil, skerr.Wrap(err)
	}

	newBuilds, err := filterBuilds(ctx, client.repo, builds)
	if err != nil {
		return nil, nil, skerr.Wrap(err)
	}

	pending, err := uploadBuildsInfo(ctx, client.gerritClient, newBuilds, isDev)
	if err != nil {
		return nil, nil, err
	}
	return client, pending, nil
}

type buildInfoEx struct {
	buildInfo         *BuildInfo
	comparableVersion []byte
}

// getChromeBuilds gets the latest Chrome builds for each supported channel/platform from ChromiumDash.
func getChromeBuilds(ctx context.Context, client *http.Client, url string) ([]BuildInfo, error) {
	resp, err := httputils.GetWithContext(ctx, client, url)
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to get ChromiumDash response")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, skerr.Fmt("unexpected ChromiumDash status: %s", resp.Status)
	}
	var builds []BuildInfo
	if err := json.NewDecoder(resp.Body).Decode(&builds); err != nil {
		return nil, skerr.Wrapf(err, "failed to decode ChromiumDash response")
	}

	// A map to store the latest build for each supported channel/platform.
	// Its keys have the format "stable,mac".
	latestBuilds := make(map[string]buildInfoEx)
	for _, build := range builds {
		if _, found := cbbChannels[build.Channel]; !found {
			continue
		}
		if _, found := cbbPlatforms[build.Platform]; !found {
			continue
		}
		build.Browser = "chrome"
		build.Channel = cbbChannels[build.Channel]
		build.Platform = cbbPlatforms[build.Platform]
		key := build.Channel + "," + build.Platform
		comparableVersion, err := versionToBytes(build.Version)
		if err != nil {
			sklog.Errorf("Chrome with invalid version %s, ignored", build.Version)
			continue
		}
		existingBuild, found := latestBuilds[key]
		if found && bytes.Compare(comparableVersion, existingBuild.comparableVersion) <= 0 {
			continue
		}
		latestBuilds[key] = buildInfoEx{
			buildInfo:         &build,
			comparableVersion: comparableVersion,
		}
	}

	result := make([]BuildInfo, 0, len(latestBuilds))
	for _, buildEx := range latestBuilds {
		result = append(result, *buildEx.buildInfo)
	}

	return result, nil
}

// filterBuilds removes builds whose version already matches chromium/src main.
func filterBuilds(ctx context.Context, repo gitiles.GitilesRepo, builds []BuildInfo) ([]BuildInfo, error) {
	newBuilds := make([]BuildInfo, 0, len(builds))
	for _, build := range builds {
		repoPath := fmt.Sprintf(cbbRefInfoRepo, build.Browser, build.Channel, build.Platform)
		content, err := repo.ReadFile(ctx, repoPath)
		if err != nil {
			if errors.Is(err, gitiles.ErrNotFound) {
				sklog.Infof("No history found for %s", repoPath)
				newBuilds = append(newBuilds, build)
				continue
			}
			return nil, skerr.Wrapf(err, "failed to read %s from chromium/src", repoPath)
		}

		var repoBuild BuildInfo
		if err := json.Unmarshal(content, &repoBuild); err != nil {
			return nil, skerr.Wrapf(err, "failed to parse %s", repoPath)
		}
		if build.Version == repoBuild.Version {
			sklog.Infof("Version did not change. repo: %v, detected: %v", repoBuild, build)
			continue
		}

		newBuilds = append(newBuilds, build)
	}
	return newBuilds, nil
}

func isTransientGerritError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, gerrit.ErrNotFound) ||
		errors.Is(err, errPatchsetNotVisible) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	lowerMsg := strings.ToLower(err.Error())
	for _, substr := range transientGerritErrorSubstrings {
		if strings.Contains(lowerMsg, substr) {
			return true
		}
	}
	return false
}

// retryTransientGerrit retries op with bounded exponential backoff on transient
// Gerrit eventual-consistency and server errors, stopping immediately on
// permanent 4xx errors or context cancellation.
func retryTransientGerrit(ctx context.Context, opName string, op func() error) error {
	exp := &backoff.ExponentialBackOff{
		InitialInterval:     gerritRetryInitialInterval,
		RandomizationFactor: 0.5,
		Multiplier:          2,
		MaxInterval:         gerritRetryMaxInterval,
		MaxElapsedTime:      gerritRetryMaxElapsedTime,
		Clock:               backoff.SystemClock,
	}
	return skerr.Wrap(backoff.Retry(func() error {
		err := op()
		if err == nil {
			return nil
		}
		if !isTransientGerritError(err) {
			return backoff.Permanent(err)
		}
		sklog.Warningf("Transient Gerrit error during %s, retrying: %v", opName, err)
		return err
	}, backoff.WithContext(exp, ctx)))
}

// uploadBuildsInfo creates JSON files, uploads a Gerrit CL, and hands it to
// rubber-stamper for submission. Returns nil when builds is empty or isDev is true.
func uploadBuildsInfo(ctx context.Context, gc gerrit.GerritInterface, builds []BuildInfo, isDev bool) (pending *PendingReleaseCL, retErr error) {
	sklog.Infof("Builds to commit their info: %v", builds)
	if len(builds) == 0 {
		sklog.Infof("No new build was detected.")
		return nil, nil
	}

	ci, err := gc.CreateChange(ctx, "chromium/src", "main", cbbCommitMessage, "", "")
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to create Gerrit change.")
	}
	sklog.Infof("Gerrit change created successfully, change ID: %s", ci.Id)

	// Abandon the draft CL if a failure occurs before SetReview hands it off
	// to rubber-stamper, so incomplete or empty CLs are not left orphaned.
	defer func() {
		if retErr == nil {
			return
		}
		abandonCtx := context.WithoutCancel(ctx)
		if gerritRetryMaxElapsedTime > 0 {
			var cancel context.CancelFunc
			abandonCtx, cancel = context.WithTimeout(abandonCtx, gerritRetryMaxElapsedTime)
			defer cancel()
		}
		abandonErr := retryTransientGerrit(abandonCtx, "Abandon", func() error {
			return gc.Abandon(abandonCtx, ci, "Abandoning incomplete CBB autoroll CL after error")
		})
		if abandonErr != nil {
			sklog.Errorf("Failed to abandon incomplete Gerrit change %s: %v", ci.Id, abandonErr)
		}
	}()

	for _, build := range builds {
		filename := fmt.Sprintf(cbbRefInfoRepo, build.Browser, build.Channel, build.Platform)
		jsonData, err := json.MarshalIndent(build, "", "  ")
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to convert %v to JSON", build)
		}
		err = retryTransientGerrit(ctx, fmt.Sprintf("EditFile(%s)", filename), func() error {
			editErr := gc.EditFile(ctx, ci, filename, string(jsonData))
			if editErr != nil && strings.Contains(editErr.Error(), gerrit.ErrNoChanges) {
				sklog.Infof("No changes for %s in Gerrit change %s, skipping.", filename, ci.Id)
				return nil
			}
			return skerr.Wrap(editErr)
		})
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to add %s to Gerrit change", filename)
		}
	}

	err = retryTransientGerrit(ctx, "PublishChangeEdit", func() error {
		return gc.PublishChangeEdit(ctx, ci)
	})
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to publish the change to Gerrit.")
	}

	// Refresh ChangeInfo and wait for the published patchset (patchset 2+) to
	// become visible; otherwise SetReview votes on empty patchset 1.
	var refreshed *gerrit.ChangeInfo
	err = retryTransientGerrit(ctx, "GetChange", func() error {
		var getErr error
		refreshed, getErr = gc.GetChange(ctx, ci.Id)
		if getErr != nil {
			return skerr.Wrap(getErr)
		}
		if len(refreshed.Patchsets) < 2 {
			return skerr.Wrap(errPatchsetNotVisible)
		}
		return nil
	})
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to refresh change info after publishing edit.")
	}
	ci = refreshed

	if isDev {
		// During dev testing, we create the CL but don't submit it.
		return nil, nil
	}

	labels := map[string]int{"Auto-Submit": 1}
	reviewers := []string{"rubber-stamper@appspot.gserviceaccount.com"}
	err = retryTransientGerrit(ctx, "SetReview", func() error {
		return gc.SetReview(ctx, ci, "", labels, reviewers, "", nil, "", 0, nil)
	})
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to set review info on Gerrit.")
	}
	sklog.Infof("Change published to Gerrit, change ID: %v", ci.Issue)

	return &PendingReleaseCL{
		ChangeID: ci.Id,
		Builds:   builds,
	}, nil
}

// waitForSubmitCl waits for the 'rubber-stamper' to submit an uploaded CL, then
// returns the commit position.
func waitForSubmitCl(ctx context.Context, gc gerrit.GerritInterface, changeID string, builds []BuildInfo) (*ChromeReleaseInfo, error) {
	sklog.Infof("Waiting for CL %s to be submitted.", changeID)
	start := time.Now()
	consecutivePollErrors := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, skerr.Wrapf(err, "waitForSubmitCl canceled while waiting for CL %s", changeID)
		}
		if time.Since(start) > ClSubmissionTimeout {
			//nolint:wrapcheck // temporal error must be propagated raw
			return nil, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("waitForSubmitCl timeout waiting for CL %s", changeID),
				"CLSubmissionTimeout",
				nil,
			)
		}

		ci, err := gc.GetChange(ctx, changeID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, skerr.Wrapf(ctx.Err(), "waitForSubmitCl canceled while polling CL %s", changeID)
			}
			if !isTransientGerritError(err) {
				return nil, skerr.Wrapf(err, "Failed to refresh change info.")
			}
			consecutivePollErrors++
			sklog.Warningf("Transient GetChange error while polling CL %s (%d/%d): %v", changeID, consecutivePollErrors, maxConsecutivePollErrors, err)
			if consecutivePollErrors >= maxConsecutivePollErrors {
				return nil, skerr.Wrapf(err, "Failed to refresh change info after %d consecutive errors", consecutivePollErrors)
			}
		} else {
			consecutivePollErrors = 0
			if ci.Status == gerrit.ChangeStatusAbandoned {
				//nolint:wrapcheck // temporal error must be propagated raw
				return nil, temporal.NewNonRetryableApplicationError(
					fmt.Sprintf("CL %s was abandoned before submission", changeID),
					"CLAbandoned",
					nil,
				)
			}
			if ci.Committed {
				if len(ci.Patchsets) == 0 {
					return nil, skerr.Fmt("committed CL %s has no patchsets", changeID)
				}
				commitHash := ci.Patchsets[len(ci.Patchsets)-1].ID
				var commit *gerrit.CommitInfo
				err := retryTransientGerrit(ctx, "GetCommit", func() error {
					var commitErr error
					commit, commitErr = gc.GetCommit(ctx, ci.Issue, commitHash)
					return skerr.Wrap(commitErr)
				})
				if err != nil {
					return nil, skerr.Wrapf(err, "Failed to get commit info")
				}
				match := clCommitNumberRe.FindStringSubmatch(commit.Message)
				if len(match) != 2 {
					return nil, skerr.Fmt("Failed to detect Commit Number: %s", commit.Message)
				}
				commitPosition := match[1]
				sklog.Infof("Detected commit number=%s", commitPosition)
				return &ChromeReleaseInfo{
					CommitPosition: commitPosition,
					CommitHash:     commitHash,
					Builds:         builds,
				}, nil
			}
			sklog.Infof("CL status: %s", ci.Status)
		}

		select {
		case <-ctx.Done():
			return nil, skerr.Wrapf(ctx.Err(), "waitForSubmitCl canceled while waiting for CL %s", changeID)
		case <-time.After(clSubmitPollInterval):
		}
	}
}

// versionToBytes converts a version string into a byte slice that can be lexicographically
// compared. Each component of the version string is converted to a 4-byte big-endian
// representation.
func versionToBytes(version string) ([]byte, error) {
	parts := strings.Split(version, ".")
	if len(parts) != 4 {
		return nil, skerr.Fmt("invalid version format: %s", version)
	}

	versionBytes := make([]byte, 0, 16)
	for _, part := range parts {
		val, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return nil, skerr.Wrapf(err, "invalid version component: %s", part)
		}
		buf := make([]byte, 4)
		binary.BigEndian.PutUint32(buf, uint32(val))
		versionBytes = append(versionBytes, buf...)
	}
	return versionBytes, nil
}
