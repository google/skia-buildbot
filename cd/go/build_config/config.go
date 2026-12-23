// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build_config

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"go.skia.org/infra/go/docker"
	"go.skia.org/infra/go/skerr"
)

// TriggerMode controls how a build is triggered.
type TriggerMode string

const (
	TriggerCommit TriggerMode = "commit"
	TriggerManual TriggerMode = "manual"
)

var validBuildNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// BuildsConfig is the top-level schema for a CD builds config file.
type BuildsConfig struct {
	Builds []BuildSpec `yaml:"builds"`
}

// BuildSpec describes a single logical build in a CD builds config file.
type BuildSpec struct {
	Name    string      `yaml:"name"`
	Trigger TriggerMode `yaml:"trigger"`
	// TriggerPathFilters lists repository-relative path patterns that trigger
	// this build when modified by a commit. Only valid when Trigger is
	// TriggerCommit.
	TriggerPathFilters []string        `yaml:"trigger_path_filters,omitempty"`
	Bazel              *BazelBuildSpec `yaml:"bazel,omitempty"`
	UpdateRefsInRepo   string          `yaml:"update_refs_in_repo,omitempty"`
}

// BazelBuildSpec configures a Bazel container image build.
type BazelBuildSpec struct {
	ExtraArgs []string      `yaml:"extra_args,omitempty"`
	Targets   []BazelTarget `yaml:"targets"`
}

// BazelTarget pairs a Bazel runnable container-load target with its image path.
type BazelTarget struct {
	Target string `yaml:"target"`
	Image  string `yaml:"image"`
}

// Parse decodes and validates YAML bytes as a BuildsConfig.
func Parse(data []byte) (*BuildsConfig, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg BuildsConfig
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, skerr.Fmt("empty build config")
		}
		return nil, skerr.Wrapf(err, "decoding build config")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, skerr.Fmt("unexpected trailing YAML document in build config")
		}
		return nil, skerr.Wrapf(err, "decoding trailing build config content")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ReadFile reads, decodes, and validates a BuildsConfig from disk.
func ReadFile(filePath string) (*BuildsConfig, error) {
	b, err := os.ReadFile(filePath)
	if err != nil {
		return nil, skerr.Wrapf(err, "reading build config %q", filePath)
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, skerr.Wrapf(err, "parsing build config %q", filePath)
	}
	return cfg, nil
}

// Find returns the BuildSpec with the given name, if present.
func (c *BuildsConfig) Find(name string) (*BuildSpec, bool) {
	for i := range c.Builds {
		if c.Builds[i].Name == name {
			return &c.Builds[i], true
		}
	}
	return nil, false
}

