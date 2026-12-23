// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build_config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse_ValidConfig(t *testing.T) {
	const raw = `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      extra_args:
        - --config=remote
        - --remote_download_toplevel
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git
  - name: task-scheduler
    trigger: commit
    trigger_path_filters:
      - task_scheduler/**
      - go/**
    bazel:
      targets:
        - target: //task_scheduler:load_task_scheduler_be
          image: gcr.io/skia-public/task-scheduler-be
        - target: //:load_root_tool
          image: gcr.io/skia-public/root-tool
  - name: prober.v2_test
    trigger: commit
    bazel:
      targets:
        - target: //prober/go/proberk:load_proberk
          image: gcr.io/skia-public/proberk
`
	cfg, err := Parse([]byte(raw))
	require.NoError(t, err)

	expected := &BuildsConfig{
		Builds: []BuildSpec{
			{
				Name:    "helloworld",
				Trigger: TriggerManual,
				Bazel: &BazelBuildSpec{
					ExtraArgs: []string{"--config=remote", "--remote_download_toplevel"},
					Targets: []BazelTarget{
						{
							Target: "//helloworld:load_helloworld",
							Image:  "gcr.io/skia-public/helloworld",
						},
					},
				},
				UpdateRefsInRepo: "https://skia.googlesource.com/k8s-config.git",
			},
			{
				Name:               "task-scheduler",
				Trigger:            TriggerCommit,
				TriggerPathFilters: []string{"task_scheduler/**", "go/**"},
				Bazel: &BazelBuildSpec{
					Targets: []BazelTarget{
						{
							Target: "//task_scheduler:load_task_scheduler_be",
							Image:  "gcr.io/skia-public/task-scheduler-be",
						},
						{
							Target: "//:load_root_tool",
							Image:  "gcr.io/skia-public/root-tool",
						},
					},
				},
			},
			{
				Name:    "prober.v2_test",
				Trigger: TriggerCommit,
				Bazel: &BazelBuildSpec{
					Targets: []BazelTarget{
						{
							Target: "//prober/go/proberk:load_proberk",
							Image:  "gcr.io/skia-public/proberk",
						},
					},
				},
			},
		},
	}
	assert.Equal(t, expected, cfg)

	hw, ok := cfg.Find("helloworld")
	require.True(t, ok)
	assert.Equal(t, &expected.Builds[0], hw)

	ts, ok := cfg.Find("task-scheduler")
	require.True(t, ok)
	assert.Equal(t, &expected.Builds[1], ts)

	missing, ok := cfg.Find("does-not-exist")
	assert.False(t, ok)
	assert.Nil(t, missing)
}

