// Copyright 2021 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"flag"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/skerr"
	goldauth "go.skia.org/infra/gold-client/go/auth"
	"go.skia.org/infra/gold-client/go/goldclient"
	"go.skia.org/infra/golden/go/jsonio"
	"go.skia.org/infra/golden/go/types"
	"go.skia.org/infra/puppeteer-tests/bazel/extract_puppeteer_screenshots/extract"
	"go.skia.org/infra/task_driver/go/lib/bazel"
	"go.skia.org/infra/task_driver/go/lib/checkout"
	"go.skia.org/infra/task_driver/go/lib/os_steps"
	"go.skia.org/infra/task_driver/go/td"
)

var (
	// Required properties for this task.
	projectID          = flag.String("project_id", "", "ID of the Google Cloud project.")
	taskID             = flag.String("task_id", "", "ID of this task.")
	taskName           = flag.String("task_name", "", "Name of the task.")
	workDirFlag        = flag.String("workdir", ".", "Working directory.")
	buildbucketBuildID = flag.String("buildbucket_build_id", "", "ID of the Buildbucket build.")
	rbeKey             = flag.String("rbe_key", "", "Path to the service account key to use for RBE.")
	ramdiskSizeGb      = flag.Int("ramdisk_gb", 40, "Size of ramdisk to use, in GB.")
	bazelCacheDir      = flag.String("bazel_cache_dir", "", "Path to the Bazel cache directory.")
	bazelRepoCacheDir  = flag.String("bazel_repo_cache_dir", "", "Path to the Bazel repository cache directory.")

	checkoutFlags = checkout.SetupFlags(nil)

	// Optional flags.
	local  = flag.Bool("local", false, "True if running locally (as opposed to on the bots)")
	output = flag.String("o", "", "If provided, dump a JSON blob of step data to the given file. Prints to stdout if '-' is given.")

	// Various paths.
	workDir string

	gitDir git.Checkout
)

func main() {
	// Setup.
	ctx := td.StartRun(projectID, taskID, taskName, output, local)
	defer td.EndRun(ctx)

	// Compute various directory paths.
	var err error
	workDir, err = os_steps.Abs(ctx, *workDirFlag)
	if err != nil {
		td.Fatal(ctx, err)
	}

	// Check out the code.
	repoState, err := checkout.GetRepoState(checkoutFlags)
	if err != nil {
		td.Fatal(ctx, err)
	}
	gitDir, err = checkout.EnsureGitCheckout(ctx, path.Join(workDir, "repo"), repoState)
	if err != nil {
		td.Fatal(ctx, err)
	}

	// Set up Bazel.
	opts := bazel.BazelOptions{
		CachePath:           *bazelCacheDir,
		RepositoryCachePath: *bazelRepoCacheDir,
	}
	bzl, err := bazel.New(ctx, gitDir.Dir(), *rbeKey, opts)
	if err != nil {
		td.Fatal(ctx, err)
	}

	// Print out the Bazel version for debugging purposes.
	if _, err := bzl.Do(ctx, "version"); err != nil {
		td.Fatal(ctx, err)
	}

	// Run all tests in the repository. The tryjob will fail upon any failing tests.
	//
	// We invoke Bazel with --remote_download_minimal to avoid "no space left on device errors". See
	// https://bazel.build/reference/command-line-reference#flag--remote_download_minimal.
	//
	// We use --remote_download_regex to explicitly download the outputs.zip files, which contain
	// the Puppeteer screenshots required by the uploadPuppeteerScreenshotsToGold step.
	// We also match the puppeteer-test-screenshots directory in case the outputs are not zipped (Bazel 8+).
	// See https://bazel.build/reference/command-line-reference#flag--remote_download_regex.
	if _, err := bzl.DoOnRBE(ctx, "test", "//...", "--remote_download_minimal", "--remote_download_regex=.*(outputs.zip|puppeteer-test-screenshots/.*)", "--test_output=errors"); err != nil {
		td.Fatal(ctx, err)
	}

	// Upload to Gold all screenshots produced by Puppeteer tests in the previous step.
	if err := uploadPuppeteerScreenshotsToGold(ctx); err != nil {
		td.Fatal(ctx, err)
	}
}

func withGoldStepLogs(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, goldclient.LogWriterKey, td.NewLogStream(ctx, "stdout", td.SeverityInfo))
	ctx = context.WithValue(ctx, goldclient.ErrorWriterKey, td.NewLogStream(ctx, "stderr", td.SeverityError))
	if *local {
		// Bypass td's execCtx so GsutilImpl's CombinedOutput buffer is not wrapped into
		// separate Stdout/Stderr MultiWriters that race on concurrent writes.
		ctx = exec.NewContext(ctx, exec.DefaultRun)
	}
	return ctx
}