// Validate checks that the BuildsConfig is well-formed.
func (c *BuildsConfig) Validate() error {
	if len(c.Builds) == 0 {
		return skerr.Fmt("build config must define at least one build")
	}
	seenNames := make(map[string]bool, len(c.Builds))
	seenImages := make(map[string]string)
	for i, b := range c.Builds {
		if !validBuildNameRe.MatchString(b.Name) {
			return skerr.Fmt("builds[%d]: invalid build name %q", i, b.Name)
		}
		if seenNames[b.Name] {
			return skerr.Fmt("duplicate build name %q", b.Name)
		}
		seenNames[b.Name] = true

		switch b.Trigger {
		case TriggerCommit, TriggerManual:
		default:
			return skerr.Fmt("build %q: invalid trigger %q (must be %q or %q)", b.Name, b.Trigger, TriggerCommit, TriggerManual)
		}

		if len(b.TriggerPathFilters) > 0 && b.Trigger != TriggerCommit {
			return skerr.Fmt("build %q: trigger_path_filters is only valid when trigger is %q", b.Name, TriggerCommit)
		}
		for j, p := range b.TriggerPathFilters {
			if err := validateTriggerPathFilter(p); err != nil {
				return skerr.Wrapf(err, "build %q: invalid trigger_path_filters[%d]", b.Name, j)
			}
		}

		if b.Bazel == nil {
			return skerr.Fmt("build %q: must specify a bazel build configuration", b.Name)
		}
		if len(b.Bazel.Targets) == 0 {
			return skerr.Fmt("build %q: bazel.targets must not be empty", b.Name)
		}
		for j, arg := range b.Bazel.ExtraArgs {
			if strings.TrimSpace(arg) == "" {
				return skerr.Fmt("build %q: bazel.extra_args[%d] must not be empty", b.Name, j)
			}
		}
		seenTargets := make(map[string]bool, len(b.Bazel.Targets))
		for j, t := range b.Bazel.Targets {
			if !isValidBazelTarget(t.Target) {
				return skerr.Fmt("build %q: bazel.targets[%d]: invalid bazel target %q", b.Name, j, t.Target)
			}
			if seenTargets[t.Target] {
				return skerr.Fmt("build %q: duplicate bazel target %q", b.Name, t.Target)
			}
			seenTargets[t.Target] = true

			_, repository, tagOrDigest, err := docker.SplitImage(t.Image)
			if err != nil {
				return skerr.Wrapf(err, "build %q: bazel.targets[%d]: invalid image %q", b.Name, j, t.Image)
			}
			if tagOrDigest != "" {
				return skerr.Fmt("build %q: bazel.targets[%d]: image %q must not include a tag or digest", b.Name, j, t.Image)
			}
			if strings.HasPrefix(repository, "/") || strings.HasSuffix(repository, "/") || strings.Contains(repository, "//") {
				return skerr.Fmt("build %q: bazel.targets[%d]: image %q has invalid repository path %q", b.Name, j, t.Image, repository)
			}
			if prevBuild, exists := seenImages[t.Image]; exists {
				return skerr.Fmt("build %q: duplicate image %q (already defined in build %q)", b.Name, t.Image, prevBuild)
			}
			seenImages[t.Image] = b.Name
		}

		if b.UpdateRefsInRepo != "" {
			if !isValidRepoURL(b.UpdateRefsInRepo) {
				return skerr.Fmt("build %q: invalid update_refs_in_repo %q", b.Name, b.UpdateRefsInRepo)
			}
		}
	}
	return nil
}

// ValidateRelativePath verifies that p is a non-empty, repository-relative
// POSIX path that does not escape the repository root.
func ValidateRelativePath(p string) error {
	if p == "" || strings.TrimSpace(p) != p {
		return skerr.Fmt("path %q must be non-empty without surrounding whitespace", p)
	}
	if strings.Contains(p, "\\") {
		return skerr.Fmt("path %q must use forward slashes", p)
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return skerr.Fmt("path %q must be relative", p)
	}
	if strings.HasSuffix(p, "/") {
		return skerr.Fmt("path %q must not end with a slash", p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return skerr.Fmt("path %q must not be the repository root", p)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return skerr.Fmt("path %q escapes repository root", p)
	}
	return nil
}

func validateTriggerPathFilter(p string) error {
	if err := ValidateRelativePath(p); err != nil {
		return err
	}
	if strings.Contains(p, "//") {
		return skerr.Fmt("path %q must not contain empty segments", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return skerr.Fmt("path %q must not contain %q segments", p, seg)
		}
	}
	return nil
}

func isValidBazelTarget(target string) bool {
	if !strings.HasPrefix(target, "//") || strings.ContainsAny(target, " \t\r\n") {
		return false
	}
	parts := strings.Split(target[2:], ":")
	if len(parts) != 2 || parts[1] == "" {
		return false
	}
	pkg, name := parts[0], parts[1]
	if pkg != "" && !isCleanRelSegments(pkg) {
		return false
	}
	switch name {
	case "all", "all-targets", "...", "*":
		return false
	}
	return isCleanRelSegments(name)
}

func isCleanRelSegments(s string) bool {
	if strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.Contains(s, "//") {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == "..." {
			return false
		}
	}
	return true
}

func isValidRepoURL(raw string) bool {
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n?#") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "https" || u.Host == "" {
		return false
	}
	if strings.HasSuffix(u.Path, "/") || strings.Trim(u.Path, "/") == "" {
		return false
	}
	return true
}
