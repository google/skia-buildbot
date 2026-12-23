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

	"go.skia.org/infra/cd/go/build_config"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_driver/go/td"
)

func runBuild(ctx context.Context, commit, repo, workspace, username, email, configPath, buildName string) error {
	ctx = td.StartStep(ctx, td.Props("Run Build"))
	defer td.EndStep(ctx)

	configPath = strings.TrimSpace(configPath)
	if err := build_config.ValidateRelativePath(configPath); err != nil {
		return td.FailStep(ctx, skerr.Wrapf(err, "invalid --%s", flagConfig))
	}

	buildName = strings.TrimSpace(buildName)
	if buildName == "" {
		return td.FailStep(ctx, skerr.Fmt("--%s must not be empty", flagBuild))
	}

	imageTag, err := computeImageTag(ctx, username, commit)
	if err != nil {
		return td.FailStep(ctx, err)
	}

	if _, err := initGitAuth(ctx, email); err != nil {
		return td.FailStep(ctx, err)
	}

	checkoutDir, err := shallowClone(ctx, repo, commit)
	if err != nil {
		return td.FailStep(ctx, err)
	}

	var cfg *build_config.BuildsConfig
	if err := td.Do(ctx, td.Props(fmt.Sprintf("Load %s", configPath)), func(ctx context.Context) error {
		var readErr error
		cfg, readErr = build_config.ReadFile(filepath.Join(checkoutDir, configPath))
		return readErr
	}); err != nil {
		return td.FailStep(ctx, err)
	}

	spec, ok := cfg.Find(buildName)
	if !ok {
		return td.FailStep(ctx, skerr.Fmt("build %q not found in %s", buildName, configPath))
	}

	imageInfo := &buildImagesJSON{
		Images:           make([]*SingleImageInfo, 0, len(spec.Bazel.Targets)),
		UpdateRefsInRepo: spec.UpdateRefsInRepo,
	}
	if err := td.Do(ctx, td.Props(fmt.Sprintf("Build %s", spec.Name)), func(ctx context.Context) error {
		for _, target := range spec.Bazel.Targets {
			tags := imageTags(target.Image, imageTag, commit)
			if err := bazelRun(ctx, checkoutDir, target.Target, target.Image, tags, spec.Bazel.ExtraArgs); err != nil {
				return err
			}
			imageInfo.Images = append(imageInfo.Images, &SingleImageInfo{
				Image: target.Image,
				Tag:   imageTag,
			})
		}
		return nil
	}); err != nil {
		return td.FailStep(ctx, err)
	}

	if err := writeBuildImagesJSON(ctx, workspace, imageInfo); err != nil {
		return td.FailStep(ctx, err)
	}
	return nil
}
