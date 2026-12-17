// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package util

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRefCountedCache_GetOrCache_SharesWhileHeldAndEvictsOnLastRelease(t *testing.T) {
	c := NewRefCountedCache[string, int]()

	var calls atomic.Int32
	computeEntered := make(chan struct{})
	releaseCompute := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]int, 2)
	releases := make([]func(), 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		v, rel, err := c.GetOrCache("k", func() (int, error) {
			n := int(calls.Add(1))
			close(computeEntered)
			<-releaseCompute
			return n, nil
		})
		require.NoError(t, err)
		results[0], releases[0] = v, rel
	}()
	<-computeEntered
	go func() {
		defer wg.Done()
		v, rel, err := c.GetOrCache("k", func() (int, error) {
			return int(calls.Add(1)), nil
		})
		require.NoError(t, err)
		results[1], releases[1] = v, rel
	}()
	require.Eventually(t, func() bool {
		c.locks.mtx.Lock()
		defer c.locks.mtx.Unlock()
		return c.locks.refs["k"] == 2
	}, 2*time.Second, 5*time.Millisecond)
	close(releaseCompute)
	wg.Wait()

	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, []int{1, 1}, results)

	// Releasing the first caller keeps the entry alive for a third caller.
	releases[0]()
	releases[0]() // idempotent
	v3, rel3, err := c.GetOrCache("k", func() (int, error) {
		return int(calls.Add(1)), nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, v3)
	require.Equal(t, int32(1), calls.Load())

	// Once all holders release, the entry is evicted and re-computed next time.
	releases[1]()
	rel3()
	require.Empty(t, c.entries)

	v4, rel4, err := c.GetOrCache("k", func() (int, error) {
		return int(calls.Add(1)), nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, v4)
	rel4()
	require.Empty(t, c.entries)
}

func TestRefCountedCache_GetOrCache_ErrorNotCached(t *testing.T) {
	c := NewRefCountedCache[string, string]()

	wantErr := errors.New("boom")
	_, rel, err := c.GetOrCache("k", func() (string, error) {
		return "", wantErr
	})
	require.ErrorIs(t, err, wantErr)
	require.Nil(t, rel)
	require.Empty(t, c.entries)

	val, rel, err := c.GetOrCache("k", func() (string, error) {
		return "ok", nil
	})
	require.NoError(t, err)
	require.Equal(t, "ok", val)
	rel()
	require.Empty(t, c.entries)
}

func TestRefCountedCache_GetOrCache_PanicSafe(t *testing.T) {
	c := NewRefCountedCache[string, string]()

	require.Panics(t, func() {
		_, _, _ = c.GetOrCache("k", func() (string, error) {
			panic("compute panic")
		})
	})
	require.Empty(t, c.entries)

	val, rel, err := c.GetOrCache("k", func() (string, error) {
		return "recovered", nil
	})
	require.NoError(t, err)
	require.Equal(t, "recovered", val)
	rel()
	require.Empty(t, c.entries)
}
