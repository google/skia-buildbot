// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// k8s_checker is an application that checks for the following and alerts if necessary:
// * Dirty images checked into K8s config files.
// * Dirty configs running in K8s.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.skia.org/infra/go/git"
	gitiles_mocks "go.skia.org/infra/go/gitiles/mocks"
	"go.skia.org/infra/go/httputils"
	k8s_mocks "go.skia.org/infra/go/k8s/mocks"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/k8s-checker/go/k8s_config"
)

func TestParseNamespaceAllowFilterFlag_MalFormed_ReturnsError(t *testing.T) {
	_, err := parseNamespaceAllowFilterFlag([]string{
		"this flag value contains no colon",
	})
	require.Error(t, err)
}

func TestParseNamespaceAllowFilterFlag_HappyPath(t *testing.T) {
	actual, err := parseNamespaceAllowFilterFlag([]string{
		"gmp-system:rule-evaluator",
		"gmp-system:collector",
		"kube-system:calico-node",
		"kube-system:calico-typha",
		"kube-system:fluentbit",
		"kube-system:gke-metadata-server",
		"kube-system:ip-masq-agent",
		"kube-system:kube-dns",
	})
	require.NoError(t, err)
	expected := allowedAppsInNamespace{
		"gmp-system":  []string{"rule-evaluator", "collector"},
		"kube-system": []string{"calico-node", "calico-typha", "fluentbit", "gke-metadata-server", "ip-masq-agent", "kube-dns"},
	}
	require.Equal(t, expected, actual)
}

func TestAddMetricForImageAge_NameIsSHA256_UpdatesMetricWithAZeroValue(t *testing.T) {
	ctx := context.Background()
	metrics := map[metrics2.Int64Metric]struct{}{}
	imageNameWithSHA256 := "gcr.io/skia-public/k8s-deployer@sha256:9f506a343f3e63174384d85e4ae75a1c1d16b896122170fe7ecc282bdfbdcf2d"

	err := addMetricForImageAge(ctx, "my-app", "my-app-container", "my-namepspace", "my-yaml", "my-repo", imageNameWithSHA256, metrics)
	require.NoError(t, err)

	// Confirm only one metric was added and that it has a zero value.
	require.Len(t, metrics, 1)
	for staleMetric := range metrics {
		require.Equal(t, int64(0), staleMetric.Get())
	}
}

func TestAddMetricForImageAge_NameHasDateEncoded_UpdatesMetricWithDaysSinceThatDate(t *testing.T) {
	imageTime := time.Date(2020, time.January, 1, 1, 1, 0, 0, time.UTC)
	ctx := now.TimeTravelingContext(t.Context(), imageTime.Add(time.Hour*49)) // Two days (plus a smidge).

	//  gcr.io/skia-public/emailservice:2022-07-06T16_08_06Z-jcgregorio-e0bf15f-clean
	imageName := fmt.Sprintf("gcr.io/skia-public/emailservice:%s-jcgregorio-e0bf15f-clean", imageTime.Format("2006-01-02T15_04_05Z07:00"))

	metrics := map[metrics2.Int64Metric]struct{}{}

	err := addMetricForImageAge(ctx, "my-app", "my-app-container", "my-namepspace", "my-yaml", "my-repo", imageName, metrics)
	require.NoError(t, err)

	// Confirm only one metric was added and that it has a value of 2 days.
	require.Len(t, metrics, 1)
	for staleMetric := range metrics {
		require.Equal(t, int64(2), staleMetric.Get())
	}
}

func TestAddMetricForImageAge_NameHasInvalidDateEncoded_ReturnsError(t *testing.T) {
	invalidDate := "gcr.io/skia-public/emailservice:ThisIsNotAValidDateZ-jcgregorio-e0bf15f-clean"

	metrics := map[metrics2.Int64Metric]struct{}{}
	err := addMetricForImageAge(context.Background(), "my-app", "my-app-container", "my-namepspace", "my-yaml", "my-repo", invalidDate, metrics)
	require.Error(t, err)
}

func TestExtractAppConfigs_IncludesWorkerDeployment(t *testing.T) {
	const yamlContents = `apiVersion: temporal.io/v1alpha1
kind: WorkerDeployment
metadata:
  name: perf-bisect-worker
  namespace: perf
spec:
  replicas: 4
  template:
    metadata:
      labels:
        app: perf-bisect-worker
        appgroup: perf
    spec:
      containers:
        - name: worker
          image: gcr.io/skia-public/bisect_workflow@sha256:5c97df33dc3e6c26d921de0e09b9f5dc10de6e8515248cc4d410baadb045468e
`
	k8sConfigs, _, err := k8s_config.ParseK8sConfigFile([]byte(yamlContents))
	require.NoError(t, err)

	apps, namespaces, containers, volumeClaims := extractAppConfigs(k8sConfigs)
	require.Equal(t, []string{"perf-bisect-worker"}, apps)
	require.Equal(t, []string{"perf"}, namespaces)
	require.Len(t, containers, 1)
	require.Len(t, containers[0], 1)
	require.Equal(t, "worker", containers[0][0].Name)
	require.Equal(t, "gcr.io/skia-public/bisect_workflow@sha256:5c97df33dc3e6c26d921de0e09b9f5dc10de6e8515248cc4d410baadb045468e", containers[0][0].Image)
	require.Len(t, volumeClaims, 1)
	require.Empty(t, volumeClaims[0])
}

