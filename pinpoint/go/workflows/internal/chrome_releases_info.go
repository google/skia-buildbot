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
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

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
)

// GetChromeReleasesInfoActivity detects new Chrome releases, submits their info
// to the main branch, and returns a commit position.
func GetChromeReleasesInfoActivity(ctx context.Context, otherBrowsers []BuildInfo, isDev bool) (*ChromeReleaseInfo, error) {
	chromeBuilds, err := getChromeBuilds(ctx, httpClient, chromiumDashUrl)
	if err != nil {
		return nil, skerr.Wrap(err)
	}

	builds := make([]BuildInfo, 0, len(chromeBuilds)+len(otherBrowsers))
	builds = append(builds, chromeBuilds...)
	builds = append(builds, otherBrowsers...)

	client, err := NewGitChromium(ctx)
	if err != nil {
		return nil, skerr.Wrap(err)
	}

	newBuilds, err := filterBuilds(ctx, client.repo, builds)
	if err != nil {
		return nil, skerr.Wrap(err)
	}

	return commitBuildsInfo(ctx, client, newBuilds, isDev)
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

// commitBuildsInfo creates JSON files and uploads the associated commit.
func commitBuildsInfo(ctx context.Context, client *gitClient, builds []BuildInfo, isDev bool) (*ChromeReleaseInfo, error) {
	sklog.Infof("Builds to commit their info: %v", builds)
	if len(builds) == 0 {
		sklog.Infof("No new build was detected.")
		return nil, nil
	}

	ci, err := client.gerritClient.CreateChange(ctx, "chromium/src", "main", cbbCommitMessage, "", "")
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to create Gerrit change.")
	}
	sklog.Infof("Gerrit change created successfully, change ID: %s", ci.Id)
	for _, build := range builds {
		filename := fmt.Sprintf(cbbRefInfoRepo, build.Browser, build.Channel, build.Platform)
		jsonData, err := json.MarshalIndent(build, "", "  ")
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to convert %v to JSON", build)
		}
		err = client.gerritClient.EditFile(ctx, ci, filename, string(jsonData))
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to add %s to Gerrit change", filename)
		}
	}

	err = client.gerritClient.PublishChangeEdit(ctx, ci)
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to publish the change to Gerrit.")
	}
	// Must call GetChange to refresh the ChangeInfo, otherwise SetReview will fail.
	ci, err = client.gerritClient.GetChange(ctx, ci.Id)
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to refresh change info after publishing edit.")
	}

	if isDev {
		// During dev testing, we create the CL but don't submit it.
		return nil, nil
	}

	labels := map[string]int{"Auto-Submit": 1}
	reviewers := []string{"rubber-stamper@appspot.gserviceaccount.com"}
	err = client.gerritClient.SetReview(ctx, ci, "", labels, reviewers, "", nil, "", 0, nil)
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to set review info on Gerrit.")
	}
	sklog.Infof("Change published to Gerrit, change ID: %v", ci.Issue)

	return waitForSubmitCl(ctx, client, ci, builds)
}

// waitForSubmitCl waits for the 'rubber-stamper' to submit uploaded CLs, then
// returns the commit position.
func waitForSubmitCl(ctx context.Context, client *gitClient, ci *gerrit.ChangeInfo, builds []BuildInfo) (releaseInfo *ChromeReleaseInfo, err error) {
	var commitPosition string
	sklog.Infof("Waiting for CL to be submitted.")
	start := time.Now()
	for {
		if time.Since(start) > ClSubmissionTimeout {
			return nil, skerr.Fmt("waitForSubmitCl timeout!")
		}
		// Refresh the change info to get the latest CL status.
		ci, err = client.gerritClient.GetChange(ctx, ci.Id)
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to refresh change info.")
		}
		if ci.Committed {
			commitHash := ci.Patchsets[len(ci.Patchsets)-1].ID
			commit, err := client.gerritClient.GetCommit(ctx, ci.Issue, commitHash)
			if err != nil {
				return nil, skerr.Wrapf(err, "Failed to get commit info")
			}
			re := regexp.MustCompile(clCommitNumber)
			match := re.FindStringSubmatch(commit.Message)
			if len(match) != 2 {
				return nil, skerr.Fmt("Failed to detect Commit Number: %s", commit.Message)
			}
			commitPosition = match[1]
			sklog.Infof("Detected commit number=%s", commitPosition)
			releaseInfo = &ChromeReleaseInfo{
				CommitPosition: commitPosition,
				CommitHash:     commitHash,
				Builds:         builds,
			}
			return releaseInfo, nil
		} else {
			sklog.Infof("CL status: %s", ci.Status)
		}

		time.Sleep(10 * time.Second)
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
