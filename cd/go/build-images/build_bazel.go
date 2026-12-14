// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"strings"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_driver/go/td"
)

type containerToBuild struct {
	bazelTarget string
	imageURI    string
}

func buildBazel(ctx context.Context, commit, repo, workspace, username, email string, targets []string, extraArgs []string, freezeFile string) error {
	ctx = td.StartStep(ctx, td.Props("Build Images"))
	defer td.EndStep(ctx)

	if _, err := initGitAuth(ctx, email); err != nil {
		return td.FailStep(ctx, err)
	}

	toBuild := make([]containerToBuild, 0, len(targets))
nextTarget:
	for _, target := range targets {
		targetSplit := strings.Split(target, ":")
		if len(targetSplit) != 3 {
			return td.FailStep(ctx, skerr.Fmt("Invalid target specification %q; expected \"//bazel-target:bazel-target:gcr.io/image/path\"", target))
		}
		bazelTarget := strings.Join(targetSplit[:2], ":")
		imagePath := targetSplit[2]

		c := containerToBuild{bazelTarget: bazelTarget, imageURI: imagePath}
		// Make sure we don't build the same target twice
		for _, x := range toBuild {
			if c == x {
				continue nextTarget
			}
		}
		toBuild = append(toBuild, c)
	}

	checkoutDir, imageTag, frozen, err := prepareBuild(ctx, commit, repo, workspace, username, freezeFile)
	if err != nil {
		return td.FailStep(ctx, err)
	}
	if frozen {
		return nil
	}

	// Perform the builds.
	imageInfo := &buildImagesJSON{
		Images: make([]*SingleImageInfo, 0, len(toBuild)),
	}
	for _, c := range toBuild {
		bazelTarget, imagePath := c.bazelTarget, c.imageURI
		tags := imageTags(imagePath, imageTag, commit)
		imageInfo.Images = append(imageInfo.Images, &SingleImageInfo{
			Image: imagePath,
			Tag:   imageTag,
		})
		if err := bazelRun(ctx, checkoutDir, bazelTarget, imagePath, tags, extraArgs); err != nil {
			return td.FailStep(ctx, err)
		}
	}
	return writeBuildImagesJSON(ctx, workspace, imageInfo)
}

// bazelRun executes `bazel run` for the given target and applies the given tag
// to the resulting image.
func bazelRun(ctx context.Context, cwd, target, imageURI string, tags []string, extraArgs []string) error {
	ctx = td.StartStep(ctx, td.Props(fmt.Sprintf("Build %s", target)))
	defer td.EndStep(ctx)

	cmd := []string{"bazelisk", "run"}
	if extraArgs != nil {
		cmd = append(cmd, extraArgs...)
	}
	cmd = append(cmd, target)
	if _, err := exec.RunCwd(ctx, cwd, cmd...); err != nil {
		return td.FailStep(ctx, err)
	}
	srcTag := fmt.Sprintf("%s:latest", imageURI)
	if err := tagImage(ctx, cwd, srcTag, tags); err != nil {
		return td.FailStep(ctx, err)
	}
	return nil
}
