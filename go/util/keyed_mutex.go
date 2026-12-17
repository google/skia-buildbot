// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package util

import "sync"

// KeyedMutex provides per-key mutual exclusion and removes idle keys once no
// goroutine holds or is waiting on a key's lock.
type KeyedMutex[K comparable] struct {
	mtx   sync.Mutex
	locks map[K]*sync.Mutex
	refs  map[K]int
}

// NewKeyedMutex returns a new KeyedMutex.
func NewKeyedMutex[K comparable]() *KeyedMutex[K] {
	return &KeyedMutex[K]{
		locks: map[K]*sync.Mutex{},
		refs:  map[K]int{},
	}
}

// Lock acquires the mutex for key and returns an unlock function that releases
// the lock and cleans up the entry when no callers remain.
func (m *KeyedMutex[K]) Lock(key K) func() {
	m.mtx.Lock()
	keyMtx, ok := m.locks[key]
	if !ok {
		keyMtx = &sync.Mutex{}
		m.locks[key] = keyMtx
	}
	m.refs[key]++
	m.mtx.Unlock()

	keyMtx.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			keyMtx.Unlock()
			m.mtx.Lock()
			defer m.mtx.Unlock()
			m.refs[key]--
			if m.refs[key] == 0 {
				delete(m.locks, key)
				delete(m.refs, key)
			}
		})
	}
}
