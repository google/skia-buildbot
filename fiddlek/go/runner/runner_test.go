// Copyright 2016 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.skia.org/infra/fiddlek/go/types"
	k8s_mocks "go.skia.org/infra/go/k8s/mocks"
	"go.skia.org/infra/go/testutils"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const fakeNamespace = "fake_namespace"

func TestPrepCodeToCompile_OptionsInjectedIntoString(t *testing.T) {
	const fakePath = "/etc/fiddle/source"
	const codeToPrep = "void draw(SkCanvas* canvas) {\n}"

	test := func(name string, opts types.Options, expectedOutput string) {
		t.Run(name, func(t *testing.T) {
			// This path does not have to exist on disk (but it should show up in the outputs)
			r, err := New(true, fakePath, fakeNamespace)
			require.NoError(t, err)
			assert.Equal(t, r.prepCodeToCompile(codeToPrep, opts), expectedOutput)
		})
	}

	test("default source", types.Options{Width: 128, Height: 256},
		`#include "skia.h"
#include "fiddle_main.h"
DrawOptions GetDrawOptions() {
  static const char *path = 0; // Either a string, or 0.
  return DrawOptions(128, 256, true, true, true, true, false, false, false, path, skgpu::Mipmapped::kNo, 64, 64, 0, skgpu::Mipmapped::kNo);
}

#line 1
void draw(SkCanvas* canvas) {
}
`)

	test("uses png 2 as source", types.Options{Width: 128, Height: 256, Source: 2},
		`#include "skia.h"
#include "fiddle_main.h"
DrawOptions GetDrawOptions() {
  static const char *path = "/etc/fiddle/source/2.png"; // Either a string, or 0.
  return DrawOptions(128, 256, true, true, true, true, false, false, false, path, skgpu::Mipmapped::kNo, 64, 64, 0, skgpu::Mipmapped::kNo);
}

#line 1
void draw(SkCanvas* canvas) {
}
`)

	test("some options set", types.Options{Width: 128, Height: 256, SourceMipMap: true, SRGB: true, TextOnly: true},
		`#include "skia.h"
#include "fiddle_main.h"
DrawOptions GetDrawOptions() {
  static const char *path = 0; // Either a string, or 0.
  return DrawOptions(128, 256, true, true, true, true, true, false, true, path, skgpu::Mipmapped::kYes, 64, 64, 0, skgpu::Mipmapped::kNo);
}

#line 1
void draw(SkCanvas* canvas) {
}
`)

	test("bells and whistles", types.Options{
		Width:                128,
		Height:               256,
		Source:               0,
		SRGB:                 true,
		F16:                  false,
		TextOnly:             true,
		SourceMipMap:         true,
		OffScreenWidth:       128,
		OffScreenHeight:      256,
		OffScreenSampleCount: 2,
		OffScreenMipMap:      true,
	}, `#include "skia.h"
#include "fiddle_main.h"
DrawOptions GetDrawOptions() {
  static const char *path = 0; // Either a string, or 0.
  return DrawOptions(128, 256, true, true, true, true, true, false, true, path, skgpu::Mipmapped::kYes, 128, 256, 2, skgpu::Mipmapped::kYes);
}

#line 1
void draw(SkCanvas* canvas) {
}
`)
}

