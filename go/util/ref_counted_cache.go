// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package util

import "sync"

type refCountedCacheEntry[V any] struct {
	val  V
	refs int
}

// RefCountedCache caches computed values by key while at least one caller holds
// a reference, evicting each entry once the last caller releases it.
type RefCountedCache[K comparable, V any] struct {
	locks   *KeyedMutex[K]
	mtx     sync.Mutex
	entries map[K]*refCountedCacheEntry[V]
}

// NewRefCountedCache returns a new RefCountedCache.
func NewRefCountedCache[K comparable, V any]() *RefCountedCache[K, V] {
	return &RefCountedCache[K, V]{
		locks:   NewKeyedMutex[K](),
		entries: map[K]*refCountedCacheEntry[V]{},
	}
}

// GetOrCache returns the cached value for key, invoking compute at most once
// while any caller holds a reference. The returned release function must be
// called when the caller is done with the value; once all callers release, the
// entry is evicted. Errors returned by compute are not cached.
func (c *RefCountedCache[K, V]) GetOrCache(key K, compute func() (V, error)) (V, func(), error) {
	unlock := c.locks.Lock(key)
	defer unlock()

	c.mtx.Lock()
	if e, ok := c.entries[key]; ok {
		e.refs++
		val := e.val
		c.mtx.Unlock()
		return val, c.releaseFn(key, e), nil
	}
	c.mtx.Unlock()

	val, err := compute()
	if err != nil {
		var zero V
		return zero, nil, err
	}

	c.mtx.Lock()
	e := &refCountedCacheEntry[V]{val: val, refs: 1}
	c.entries[key] = e
	c.mtx.Unlock()
	return val, c.releaseFn(key, e), nil
}

func (c *RefCountedCache[K, V]) releaseFn(key K, e *refCountedCacheEntry[V]) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mtx.Lock()
			defer c.mtx.Unlock()
			e.refs--
			if e.refs == 0 {
				delete(c.entries, key)
			}
		})
	}
}
