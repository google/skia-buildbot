// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package util

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestKeyedMutex_SerializesSameKeyAndParallelizesDistinctKeys(t *testing.T) {
	m := NewKeyedMutex[string]()

	// Two distinct keys can be locked concurrently.
	aLocked := make(chan struct{})
	bLocked := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		unlock := m.Lock("a")
		close(aLocked)
		<-release
		unlock()
	}()
	go func() {
		defer wg.Done()
		unlock := m.Lock("b")
		close(bLocked)
		<-release
		unlock()
	}()
	<-aLocked
	<-bLocked
	m.mtx.Lock()
	require.Len(t, m.locks, 2)
	m.mtx.Unlock()
	close(release)
	wg.Wait()
	require.Empty(t, m.locks)
	require.Empty(t, m.refs)

	// Same key is strictly serialized and double unlock is idempotent.
	unlock1 := m.Lock("same")
	secondAcquired := make(chan struct{})
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		unlock2 := m.Lock("same")
		close(secondAcquired)
		unlock2()
		unlock2()
	}()
	require.Eventually(t, func() bool {
		m.mtx.Lock()
		defer m.mtx.Unlock()
		return m.refs["same"] == 2
	}, 2*time.Second, 5*time.Millisecond)
	select {
	case <-secondAcquired:
		t.Fatal("second goroutine acquired lock while first still held it")
	default:
	}
	unlock1()
	unlock1()
	<-secondDone
	require.Empty(t, m.locks)
	require.Empty(t, m.refs)
}