func TestRun_CompileFailed_ErrorShowsUpInResults(t *testing.T) {
	const codeSample = "This is invalid C++ code"

	// This is a fake fiddler that our runner will try to talk to.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, r.Method, http.MethodPost)
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		// The full body is a JSON blob. Let's spot check that it contains the code we sent in.
		assert.Contains(t, string(body), codeSample)
		_, err = fmt.Fprintln(w, `{"Errors": "Compile Failed."}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	r, err := New(true, "/etc/fiddle/source", fakeNamespace)
	assert.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = withLocalRunURL(ctx, ts.URL)

	require.NoError(t, r.Start(ctx))

	req := &types.FiddleContext{
		Code: codeSample,
	}
	res, err := r.Run(ctx, true, req)
	assert.NoError(t, err)
	assert.Equal(t, "Compile Failed.", res.Errors)
}

func TestValidateOptions_ValidOptions_Success(t *testing.T) {
	test := func(name string, opts types.Options) {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, ValidateOptions(opts))
		})
	}

	test("empty", types.Options{})

	test("happy case", types.Options{Width: 10, Height: 20})

	test("offscreen texturable can be mipmap", types.Options{
		OffScreen:           true,
		OffScreenTexturable: true,
		OffScreenMipMap:     true,
		OffScreenWidth:      64,
		OffScreenHeight:     64,
	})
}

func TestValidateOptions_InValidOptionsReturnError(t *testing.T) {
	test := func(name string, opts types.Options) {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, ValidateOptions(opts))
		})
	}

	test("negative duration", types.Options{
		Animated: true,
		Duration: -1,
	})

	test("no offscreen texturable, so can't be mipmap", types.Options{
		OffScreen:           true,
		OffScreenTexturable: false,
		OffScreenMipMap:     true,
		OffScreenWidth:      64,
		OffScreenHeight:     64,
	})

	test("offscreen width and height must be > 0", types.Options{
		OffScreen:       true,
		OffScreenWidth:  0,
		OffScreenHeight: 64,
	})

	test("negative sample count", types.Options{
		OffScreen:            true,
		OffScreenSampleCount: -1,
		OffScreenWidth:       64,
		OffScreenHeight:      64,
	})
}

func TestIsPodReady(t *testing.T) {
	now := metav1.Now()
	assert.True(t, isPodReady(v1.Pod{
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}))
	assert.False(t, isPodReady(v1.Pod{
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionFalse},
			},
		},
	}))
	assert.False(t, isPodReady(v1.Pod{
		Status: v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}))
	assert.False(t, isPodReady(v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			DeletionTimestamp: &now,
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}))
}

func newTestRunner(t *testing.T, k8sMock *k8s_mocks.Client) *Runner {
	t.Helper()
	r := newWithK8sClient(false, "/etc/fiddle/source", fakeNamespace, k8sMock)
	r.podURL = func(ip string) string { return "http://" + ip }
	r.retryBaseDelay = time.Millisecond
	return r
}

func readyPod(name, ip string) v1.Pod {
	return v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
			PodIP: ip,
			Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
			},
		},
	}
}

func TestFiddlerIPsOneStep_TracksReadyPodsByNameAndIP(t *testing.T) {
	now := metav1.Now()
	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{
		readyPod("fiddler-1", "10.0.0.1"),
		{
			ObjectMeta: metav1.ObjectMeta{Name: "fiddler-unready"},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: "10.0.0.2",
				Conditions: []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionFalse},
				},
			},
		},
		readyPod("fiddler-no-ip", ""),
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "fiddler-terminating",
				DeletionTimestamp: &now,
			},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: "10.0.0.3",
				Conditions: []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionTrue},
				},
			},
		},
		readyPod("fiddler-2", "10.0.0.4"),
	}, nil)

	r := newTestRunner(t, k8sMock)
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Equal(t, []fiddlerPod{
		{Name: "fiddler-1", IP: "10.0.0.1"},
		{Name: "fiddler-2", IP: "10.0.0.4"},
	}, r.pods())
}

func TestRandPods_SamplesDistinctPodsWithoutReplacement(t *testing.T) {
	k8sMock := k8s_mocks.NewClient(t)
	r := newTestRunner(t, k8sMock)

	assert.Empty(t, r.randPods())

	// Fewer pods than maxPodsPerTry: should return all distinct pods without duplicates.
	r.fiddlerPods = []fiddlerPod{
		{Name: "fiddler-1", IP: "10.0.0.1"},
		{Name: "fiddler-2", IP: "10.0.0.2"},
		{Name: "fiddler-3", IP: "10.0.0.3"},
	}
	for range 50 {
		sampled := r.randPods()
		require.Len(t, sampled, 3)
		seen := map[string]bool{}
		for _, p := range sampled {
			assert.False(t, seen[p.Name], "duplicate pod sampled: %s", p.Name)
			seen[p.Name] = true
		}
	}

	// More pods than maxPodsPerTry: should return maxPodsPerTry distinct pods
	// without mutating r.fiddlerPods.
	original := make([]fiddlerPod, 25)
	for i := range original {
		original[i] = fiddlerPod{
			Name: fmt.Sprintf("fiddler-%d", i),
			IP:   fmt.Sprintf("10.0.0.%d", i+1),
		}
	}
	r.fiddlerPods = append([]fiddlerPod(nil), original...)
	for range 50 {
		sampled := r.randPods()
		require.Len(t, sampled, maxPodsPerTry)
		seen := map[string]bool{}
		for _, p := range sampled {
			assert.False(t, seen[p.Name], "duplicate pod sampled: %s", p.Name)
			seen[p.Name] = true
		}
	}
	assert.Equal(t, original, r.pods())
}

func TestRun_DeletesUsedPodAndPreventsStaleRefreshResurrection(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	k8sMock := k8s_mocks.NewClient(t)
	pod1 := readyPod("fiddler-1", ts.Listener.Addr().String())
	pod2 := readyPod("fiddler-2", "10.0.0.2")

	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{pod1}, nil).Once()
	k8sMock.On("DeletePod", mock.MatchedBy(func(ctx context.Context) bool {
		return ctx.Err() == nil
	}), fakeNamespace, "fiddler-1", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())

	// Simulate an in-flight ListPods that still reports fiddler-1 as Ready.
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{pod1, pod2}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Equal(t, []fiddlerPod{{Name: "fiddler-2", IP: "10.0.0.2"}}, r.pods())

	// Once Kubernetes stops reporting fiddler-1 Ready, deletedPods is pruned.
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{pod2}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Equal(t, []fiddlerPod{{Name: "fiddler-2", IP: "10.0.0.2"}}, r.pods())
	assert.Empty(t, r.deletedPods)
}

func TestRun_DeletesUsedPodEvenOnNonRetriableError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, "not valid json")
		require.NoError(t, err)
	}))
	defer ts.Close()

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-bad", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-bad", IP: ts.Listener.Addr().String()}}

	_, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.Error(t, err)
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())
}

func TestRun_ContextCanceledMidRun_DeletesConsumedPod(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer ts.Close()
	defer close(release)

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", mock.MatchedBy(func(ctx context.Context) bool {
		return ctx.Err() == nil
	}), fakeNamespace, "fiddler-midrun", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-midrun", IP: ts.Listener.Addr().String()}}

	beforeExhaustion := runExhaustion.Get()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	_, err := r.Run(ctx, false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.ErrorIs(t, err, context.Canceled)
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())
	assert.Equal(t, beforeExhaustion, runExhaustion.Get())
}

func TestRun_InvalidJSONRequestResponse_DeletesConsumedPodAndRetries(t *testing.T) {
	invalidServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Execute": {"Errors": "Invalid JSON Request: EOF"}}`)
		require.NoError(t, err)
	}))
	defer invalidServer.Close()

	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer goodServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	r := newTestRunner(t, k8sMock)
	r.retryBaseDelay = 5 * time.Millisecond
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-invalid", IP: invalidServer.Listener.Addr().String()}}

	// Seed a single pod first so fiddler-invalid is guaranteed to be tried, then
	// add fiddler-good once fiddler-invalid is consumed and deleted.
	deletedInvalid := make(chan struct{})
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-invalid", metav1.DeleteOptions{}).Run(func(_ mock.Arguments) {
		r.mutex.Lock()
		r.fiddlerPods = []fiddlerPod{{Name: "fiddler-good", IP: goodServer.Listener.Addr().String()}}
		r.mutex.Unlock()
		close(deletedInvalid)
	}).Return(nil).Once()
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-good", metav1.DeleteOptions{}).Return(nil).Once()

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	<-deletedInvalid
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())
}

