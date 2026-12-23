// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/task_driver/go/td"
)

func computeImageTag(ctx context.Context, username, commit string) (string, error) {
	if len(commit) < 7 {
		return "", skerr.Fmt("Invalid commit %q; expected at least 7 characters", commit)
	}
	timestamp := now.Now(ctx).UTC().Format("2006-01-02T15_04_05Z")
	return fmt.Sprintf("%s-%s-%s-%s", timestamp, username, commit[:7], "clean"), nil
}

// prepareBuild clones repo at commit, creates the timestamped Docker tag, and
// checks the optional freeze file. When frozen is true, an empty
// build-images.json has already been written.
func prepareBuild(ctx context.Context, commit, repo, workspace, username, freezeFile string) (checkoutDir, imageTag string, frozen bool, err error) {
	imageTag, err = computeImageTag(ctx, username, commit)
	if err != nil {
		return "", "", false, err
	}
	checkoutDir, err = shallowClone(ctx, repo, commit)
	if err != nil {
		return "", "", false, err
	}

	if freezeFile != "" {
		if err := td.Do(ctx, td.Props("Check Freeze File"), func(ctx context.Context) error {
			if _, err := os.Stat(filepath.Join(checkoutDir, freezeFile)); err == nil {
				frozen = true
			} else if !os.IsNotExist(err) {
				return skerr.Wrap(err)
			}
			return nil
		}); err != nil {
			return "", "", false, err
		}
		if frozen {
			if err := td.Do(ctx, td.Props(fmt.Sprintf("Freeze file %q exists; skipping build", freezeFile)), func(ctx context.Context) error {
				sklog.Infof("Freeze file %q exists; skipping build.", freezeFile)
				return writeBuildImagesJSON(ctx, workspace, &buildImagesJSON{
					Images: []*SingleImageInfo{},
				})
			}); err != nil {
				return "", "", false, err
			}
			return "", "", true, nil
		}
	}
	return checkoutDir, imageTag, false, nil
}

func imageTags(imagePath, imageTag, commit string) []string {
	return []string{
		fmt.Sprintf("louhi_ws/%s:%s", imagePath, imageTag),
		fmt.Sprintf("louhi_ws/%s:git-%s", imagePath, commit),
		fmt.Sprintf("louhi_ws/%s:latest", imagePath),
	}
}

func tagImage(ctx context.Context, cwd, srcTag string, tags []string) error {
	for _, tag := range tags {
		if _, err := exec.RunCwd(ctx, cwd, "docker", "tag", srcTag, tag); err != nil {
			return err
		}
	}
	return nil
}