func makeTestDeploymentYAML(app, container, image string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: default
spec:
  template:
    metadata:
      labels:
        app: %s
    spec:
      containers:
        - name: %s
          image: %s
`, app, app, container, image))
}

func mustFileInfo(t *testing.T, name string, typ git.ObjectType) os.FileInfo {
	t.Helper()
	mode := "100644"
	if typ == git.ObjectTypeTree {
		mode = "040000"
	}
	fi, err := git.MakeFileInfo(name, mode, typ, 0)
	require.NoError(t, err)
	return fi
}

func TestNewGitilesHTTPClient_SetsBoundedTimeoutAndAuthTransport(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})
	c := newGitilesHTTPClient(ts)
	require.Equal(t, gitilesRequestTimeout, c.Timeout)
	require.Less(t, c.Timeout, httputils.REQUEST_TIMEOUT)

	resp, err := c.Get(srv.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "Bearer test-token", gotAuth)
}

func TestGetConfigs_CachesByCommitHash(t *testing.T) {
	ctx := context.Background()
	const (
		repoURL = "https://skia.googlesource.com/k8s-config"
		cluster = "skia-public"
	)

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)

	app1V1 := makeTestDeploymentYAML("app1", "c1", "gcr.io/skia-public/app1@sha256:1111")
	app2V1 := makeTestDeploymentYAML("app2", "c2", "gcr.io/skia-public/app2@sha256:2222")
	app1V2 := makeTestDeploymentYAML("app1", "c1", "gcr.io/skia-public/app1@sha256:3333")

	// First round at commit1: fetches directory and YAML files only.
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return([]os.FileInfo{
		mustFileInfo(t, "subdir", git.ObjectTypeTree),
		mustFileInfo(t, "README.md", git.ObjectTypeBlob),
		mustFileInfo(t, "app2.yml", git.ObjectTypeBlob),
		mustFileInfo(t, "app1.yaml", git.ObjectTypeBlob),
		mustFileInfo(t, "invalid.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/app2.yml", "commit1").Return(app2V1, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/app1.yaml", "commit1").Return(app1V1, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/invalid.yaml", "commit1").Return([]byte(":\tinvalid: [yaml"), nil).Once()

	commitHash, configs, err := getConfigs(ctx, mockRepo, repoURL, cluster, "", nil)
	require.NoError(t, err)
	require.Equal(t, "commit1", commitHash)
	require.Len(t, configs, 2)
	require.Contains(t, configs, "app2.yml")
	require.Contains(t, configs, "app1.yaml")
	require.Equal(t, "gcr.io/skia-public/app1@sha256:1111", configs["app1.yaml"].Deployment[0].Spec.Template.Spec.Containers[0].Image)

	// Second round at same commit1: only ResolveRef is called.
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	commitHashAgain, configsAgain, err := getConfigs(ctx, mockRepo, repoURL, cluster, commitHash, configs)
	require.NoError(t, err)
	require.Equal(t, "commit1", commitHashAgain)
	require.Equal(t, configs, configsAgain)

	// Third round at commit2: re-fetches and updates cached configs.
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit2", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit2").Return([]os.FileInfo{
		mustFileInfo(t, "app1.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/app1.yaml", "commit2").Return(app1V2, nil).Once()

	commitHashV2, configsV2, err := getConfigs(ctx, mockRepo, repoURL, cluster, commitHashAgain, configsAgain)
	require.NoError(t, err)
	require.Equal(t, "commit2", commitHashV2)
	require.Len(t, configsV2, 1)
	require.Contains(t, configsV2, "app1.yaml")
	require.Equal(t, "gcr.io/skia-public/app1@sha256:3333", configsV2["app1.yaml"].Deployment[0].Spec.Template.Spec.Containers[0].Image)
}

func TestGetConfigs_FetchesInParallelWithBoundedConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const (
		repoURL  = "https://skia.googlesource.com/k8s-config"
		cluster  = "skia-public"
		numFiles = maxConcurrentGitilesFetches + 4
	)

	fileInfos := make([]os.FileInfo, numFiles)
	for i := range numFiles {
		fileInfos[i] = mustFileInfo(t, fmt.Sprintf("app-%02d.yaml", i), git.ObjectTypeBlob)
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var arrived atomic.Int32
	allWorkersActive := make(chan struct{})

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return(fileInfos, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, mock.AnythingOfType("string"), "commit1").Return(
		func(callCtx context.Context, srcPath, _ string) ([]byte, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}

			// Block until maxConcurrentGitilesFetches goroutines are active at once.
			if arrived.Add(1) == maxConcurrentGitilesFetches {
				close(allWorkersActive)
			}
			select {
			case <-allWorkersActive:
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
			return makeTestDeploymentYAML(srcPath, "c", "gcr.io/skia-public/img@sha256:aaaa"), nil
		},
	).Times(numFiles)

	commitHash, configs, err := getConfigs(ctx, mockRepo, repoURL, cluster, "", nil)
	require.NoError(t, err)
	require.Equal(t, "commit1", commitHash)
	require.Len(t, configs, numFiles)
	require.Equal(t, int32(maxConcurrentGitilesFetches), maxInFlight.Load())
}

func TestGetConfigs_ErrorCancelsSiblingsAndPreservesCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const (
		repoURL = "https://skia.googlesource.com/k8s-config"
		cluster = "skia-public"
	)

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)

	appV1 := makeTestDeploymentYAML("app1", "c1", "gcr.io/skia-public/app1@sha256:1111")

	// Populate cache with commit1.
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return([]os.FileInfo{
		mustFileInfo(t, "app1.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/app1.yaml", "commit1").Return(appV1, nil).Once()

	cachedCommitHash, configsV1, err := getConfigs(ctx, mockRepo, repoURL, cluster, "", nil)
	require.NoError(t, err)
	require.Equal(t, "commit1", cachedCommitHash)
	require.Len(t, configsV1, 1)

	// Next round resolves to commit2; one file fails while sibling blocks on context.
	siblingStarted := make(chan struct{})
	siblingCanceled := make(chan struct{})
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit2", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit2").Return([]os.FileInfo{
		mustFileInfo(t, "slow.yaml", git.ObjectTypeBlob),
		mustFileInfo(t, "fail.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/slow.yaml", "commit2").Return(
		func(callCtx context.Context, _, _ string) ([]byte, error) {
			close(siblingStarted)
			<-callCtx.Done()
			close(siblingCanceled)
			return nil, callCtx.Err()
		},
	).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/fail.yaml", "commit2").Return(
		func(_ context.Context, _, _ string) ([]byte, error) {
			<-siblingStarted
			return nil, errors.New("gitiles timeout")
		},
	).Once()

	cachedCommitHash, cachedConfigs, err := getConfigs(ctx, mockRepo, repoURL, cluster, cachedCommitHash, configsV1)
	require.Error(t, err)
	require.Contains(t, err.Error(), "gitiles timeout")
	<-siblingCanceled
	require.Equal(t, "commit1", cachedCommitHash)
	require.Equal(t, configsV1, cachedConfigs)

	// Previous commit1 cache entry remains intact.
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	commitHashAfterErr, cachedAfterErr, err := getConfigs(ctx, mockRepo, repoURL, cluster, cachedCommitHash, cachedConfigs)
	require.NoError(t, err)
	require.Equal(t, "commit1", commitHashAfterErr)
	require.Equal(t, configsV1, cachedAfterErr)
}

func TestGetConfigs_CancelledContextDoesNotCachePartialResults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	const (
		repoURL = "https://skia.googlesource.com/k8s-config"
		cluster = "skia-public"
	)

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)

	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Once()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return(
		func(_ context.Context, _, _ string) ([]os.FileInfo, error) {
			// Cancel parent context before the parallel fetch loop starts.
			cancel()
			return []os.FileInfo{
				mustFileInfo(t, "app1.yaml", git.ObjectTypeBlob),
			}, nil
		},
	).Once()

	commitHash, configs, err := getConfigs(ctx, mockRepo, repoURL, cluster, "", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, commitHash)
	require.Nil(t, configs)
}

func TestPerformChecks_UsesCachedConfigsAcrossRounds(t *testing.T) {
	ctx := context.Background()
	const (
		repoURL = "https://skia.googlesource.com/k8s-config"
		cluster = "skia-public"
	)

	mockK8s := &k8s_mocks.Client{}
	defer mockK8s.AssertExpectations(t)
	ns := v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	pod := v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app-pod",
			Namespace: "default",
			Labels:    map[string]string{"app": "my-app"},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{Name: "my-container", Image: "gcr.io/skia-public/my-app@sha256:abcd"},
			},
		},
	}
	mockK8s.On("ListNamespaces", ctx, metav1.ListOptions{}).Return([]v1.Namespace{ns}, nil).Twice()
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{FieldSelector: "status.phase=Failed"}).Return([]v1.Pod{}, nil).Twice()
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{}).Return([]v1.Pod{pod}, nil).Twice()
	mockK8s.On("GetEvents", ctx, "default").Return([]v1.Event{}, nil).Twice()
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{FieldSelector: "status.phase=Running"}).Return([]v1.Pod{pod}, nil).Twice()

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Twice()
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return([]os.FileInfo{
		mustFileInfo(t, "my-app.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/my-app.yaml", "commit1").Return(
		makeTestDeploymentYAML("my-app", "my-container", "gcr.io/skia-public/my-app@sha256:abcd"), nil,
	).Once()

	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	var cachedCommitHash string
	var cachedConfigs map[string]*k8s_config.K8sConfigFile

	firstRoundMetrics, cachedCommitHash, cachedConfigs, err := performChecks(ctx, cluster, repoURL, mockK8s, nil, mockRepo, oldMetrics, allowedAppsInNamespace{}, cachedCommitHash, cachedConfigs)
	require.NoError(t, err)
	require.NotEmpty(t, firstRoundMetrics)
	require.Equal(t, "commit1", cachedCommitHash)
	require.Len(t, cachedConfigs, 1)

	secondRoundMetrics, cachedCommitHash, cachedConfigs, err := performChecks(ctx, cluster, repoURL, mockK8s, nil, mockRepo, firstRoundMetrics, allowedAppsInNamespace{}, cachedCommitHash, cachedConfigs)
	require.NoError(t, err)
	require.NotEmpty(t, secondRoundMetrics)
	require.Equal(t, "commit1", cachedCommitHash)
	require.Len(t, cachedConfigs, 1)
}

func TestPerformChecks_SameAppAcrossMultipleFiles_MergesContainers(t *testing.T) {
	ctx := context.Background()
	const (
		repoURL = "https://skia.googlesource.com/k8s-config"
		cluster = "skia-public"
		rounds  = 10
	)

	mockK8s := &k8s_mocks.Client{}
	defer mockK8s.AssertExpectations(t)
	ns := v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	pod := v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-app-pod",
			Namespace: "default",
			Labels:    map[string]string{"app": "shared-app"},
		},
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{Name: "container-a", Image: "gcr.io/skia-public/shared-app@sha256:aaaa"},
				{Name: "container-b", Image: "gcr.io/skia-public/shared-app@sha256:bbbb"},
			},
		},
	}
	mockK8s.On("ListNamespaces", ctx, metav1.ListOptions{}).Return([]v1.Namespace{ns}, nil).Times(rounds)
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{FieldSelector: "status.phase=Failed"}).Return([]v1.Pod{}, nil).Times(rounds)
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{}).Return([]v1.Pod{pod}, nil).Times(rounds)
	mockK8s.On("GetEvents", ctx, "default").Return([]v1.Event{}, nil).Times(rounds)
	mockK8s.On("ListPods", ctx, "default", metav1.ListOptions{FieldSelector: "status.phase=Running"}).Return([]v1.Pod{pod}, nil).Times(rounds)

	mockRepo := &gitiles_mocks.GitilesRepo{}
	defer mockRepo.AssertExpectations(t)
	mockRepo.On("ResolveRef", ctx, git.MainBranch).Return("commit1", nil).Times(rounds)
	mockRepo.On("ListDirAtRef", ctx, cluster, "commit1").Return([]os.FileInfo{
		mustFileInfo(t, "shared-app-a.yaml", git.ObjectTypeBlob),
		mustFileInfo(t, "shared-app-b.yaml", git.ObjectTypeBlob),
	}, nil).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/shared-app-a.yaml", "commit1").Return(
		makeTestDeploymentYAML("shared-app", "container-a", "gcr.io/skia-public/shared-app@sha256:aaaa"), nil,
	).Once()
	mockRepo.On("ReadFileAtRef", testutils.AnyContext, "skia-public/shared-app-b.yaml", "commit1").Return(
		makeTestDeploymentYAML("shared-app", "container-b", "gcr.io/skia-public/shared-app@sha256:bbbb"), nil,
	).Once()

	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	var cachedCommitHash string
	var cachedConfigs map[string]*k8s_config.K8sConfigFile
	for range rounds {
		var err error
		oldMetrics, cachedCommitHash, cachedConfigs, err = performChecks(ctx, cluster, repoURL, mockK8s, nil, mockRepo, oldMetrics, allowedAppsInNamespace{}, cachedCommitHash, cachedConfigs)
		require.NoError(t, err)
		for _, container := range []string{"container-a", "container-b"} {
			m := metrics2.GetInt64Metric(runningContainerHasConfigMetric, map[string]string{
				"app":       "shared-app",
				"container": container,
				"repo":      repoURL,
				"cluster":   cluster,
				"namespace": "default",
			})
			require.Equal(t, int64(1), m.Get())
		}
	}
}