func TestRun_ConnectionRefused_DoesNotDeletePod(t *testing.T) {
	// Grab an ephemeral port and close it immediately so dialing returns connection refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := ln.Addr().String()
	require.NoError(t, ln.Close())

	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer goodServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-good", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{
		{Name: "fiddler-closed", IP: closedAddr},
		{Name: "fiddler-good", IP: goodServer.Listener.Addr().String()},
	}

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	r.deleteWG.Wait()
	assert.Equal(t, []fiddlerPod{{Name: "fiddler-closed", IP: closedAddr}}, r.pods())
}

func TestRun_DeletePodError_RetriesOnRefreshAndRecovers(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	k8sMock := k8s_mocks.NewClient(t)
	// Initial delete fails transiently; retry during fiddlerIPsOneStep succeeds.
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-1", metav1.DeleteOptions{}).Return(errors.New("k8s unavailable")).Once()
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-1", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-1", IP: ts.Listener.Addr().String()}}

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())

	// Next refresh sees fiddler-1 still undeleted (even if not Ready), triggering a retry.
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "fiddler-1"},
			Status: v1.PodStatus{
				Phase: v1.PodRunning,
				PodIP: ts.Listener.Addr().String(),
				Conditions: []v1.PodCondition{
					{Type: v1.PodReady, Status: v1.ConditionFalse},
				},
			},
		},
	}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	r.deleteWG.Wait()

	// Subsequent refresh sees fiddler-1 gone and prunes deletedPods.
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Empty(t, r.deletedPods)
}

