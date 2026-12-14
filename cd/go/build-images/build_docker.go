// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_driver/go/td"
)

func validateRelativePath(flagName, p string, allowEmpty bool) error {
	if p == "" {
		if allowEmpty {
			return nil
		}
		return skerr.Fmt("--%s must not be empty", flagName)
	}
	if filepath.IsAbs(p) {
		return skerr.Fmt("--%s %q must be a relative path", flagName, p)
	}
	cleaned := filepath.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return skerr.Fmt("--%s %q must not escape its base directory", flagName, p)
	}
	if !allowEmpty && cleaned == "." {
		return skerr.Fmt("--%s %q must specify a file path", flagName, p)
	}
	return nil
}

func buildDocker(ctx context.Context, commit, repo, workspace, username, email, buildDir, buildScript, appName, imagePath, freezeFile string) error {
	ctx = td.StartStep(ctx, td.Props("Build Docker Image"))
	defer td.EndStep(ctx)

	if len(commit) < 7 {
		return td.FailStep(ctx, skerr.Fmt("Invalid commit %q; expected at least 7 characters", commit))
	}
	if err := validateRelativePath("build-dir", buildDir, true); err != nil {
		return td.FailStep(ctx, err)
	}
	if err := validateRelativePath("build-script", buildScript, false); err != nil {
		return td.FailStep(ctx, err)
	}
	if appName == "" {
		return td.FailStep(ctx, skerr.Fmt("--app-name must not be empty"))
	}
	if imagePath == "" {
		return td.FailStep(ctx, skerr.Fmt("--image-path must not be empty"))
	}
	if _, err := initGitAuth(ctx, email); err != nil {
		return td.FailStep(ctx, err)
	}

	checkoutDir, imageTag, frozen, err := prepareBuild(ctx, commit, repo, workspace, username, freezeFile)
	if err != nil {
		return td.FailStep(ctx, err)
	}
	if frozen {
		return nil
	}

	scriptDir := filepath.Join(checkoutDir, buildDir)
	scriptPath := filepath.Join(scriptDir, buildScript)
	tags := imageTags(imagePath, imageTag, commit)
	if err := dockerRun(ctx, scriptDir, scriptPath, imageTag, appName, tags); err != nil {
		return td.FailStep(ctx, err)
	}
	if err := writeBuildImagesJSON(ctx, workspace, &buildImagesJSON{
		Images: []*SingleImageInfo{{
			Image: imagePath,
			Tag:   imageTag,
		}},
	}); err != nil {
		return td.FailStep(ctx, err)
	}
	return nil
}

// dockerRun executes the repository's Docker build script and applies the given
// tags to the resulting local image.
func dockerRun(ctx context.Context, cwd, scriptPath, imageTag, appName string, tags []string) error {
	ctx = td.StartStep(ctx, td.Props(fmt.Sprintf("Build %s", appName)))
	defer td.EndStep(ctx)

	cmd := &exec.Command{
		Name: scriptPath,
		Dir:  cwd,
		Env: []string{
			"SKIP_UPLOAD=1",
			fmt.Sprintf("TAG=%s", imageTag),
		},
		InheritEnv: true,
	}
	if err := exec.Run(ctx, cmd); err != nil {
		return td.FailStep(ctx, err)
	}
	if err := tagImage(ctx, cwd, appName, tags); err != nil {
		return td.FailStep(ctx, err)
	}
	return nil
}