func TestParse_InvalidConfigs(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		errSubstr string
	}{
		{
			name:      "empty file",
			yaml:      "",
			errSubstr: "empty build config",
		},
		{
			name:      "no builds",
			yaml:      "builds: []\n",
			errSubstr: "at least one build",
		},
		{
			name: "unknown field rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_ref_in_repo: https://skia.googlesource.com/k8s-config.git
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "update_ref_in_repo",
		},
		{
			name: "trailing document rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
---
builds: []
`,
			errSubstr: "trailing YAML document",
		},
		{
			name: "invalid name with comma",
			yaml: `
builds:
  - name: hello,world
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid build name",
		},
		{
			name: "duplicate build name",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_a
          image: gcr.io/skia-public/a
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_b
          image: gcr.io/skia-public/b
`,
			errSubstr: "duplicate build name",
		},
		{
			name: "invalid trigger",
			yaml: `
builds:
  - name: helloworld
    trigger: nightly
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid trigger",
		},
		{
			name: "trigger_path_filters rejected on manual trigger",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    trigger_path_filters:
      - helloworld/**
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: `trigger_path_filters is only valid when trigger is "commit"`,
		},
		{
			name: "empty trigger path filter",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - "   "
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "trigger_path_filters[0]",
		},
		{
			name: "trigger path filter with surrounding whitespace",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - " go/**"
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "surrounding whitespace",
		},
		{
			name: "trigger path filter with backslash",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - 'go\**'
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "forward slashes",
		},
		{
			name: "trigger path filter absolute",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - /go/**
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "must be relative",
		},
		{
			name: "trigger path filter traversal",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - a/../b/**
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: `must not contain ".."`,
		},
		{
			name: "trigger path filter dot segment",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - ./go/**
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: `must not contain "."`,
		},
		{
			name: "trigger path filter empty segment",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - go//foo/**
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "empty segments",
		},
		{
			name: "trigger path filter trailing slash",
			yaml: `
builds:
  - name: helloworld
    trigger: commit
    trigger_path_filters:
      - go/
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "must not end with a slash",
		},
		{
			name: "freeze_file field rejected as unknown",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    freeze_file: perf/FREEZELOCK
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "freeze_file",
		},
		{
			name: "missing bazel config",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
`,
			errSubstr: "must specify a bazel build configuration",
		},
		{
			name: "empty bazel targets",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets: []
`,
			errSubstr: "bazel.targets must not be empty",
		},
		{
			name: "empty extra arg",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      extra_args:
        - ""
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "bazel.extra_args[0]",
		},
		{
			name: "invalid bazel target missing prefix",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target extra colon",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld:extra
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target parent segment",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //a/../b:load
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target wildcard ellipsis",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:...
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target wildcard all",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:all
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target name traversal",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:../foo
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "invalid bazel target name leading slash",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:/foo
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid bazel target",
		},
		{
			name: "duplicate target in build",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/a
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/b
`,
			errSubstr: "duplicate bazel target",
		},
		{
			name: "invalid image format",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: helloworld
`,
			errSubstr: "invalid image",
		},
		{
			name: "image with trailing slash rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld/
`,
			errSubstr: "invalid repository path",
		},
		{
			name: "image with double slash rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public//helloworld
`,
			errSubstr: "invalid repository path",
		},
		{
			name: "image with tag rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld:latest
`,
			errSubstr: "must not include a tag or digest",
		},
		{
			name: "duplicate image across builds",
			yaml: `
builds:
  - name: first
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_a
          image: gcr.io/skia-public/helloworld
  - name: second
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_b
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "duplicate image",
		},
		{
			name: "invalid update_refs_in_repo",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: git@github.com:org/repo.git
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
		{
			name: "update_refs_in_repo http scheme rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: http://skia.googlesource.com/k8s-config.git
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
		{
			name: "update_refs_in_repo trailing slash rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git/
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
		{
			name: "update_refs_in_repo query string rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git?foo=bar
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
		{
			name: "update_refs_in_repo fragment rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: https://skia.googlesource.com/k8s-config.git#main
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
		{
			name: "update_refs_in_repo userinfo rejected",
			yaml: `
builds:
  - name: helloworld
    trigger: manual
    update_refs_in_repo: https://user@skia.googlesource.com/k8s-config.git
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`,
			errSubstr: "invalid update_refs_in_repo",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.yaml))
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.Contains(t, err.Error(), tc.errSubstr)
		})
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "builds.yaml")
	const content = `builds:
  - name: helloworld
    trigger: manual
    bazel:
      targets:
        - target: //helloworld:load_helloworld
          image: gcr.io/skia-public/helloworld
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	cfg, err := ReadFile(path)
	require.NoError(t, err)
	require.Len(t, cfg.Builds, 1)
	assert.Equal(t, "helloworld", cfg.Builds[0].Name)

	_, err = ReadFile(filepath.Join(dir, "missing.yaml"))
	require.Error(t, err)
}

func TestValidateRelativePath(t *testing.T) {
	assert.NoError(t, ValidateRelativePath("cd/builds.yaml"))
	assert.NoError(t, ValidateRelativePath("builds.yaml"))
	assert.NoError(t, ValidateRelativePath("./build.sh"))

	assert.Error(t, ValidateRelativePath(""))
	assert.Error(t, ValidateRelativePath(" cd/builds.yaml"))
	assert.Error(t, ValidateRelativePath("/cd/builds.yaml"))
	assert.Error(t, ValidateRelativePath("."))
	assert.Contains(t, ValidateRelativePath(".").Error(), "not be the repository root")
	assert.Error(t, ValidateRelativePath("./"))
	assert.Error(t, ValidateRelativePath("cd/builds.yaml/"))
	assert.Contains(t, ValidateRelativePath("cd/builds.yaml/").Error(), "must not end with a slash")
	assert.Error(t, ValidateRelativePath(".."))
	assert.Error(t, ValidateRelativePath("../builds.yaml"))
	assert.Error(t, ValidateRelativePath("a/../../builds.yaml"))
	assert.Error(t, ValidateRelativePath(`cd\builds.yaml`))
}