func TestRun_DeletePodPermanentError_BoundedRetriesAndPoolRecovery(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-1", metav1.DeleteOptions{}).
		Return(errors.New("persistent error")).Times(maxDeleteAttempts)

	r := newTestRunner(t, k8sMock)
	pod1 := readyPod("fiddler-1", ts.Listener.Addr().String())
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-1", IP: ts.Listener.Addr().String()}}

	_, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	r.deleteWG.Wait()

	// Trigger remaining delete retries during refreshes.
	for range maxDeleteAttempts - 1 {
		k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
			LabelSelector: "app=fiddler",
		}).Return([]v1.Pod{pod1}, nil).Once()
		require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
		r.deleteWG.Wait()
	}

	// After maxDeleteAttempts failures, deletedPods is cleared so the pod isn't
	// permanently lost from the pool if Kubernetes still reports it Ready.
	assert.Empty(t, r.deletedPods)
	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{pod1}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Equal(t, []fiddlerPod{{Name: "fiddler-1", IP: ts.Listener.Addr().String()}}, r.pods())
}

func TestRun_DeletePodNotFound_TreatedAsSuccess(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer ts.Close()

	k8sMock := k8s_mocks.NewClient(t)
	notFoundErr := apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "fiddler-1")
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-1", metav1.DeleteOptions{}).Return(notFoundErr).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-1", IP: ts.Listener.Addr().String()}}

	_, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	r.deleteWG.Wait()

	k8sMock.On("ListPods", testutils.AnyContext, fakeNamespace, metav1.ListOptions{
		LabelSelector: "app=fiddler",
	}).Return([]v1.Pod{}, nil).Once()
	require.NoError(t, r.fiddlerIPsOneStep(context.Background()))
	assert.Empty(t, r.deletedPods)
}

func TestRun_BusyPodNotDeleted_FallsOverToDistinctHealthyPod(t *testing.T) {
	var busyHits atomic.Int32
	busyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		busyHits.Add(1)
		http.Error(w, "Currently running a fiddle.", http.StatusTooManyRequests)
	}))
	defer busyServer.Close()

	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer goodServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-good", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{
		{Name: "fiddler-busy", IP: busyServer.Listener.Addr().String()},
		{Name: "fiddler-good", IP: goodServer.Listener.Addr().String()},
	}

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	r.deleteWG.Wait()
	assert.LessOrEqual(t, busyHits.Load(), int32(1))
	assert.Equal(t, []fiddlerPod{{Name: "fiddler-busy", IP: busyServer.Listener.Addr().String()}}, r.pods())
}

func TestRun_RetriesAcrossPodRefreshAndSucceeds(t *testing.T) {
	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := fmt.Fprintln(w, `{"Errors": ""}`)
		require.NoError(t, err)
	}))
	defer goodServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	k8sMock.On("DeletePod", testutils.AnyContext, fakeNamespace, "fiddler-new", metav1.DeleteOptions{}).Return(nil).Once()

	r := newTestRunner(t, k8sMock)
	r.retryBaseDelay = 10 * time.Millisecond

	go func() {
		time.Sleep(25 * time.Millisecond)
		r.mutex.Lock()
		r.fiddlerPods = []fiddlerPod{{Name: "fiddler-new", IP: goodServer.Listener.Addr().String()}}
		r.mutex.Unlock()
	}()

	res, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.NoError(t, err)
	require.NotNil(t, res)
	r.deleteWG.Wait()
	assert.Empty(t, r.pods())
}

func TestRun_RespectsContextCancellationDuringRetryBackoff(t *testing.T) {
	busyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Currently running a fiddle.", http.StatusTooManyRequests)
	}))
	defer busyServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	r := newTestRunner(t, k8sMock)
	r.retryBaseDelay = 5 * time.Second
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-busy", IP: busyServer.Listener.Addr().String()}}

	beforeExhaustion := runExhaustion.Get()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := r.Run(ctx, false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, time.Second)
	assert.Equal(t, beforeExhaustion, runExhaustion.Get())
}

func TestRun_ExhaustsRetriesAndIncrementsRunExhaustion(t *testing.T) {
	var hits atomic.Int32
	busyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "Currently running a fiddle.", http.StatusTooManyRequests)
	}))
	defer busyServer.Close()

	k8sMock := k8s_mocks.NewClient(t)
	r := newTestRunner(t, k8sMock)
	r.fiddlerPods = []fiddlerPod{{Name: "fiddler-busy", IP: busyServer.Listener.Addr().String()}}

	beforeExhaustion := runExhaustion.Get()
	_, err := r.Run(context.Background(), false, &types.FiddleContext{Code: "void draw(SkCanvas* c) {}", Hash: "abc"})
	require.Error(t, err)
	assert.Equal(t, int32(numRetries), hits.Load())
	assert.Equal(t, beforeExhaustion+1, runExhaustion.Get())
}