func goldResultsFromFlags(revision, patchIssue, patchSet, buildbucketID string) (jsonio.GoldResults, error) {
	if (patchIssue == "") != (patchSet == "") {
		return jsonio.GoldResults{}, skerr.Fmt("--patch_issue (%q) and --patch_set (%q) must either both be set or both be empty", patchIssue, patchSet)
	}
	gr := jsonio.GoldResults{
		GitHash: revision,
		Key: map[string]string{
			"build_system":    "bazel",
			types.CorpusField: "infra",
		},
	}
	if patchIssue != "" && patchSet != "" {
		patchsetOrder, err := strconv.Atoi(patchSet)
		if err != nil {
			return jsonio.GoldResults{}, skerr.Wrapf(err, "parsing --patch_set %q as integer", patchSet)
		}
		gr.CodeReviewSystem = "gerrit"
		gr.ContinuousIntegrationSystem = "buildbucket"
		gr.ChangelistID = patchIssue
		gr.PatchsetOrder = patchsetOrder
		gr.TryJobID = buildbucketID
	}
	return gr, nil
}

// uploadPuppeteerScreenshotsToGold gathers all screenshots produced by Puppeteer tests and uploads
// them to Gold.
func uploadPuppeteerScreenshotsToGold(ctx context.Context) error {
	// Extract screenshots.
	puppeteerScreenshotsDir, err := os_steps.TempDir(ctx, "", "puppeteer-screenshots-*")
	if err != nil {
		return err
	}
	if err := td.Do(ctx, td.Props("Extract Puppeteer screenshots"), func(ctx context.Context) error {
		return extract.Extract(gitDir.Dir(), puppeteerScreenshotsDir)
	}); err != nil {
		return err
	}

	// Create working directory for Gold client state.
	goldWorkDir, err := os_steps.TempDir(ctx, "", "gold-workdir-*")
	if err != nil {
		return err
	}

	// Authorize Gold client and attach authenticated network clients to the context.
	var goldCtx context.Context
	if err := td.Do(ctx, td.Props("Authenticate Gold client"), func(_ context.Context) error {
		if *local {
			if err := goldauth.InitGSUtil(goldWorkDir); err != nil {
				return skerr.Wrap(err)
			}
		} else {
			if err := goldauth.InitLUCIAuth(goldWorkDir); err != nil {
				return skerr.Wrap(err)
			}
		}
		authOpt, err := goldauth.LoadAuthOpt(goldWorkDir)
		if err != nil {
			return skerr.Wrap(err)
		}
		if err := authOpt.Validate(); err != nil {
			return skerr.Wrap(err)
		}
		gcsUploader, err := authOpt.GetGCSUploader(ctx)
		if err != nil {
			return skerr.Wrap(err)
		}
		httpClient, err := authOpt.GetHTTPClient()
		if err != nil {
			return skerr.Wrap(err)
		}
		imageDownloader, err := authOpt.GetImageDownloader()
		if err != nil {
			return skerr.Wrap(err)
		}
		goldCtx = goldclient.WithContext(ctx, gcsUploader, httpClient, imageDownloader)
		return nil
	}); err != nil {
		return err
	}

	gr, err := goldResultsFromFlags(*checkoutFlags.Revision, *checkoutFlags.PatchIssue, *checkoutFlags.PatchSet, *buildbucketBuildID)
	if err != nil {
		return skerr.Wrap(err)
	}
	return uploadScreenshotsToGold(goldCtx, puppeteerScreenshotsDir, goldWorkDir, gr)
}

func uploadScreenshotsToGold(ctx context.Context, screenshotsDir, goldWorkDir string, gr jsonio.GoldResults) error {
	// Initialize Gold client and load known hashes and baseline.
	var goldClient *goldclient.CloudClient
	if err := td.Do(ctx, td.Props("Initialize Gold client"), func(ctx context.Context) error {
		ctx = withGoldStepLogs(ctx)
		var err error
		goldClient, err = goldclient.NewCloudClient(goldclient.GoldClientConfig{
			InstanceID: "skia-infra",
			WorkDir:    goldWorkDir,
		})
		if err != nil {
			return skerr.Wrap(err)
		}
		return goldClient.SetSharedConfig(ctx, gr, false)
	}); err != nil {
		return err
	}

	// Add screenshots.
	fileInfos, err := os_steps.ReadDir(ctx, screenshotsDir)
	if err != nil {
		return err
	}
	imageFiles := make([]string, 0, len(fileInfos))
	for _, fileInfo := range fileInfos {
		if !fileInfo.IsDir() {
			imageFiles = append(imageFiles, fileInfo.Name())
		}
	}
	if err := td.Do(ctx, td.Props(fmt.Sprintf("Add %d images to Gold", len(imageFiles))), func(ctx context.Context) error {
		ctx = withGoldStepLogs(ctx)
		for _, fileName := range imageFiles {
			testName := strings.TrimSuffix(fileName, filepath.Ext(fileName))
			if _, err := goldClient.Test(ctx, types.TestName(testName), filepath.Join(screenshotsDir, fileName), "", nil, nil); err != nil {
				return skerr.Wrapf(err, "adding test %q", testName)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// Finalize and upload screenshots to Gold.
	return td.Do(ctx, td.Props("Finalize Gold upload"), func(ctx context.Context) error {
		ctx = withGoldStepLogs(ctx)
		return goldClient.Finalize(ctx)
	})
}
