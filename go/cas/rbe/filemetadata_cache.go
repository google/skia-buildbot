// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package rbe

import (
	"context"
	"path/filepath"
	"sync/atomic"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/cache"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
)

type fileMetadataCacheCtxKey struct{}

// localFileMetadataCache caches file digests and attributes by absolute path to
// avoid re-hashing unchanged files across Upload calls. Unlike
// filemetadata.NewSingleFlightCache(), each instance owns its own non-evicting
// cache.SingleFlight rather than a process-global singleton, so entries are
// freed when the instance is dropped.
type localFileMetadataCache struct {
	backend     cache.SingleFlight
	cacheHits   uint64
	cacheMisses uint64
}

func newLocalFileMetadataCache() *localFileMetadataCache {
	return &localFileMetadataCache{}
}

func (c *localFileMetadataCache) Get(filename string) *filemetadata.Metadata {
	abs, err := filepath.Abs(filename)
	if err != nil {
		return &filemetadata.Metadata{Err: err}
	}
	cacheHit := true
	val, err := c.backend.LoadOrStore(abs, func() (interface{}, error) {
		cacheHit = false
		return filemetadata.Compute(abs), nil
	})
	if err != nil {
		return &filemetadata.Metadata{Err: err}
	}
	if cacheHit {
		atomic.AddUint64(&c.cacheHits, 1)
	} else {
		atomic.AddUint64(&c.cacheMisses, 1)
	}
	return val.(*filemetadata.Metadata)
}

func (c *localFileMetadataCache) Delete(filename string) error {
	abs, err := filepath.Abs(filename)
	if err != nil {
		return err
	}
	c.backend.Delete(abs)
	return nil
}

func (c *localFileMetadataCache) Update(filename string, cacheEntry *filemetadata.Metadata) error {
	abs, err := filepath.Abs(filename)
	if err != nil {
		return err
	}
	c.backend.Store(abs, cacheEntry)
	return nil
}

func (c *localFileMetadataCache) GetCacheHits() uint64 {
	return atomic.LoadUint64(&c.cacheHits)
}

func (c *localFileMetadataCache) GetCacheMisses() uint64 {
	return atomic.LoadUint64(&c.cacheMisses)
}

var _ filemetadata.Cache = (*localFileMetadataCache)(nil)

// ctxFileMetadataCache wraps a filemetadata.Cache so ComputeMerkleTree aborts
// promptly when ctx is cancelled or expires, since ComputeMerkleTree does not
// check ctx while walking and hashing files.
type ctxFileMetadataCache struct {
	filemetadata.Cache
	ctx context.Context
}

func (c *ctxFileMetadataCache) Get(path string) *filemetadata.Metadata {
	if err := c.ctx.Err(); err != nil {
		return &filemetadata.Metadata{Err: err}
	}
	return c.Cache.Get(path)
}

var _ filemetadata.Cache = (*ctxFileMetadataCache)(nil)

// WithFileMetadataCache returns a context carrying an isolated
// filemetadata.Cache that Client.Upload reuses across calls sharing the
// returned context. It is attached to ctx rather than stored on Client to scope
// it to a single upload batch (avoiding unbounded growth and stale entries)
// without changing the cas.CAS interface; other cas.CAS implementations ignore
// it. Entries (including compute errors) are never invalidated, so files under
// uploaded roots must not be modified while the returned context is in use.
func WithFileMetadataCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, fileMetadataCacheCtxKey{}, newLocalFileMetadataCache())
}

// FileMetadataCacheFromContext returns the filemetadata.Cache attached to ctx
// by WithFileMetadataCache, or nil if none is present.
func FileMetadataCacheFromContext(ctx context.Context) filemetadata.Cache {
	c, _ := ctx.Value(fileMetadataCacheCtxKey{}).(filemetadata.Cache)
	return c
}
