// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cacher

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.skia.org/infra/go/cas"
	"go.skia.org/infra/go/cas/rbe"
	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/task_scheduler/go/specs"
	"go.skia.org/infra/task_scheduler/go/syncer"
	"go.skia.org/infra/task_scheduler/go/task_cfg_cache"
	"go.skia.org/infra/task_scheduler/go/types"
	"golang.org/x/sync/errgroup"
)

const (
	// maxConcurrentCasUploads bounds parallel RBE-CAS uploads for a single
	// checkout to avoid spiking memory with too many simultaneous repo walks.
	maxConcurrentCasUploads = 16

	// casUploadsTimeout bounds the total time spent computing Merkle trees and
	// uploading all unresolved CasSpecs for a single checkout, matching
	// syncer's 15-minute sync timeout.
	casUploadsTimeout = 15 * time.Minute
)

// CachedError
type CachedError struct {
	err error
}

// Error implements error.
func (e *CachedError) Error() string {
	return e.err.Error()
}

// IsCachedError returns true if the given error is a CachedError.
func IsCachedError(err error) bool {
	_, ok := err.(*CachedError)
	return ok
}

type Cacher interface {
	// GetOrCacheRepoState returns the cached value(s) for the given RepoState,
	// performing the sync to obtain and insert the value(s) into the cache(s) if
	// necessary.
	GetOrCacheRepoState(ctx context.Context, rs types.RepoState) (*specs.TasksCfg, error)
}

// CacherImpl is a struct which handles insertion of data for RepoStates into
// various caches used by Task Scheduler. It ensures that we only sync to a
// given RepoState once (barring transient errors).
type CacherImpl struct {
	rbeCas cas.CAS
	s      *syncer.Syncer
	tcc    task_cfg_cache.TaskCfgCache
	gerrit gerrit.GerritInterface
}

// New creates a Cacher instance.
func New(s *syncer.Syncer, tcc task_cfg_cache.TaskCfgCache, rbeCas cas.CAS, g gerrit.GerritInterface) *CacherImpl {
	return &CacherImpl{
		rbeCas: rbeCas,
		s:      s,
		tcc:    tcc,
		gerrit: g,
	}
}

// GetOrCacheRepoState returns the cached value(s) for the given RepoState,
// performing the sync to obtain and insert the value(s) into the cache(s) if
// necessary.
func (c *CacherImpl) GetOrCacheRepoState(ctx context.Context, rs types.RepoState) (*specs.TasksCfg, error) {
	ltgr := c.s.LazyTempGitRepo(rs)
	defer ltgr.Done()

	// Obtain the TasksCfg.
	cv, err := c.tcc.SetIfUnset(ctx, rs, func(ctx context.Context) (*task_cfg_cache.CachedValue, error) {
		if rs.IsTryJob() {
			issue, err := strconv.ParseInt(rs.Issue, 10, 64)
			if err != nil {
				return nil, skerr.Wrapf(err, "issue number isn't parseable as integer")
			}
			m, err := c.gerrit.GetMergeable(ctx, issue, rs.Patchset)
			if err != nil {
				return nil, skerr.Wrapf(err, "failed to determine if CL is mergeable")
			}
			if !m.Mergeable {
				return nil, skerr.Fmt("CL is not mergeable (issue %s patchset %s)", rs.Issue, rs.Patchset)
			}
		}

		var tasksCfg *specs.TasksCfg
		err := ltgr.Do(ctx, func(co *git.TempCheckout) error {
			cfg, err := specs.ReadTasksCfg(co.Dir())
			if err != nil {
				return skerr.Wrap(err)
			}
			uploadCtx, cancel := context.WithTimeout(rbe.WithFileMetadataCache(ctx), casUploadsTimeout)
			defer cancel()
			if err := c.uploadCasSpecs(uploadCtx, co.Dir(), cfg); err != nil {
				return skerr.Wrap(err)
			}
			tasksCfg = cfg
			return nil
		})
		if err != nil && !errorIsPermanent(err) {
			return nil, skerr.Wrap(err)
		}
		errString := ""
		if err != nil {
			errString = err.Error()
		}
		return &task_cfg_cache.CachedValue{
			RepoState: rs,
			Cfg:       tasksCfg,
			Err:       errString,
		}, nil
	})
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	if cv.Err != "" {
		return nil, &CachedError{err: skerr.Fmt("%s", cv.Err)}
	}
	return cv.Cfg, nil
}

// uploadCasSpecs uploads all CasSpecs referenced by cfg.Tasks that do not
// already have a Digest, using bounded concurrency. Digests are assigned only
// after all uploads succeed.
func (c *CacherImpl) uploadCasSpecs(ctx context.Context, checkoutDir string, cfg *specs.TasksCfg) error {
	referenced := make(map[string]struct{}, len(cfg.CasSpecs))
	for _, task := range cfg.Tasks {
		referenced[task.CasSpec] = struct{}{}
	}
	names := make([]string, 0, len(referenced))
	for name := range referenced {
		if cfg.CasSpecs[name].Digest == "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)

	digests := make([]string, len(names))
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(maxConcurrentCasUploads)
	for i, name := range names {
		casSpec := cfg.CasSpecs[name]
		root := filepath.Join(checkoutDir, casSpec.Root)
		eg.Go(func() error {
			if err := egCtx.Err(); err != nil {
				return skerr.Wrapf(err, "uploading CAS spec %q", name)
			}
			digest, err := c.rbeCas.Upload(egCtx, root, casSpec.Paths, casSpec.Excludes)
			if err != nil {
				return skerr.Wrapf(err, "uploading CAS spec %q", name)
			}
			digests[i] = digest
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return skerr.Wrap(err)
	}
	for i, name := range names {
		cfg.CasSpecs[name].Digest = digests[i]
	}
	return nil
}

// Assert that CacherImpl implements Cacher.
var _ Cacher = &CacherImpl{}

// errorIsPermanent returns true if the given error cannot be recovered by
// retrying. In this case, we will never be able to process the TasksCfg,
// so we might as well cancel the jobs.
func errorIsPermanent(err error) bool {
	errMsg := skerr.Unwrap(err).Error()

	any := func(msgs ...string) bool {
		for _, msg := range msgs {
			if strings.Contains(errMsg, msg) {
				return true
			}
		}
		return false
	}

	// These indicate that the error is flaky.
	if any("failed to refresh auth token") {
		return false
	}

	// These indicate that the error is not flaky.
	return any(
		"error: Failed to merge in the changes.",
		"Failed to apply patch",
		"Failed to read tasks cfg: could not parse file:",
		"Invalid TasksCfg",
		"The \"gclient_gn_args_from\" value must be in recursedeps",
		// This repo was moved, so attempts to sync it will always fail.
		"https://skia.googlesource.com/third_party/libjpeg-turbo.git",
		"no such file or directory",
	)
}
