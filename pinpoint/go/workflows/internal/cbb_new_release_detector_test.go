// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package internal

import (
	"context"
	"errors"
	"maps"
	"testing"

	rbeclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/pinpoint/go/backends"
	"go.skia.org/infra/pinpoint/go/common"
	"go.skia.org/infra/pinpoint/go/run_benchmark"
	"go.skia.org/infra/pinpoint/go/workflows"
)

func TestCollectBrowserVersionsActivity_NilCAS_ReturnsDescriptiveError(t *testing.T) {
	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{
				TaskID: "task-missing-stp",
				Status: run_benchmark.State(backends.RunBenchmarkFailure),
				CAS:    nil,
			},
		},
	}

	res, err := CollectBrowserVersionsActivity(context.Background(), "safari", "mac", cr)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "browser_versions task task-missing-stp finished with status BENCHMARK_FAILURE and no CAS output")
}

type fakeCASBlobClient struct {
	rootDirs   map[string]*repb.Directory
	blobs      map[string][]byte
	readErr    error
	closeCount int
}

func (f *fakeCASBlobClient) Close() error {
	f.closeCount++
	return nil
}

func (f *fakeCASBlobClient) ReadProto(_ context.Context, d digest.Digest, msg proto.Message) (*rbeclient.MovedBytesMetadata, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	dir, ok := f.rootDirs[d.String()]
	if !ok {
		return nil, skerr.Fmt("root directory digest not found")
	}
	proto.Merge(msg, dir)
	return nil, nil
}

func (f *fakeCASBlobClient) ReadBlob(_ context.Context, d digest.Digest) ([]byte, *rbeclient.MovedBytesMetadata, error) {
	if f.readErr != nil {
		return nil, nil, f.readErr
	}
	blob, ok := f.blobs[d.String()]
	if !ok {
		return nil, nil, skerr.Fmt("blob digest not found")
	}
	return blob, nil, nil
}

func makeFakeBrowserVersionsCAS(rootHash, blobHash, versionsJSON string) (*apipb.CASReference, *repb.Directory, []byte) {
	blobBytes := []byte(versionsJSON)
	fileDigest := &repb.Digest{
		Hash:      blobHash,
		SizeBytes: int64(len(blobBytes)),
	}
	dir := &repb.Directory{
		Files: []*repb.FileNode{
			{
				Name:   browserVersionsFilename,
				Digest: fileDigest,
			},
		},
	}
	casRef := &apipb.CASReference{
		CasInstance: "projects/chrome-swarming/instances/default_instance",
		Digest: &apipb.Digest{
			Hash:      rootHash,
			SizeBytes: 100,
		},
	}
	return casRef, dir, blobBytes
}

func TestCollectBrowserVersions_ReusesAndClosesClientAcrossRuns(t *testing.T) {
	const rootHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const blobHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	casRef, dir, blob := makeFakeBrowserVersionsCAS(rootHash, blobHash, `{"stable":"27.0.1"}`)

	fakeClient := &fakeCASBlobClient{
		rootDirs: map[string]*repb.Directory{
			rootHash + "/100": dir,
		},
		blobs: map[string][]byte{
			digest.Digest{Hash: blobHash, Size: int64(len(blob))}.String(): blob,
		},
	}

	var dialCalls []string
	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{TaskID: "t1", CAS: casRef},
			{TaskID: "t2", CAS: casRef},
			{TaskID: "t3", CAS: casRef},
		},
	}

	got, err := collectBrowserVersions(context.Background(), "safari", "mac", cr, func(_ context.Context, instance string) (casBlobClient, error) {
		dialCalls = append(dialCalls, instance)
		return fakeClient, nil
	})

	require.NoError(t, err)
	assert.Equal(t, []BuildInfo{{
		Browser:  "safari",
		Channel:  "stable",
		Platform: "mac",
		Version:  "27.0.1",
	}}, got)
	assert.Equal(t, []string{casRef.CasInstance}, dialCalls)
	assert.Equal(t, 1, fakeClient.closeCount)
}

func TestCollectBrowserVersions_ErrorOnSubsequentRun_ClosesDialedClient(t *testing.T) {
	const rootHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const blobHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	casRef, dir, blob := makeFakeBrowserVersionsCAS(rootHash, blobHash, `{"stable":"27.0.1"}`)

	fakeClient := &fakeCASBlobClient{
		rootDirs: map[string]*repb.Directory{
			rootHash + "/100": dir,
		},
		blobs: map[string][]byte{
			digest.Digest{Hash: blobHash, Size: int64(len(blob))}.String(): blob,
		},
	}

	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{TaskID: "t1", CAS: casRef},
			{TaskID: "t2", Status: run_benchmark.State(backends.RunBenchmarkFailure), CAS: nil},
		},
	}

	got, err := collectBrowserVersions(context.Background(), "safari", "mac", cr, func(_ context.Context, _ string) (casBlobClient, error) {
		return fakeClient, nil
	})

	require.ErrorContains(t, err, "no CAS output")
	assert.Nil(t, got)
	assert.Equal(t, 1, fakeClient.closeCount)
}

func TestCollectBrowserVersions_MultipleInstances_ClosesAllClients(t *testing.T) {
	const rootHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const blobHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	casRef1, dir, blob := makeFakeBrowserVersionsCAS(rootHash, blobHash, `{"stable":"130.0"}`)
	casRef2 := &apipb.CASReference{
		CasInstance: "projects/chromium-swarm/instances/default_instance",
		Digest:      casRef1.Digest,
	}

	client1 := &fakeCASBlobClient{
		rootDirs: map[string]*repb.Directory{rootHash + "/100": dir},
		blobs:    map[string][]byte{digest.Digest{Hash: blobHash, Size: int64(len(blob))}.String(): blob},
	}
	client2 := &fakeCASBlobClient{
		rootDirs: map[string]*repb.Directory{rootHash + "/100": dir},
		blobs:    map[string][]byte{digest.Digest{Hash: blobHash, Size: int64(len(blob))}.String(): blob},
	}
	clientsByInstance := map[string]*fakeCASBlobClient{
		casRef1.CasInstance: client1,
		casRef2.CasInstance: client2,
	}

	var dialed []string
	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{TaskID: "t1", CAS: casRef1},
			{TaskID: "t2", CAS: casRef2},
		},
	}

	got, err := collectBrowserVersions(context.Background(), "edge", "windows", cr, func(_ context.Context, instance string) (casBlobClient, error) {
		dialed = append(dialed, instance)
		return clientsByInstance[instance], nil
	})

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, []string{casRef1.CasInstance, casRef2.CasInstance}, dialed)
	assert.Equal(t, 1, client1.closeCount)
	assert.Equal(t, 1, client2.closeCount)
}

func TestCollectBrowserVersionsActivity_DisallowedInstance_ReturnsErrorWithoutDialing(t *testing.T) {
	cr := &CommitRun{
		Runs: []*workflows.TestRun{
			{
				TaskID: "t1",
				CAS: &apipb.CASReference{
					CasInstance: "projects/unknown-swarming/instances/default_instance",
					Digest:      &apipb.Digest{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SizeBytes: 10},
				},
			},
		},
	}

	got, err := CollectBrowserVersionsActivity(context.Background(), "safari", "mac", cr)
	require.ErrorContains(t, err, "not within the set of allowed instances")
	assert.Nil(t, got)
}

func TestSendCbbStpDownloadErrorEmail_DispatchesDiagnosticAlertEmail(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		sendCbbStpDownloadErrorEmail(ctx, errors.New("missing <dmg> link & error"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB STP download failed", capturedSubject)
	assert.Contains(t, capturedBody, "https://skia-temporal-ui.corp.goog/namespaces/perf-internal/workflows/")
	assert.Contains(t, capturedBody, "missing &lt;dmg&gt; link &amp; error")
	assert.Contains(t, capturedBody, "https://developer.apple.com/safari/resources/")
	assert.Contains(t, capturedBody, "https://chrome-infra-packages.appspot.com/p/infra/chromeperf/cbb/safari_technology_preview")
	assert.Contains(t, capturedBody, "cipd set-ref")
	assert.Contains(t, capturedBody, "cipd create")
	env.AssertExpectations(t)
}

func TestSendCbbStpDownloadErrorEmail_DevTaskQueue_UsesExperimentalCipdPath(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{TaskQueue: "localhost.dev"})
		sendCbbStpDownloadErrorEmail(ctx, errors.New("dev run failure"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Contains(t, capturedBody, "https://temporal-ui-dev.corp.goog/namespaces/perf-internal/workflows/")
	assert.Contains(t, capturedBody, "https://chrome-infra-packages.appspot.com/p/experimental/chromeperf/cbb/safari_technology_preview")
	assert.Contains(t, capturedBody, "cipd set-ref experimental/chromeperf/cbb/safari_technology_preview")
	assert.Contains(t, capturedBody, "cipd create -name experimental/chromeperf/cbb/safari_technology_preview")
	assert.NotContains(t, capturedBody, "infra/chromeperf/cbb/safari_technology_preview")
	env.AssertExpectations(t)
}

func TestSendCbbRunnerErrorEmail_SendsToChromeCbb(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedTo []string
	var capturedSubject string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
	}).Return(nil).Once()

	p := &CbbRunnerParams{
		BotConfig: "mac-m4-mini-perf-cbb",
		Commit:    common.NewCombinedCommit(common.NewChromiumCommit("ee7ef8016281439932a81bdac80a66f9a31efb62")),
		Browser:   "chrome",
		Channel:   "stable",
	}
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		sendCbbRunnerErrorEmail(ctx, "cbb_runner-chrome-stable-m4", p, errors.New("benchmark failed"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{"chrome-cbb@google.com"}, capturedTo)
	assert.Equal(t, `CBB runner "cbb_runner-chrome-stable-m4" failed`, capturedSubject)
	env.AssertExpectations(t)
}

func TestSendCbbBrowserVersionsErrorEmail_Edge_OmitsStpGuidance(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		sendCbbBrowserVersionsErrorEmail(ctx, "edge", errors.New("browser version conflict: edge stable has both 130.0.2849.46 and 130.0.2849.52"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB edge version detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "browser version conflict: edge stable has both 130.0.2849.46 and 130.0.2849.52")
	assert.Contains(t, capturedBody, "win-victus-perf-cbb")
	assert.Contains(t, capturedBody, "win-arm64-snapdragon-elite-perf-cbb")
	assert.Contains(t, capturedBody, "win-dell-pro-16-perf-cbb")
	assert.NotContains(t, capturedBody, "safari_technology_preview")
	assert.NotContains(t, capturedBody, "cipd ")
	assert.NotContains(t, capturedBody, "developer.apple.com")
	env.AssertExpectations(t)
}

func TestSendCbbBrowserVersionsErrorEmail_DispatchesDiagnosticAlertEmail(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		sendCbbBrowserVersionsErrorEmail(ctx, "safari", errors.New("browser_versions task 123 finished with status BENCHMARK_FAILURE and no CAS output"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB safari version detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "safari")
	assert.Contains(t, capturedBody, "https://skia-temporal-ui.corp.goog/namespaces/perf-internal/workflows/")
	assert.Contains(t, capturedBody, "browser_versions task 123 finished with status BENCHMARK_FAILURE and no CAS output")
	assert.Contains(t, capturedBody, "https://developer.apple.com/safari/resources/")
	assert.Contains(t, capturedBody, "https://chrome-infra-packages.appspot.com/p/infra/chromeperf/cbb/safari_technology_preview")
	assert.Contains(t, capturedBody, "cipd set-ref")
	assert.Contains(t, capturedBody, "cipd create")
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_DownloadSafariTPFails_SendsAlertEmailAndReturnsError(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return([]BuildInfo{}, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{}, nil).Once()
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).Return((*PendingReleaseCL)(nil), nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("", errors.New("unable to find STP download link for detected OS (macos27)")).Once()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	assert.Contains(t, env.GetWorkflowError().Error(), "unable to find STP download link for detected OS (macos27)")
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB STP download failed", capturedSubject)
	assert.Contains(t, capturedBody, "unable to find STP download link for detected OS (macos27)")
	assert.Contains(t, capturedBody, "https://developer.apple.com/safari/resources/")
	assert.Contains(t, capturedBody, "infra/chromeperf/cbb/safari_technology_preview")
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_GetBrowserVersionsFails_SendsAlertEmailAndContinues(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	edgeBuild := BuildInfo{
		Browser:  "edge",
		Channel:  "stable",
		Platform: "windows",
		Version:  "130.0.2849.46",
	}

	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(nil, errors.New("browser_versions task failed on mac-m4-mini-perf-cbb")).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeBuild}, nil).Once()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, []BuildInfo{edgeBuild}, false).Return((*PendingReleaseCL)(nil), nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("254", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB safari version detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "browser_versions task failed on mac-m4-mini-perf-cbb")
	env.AssertExpectations(t)
}

// checkRecorder is a Temporal metrics handler that keeps the CBB checks that
// recordCbbSuccess reports.
type checkRecorder struct {
	client.MetricsHandler
	tags   map[string]string
	passed map[string]bool
}

func newCheckRecorder() *checkRecorder {
	return &checkRecorder{MetricsHandler: client.MetricsNopHandler, passed: map[string]bool{}}
}

func (r *checkRecorder) WithTags(tags map[string]string) client.MetricsHandler {
	merged := map[string]string{}
	maps.Copy(merged, r.tags)
	maps.Copy(merged, tags)
	return &checkRecorder{MetricsHandler: r.MetricsHandler, tags: merged, passed: r.passed}
}

func (r *checkRecorder) Gauge(name string) client.MetricsGauge {
	if name != "cbb_last_success_timestamp_seconds" {
		return r.MetricsHandler.Gauge(name)
	}
	return gaugeFunc(func(float64) { r.passed[r.tags["check"]] = true })
}

type gaugeFunc func(float64)

func (f gaugeFunc) Update(v float64) { f(v) }

var (
	safariWithStp255 = []BuildInfo{
		{Browser: "safari", Channel: "stable", Platform: "mac", Version: "27.0.1 (22625.1.29.11.28)"},
		{Browser: "safari", Channel: "technology-preview", Platform: "mac", Version: "27.0 (Release 255, 22627.1.4.19.1)"},
	}
	edgeStable = BuildInfo{Browser: "edge", Channel: "stable", Platform: "windows", Version: "130.0.2849.46"}
)

func newDetectorTestEnv(recorder *checkRecorder) *testsuite.TestWorkflowEnvironment {
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).Return((*PendingReleaseCL)(nil), nil).Once()
	return env
}

func TestCbbNewReleaseDetectorWorkflow_FleetRunsLatestStp_RecordsEveryCheck(t *testing.T) {
	recorder := newCheckRecorder()
	env := newDetectorTestEnv(recorder)
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, map[string]bool{
		"browser_versions_safari": true,
		"browser_versions_edge":   true,
		"daily_run":               true,
		"stp_on_fleet":            true,
	}, recorder.passed)
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_FleetBehindApple_SkipsStpOnFleet(t *testing.T) {
	recorder := newCheckRecorder()
	env := newDetectorTestEnv(recorder)
	safariWithStp254 := []BuildInfo{
		{Browser: "safari", Channel: "stable", Platform: "mac", Version: "27.0.1 (22625.1.29.11.28)"},
		{Browser: "safari", Channel: "technology-preview", Platform: "mac", Version: "27.0 (Release 254, 21626.1.8.19.2)"},
	}
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp254, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, map[string]bool{
		"browser_versions_safari": true,
		"browser_versions_edge":   true,
		"daily_run":               true,
	}, recorder.passed)
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_SafariVersionsFail_SkipsSafariChecks(t *testing.T) {
	recorder := newCheckRecorder()
	env := newDetectorTestEnv(recorder)
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(nil, errors.New("browser_versions task failed on mac-m4-mini-perf-cbb")).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, map[string]bool{
		"browser_versions_edge": true,
		"daily_run":             true,
	}, recorder.passed)
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_DownloadSafariTPFails_SkipsDailyRun(t *testing.T) {
	recorder := newCheckRecorder()
	env := newDetectorTestEnv(recorder)
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("", errors.New("want one macOS major version on the live CBB Mac bots, got [26 27]")).Once()
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	assert.Equal(t, map[string]bool{
		"browser_versions_safari": true,
		"browser_versions_edge":   true,
	}, recorder.passed)
	env.AssertExpectations(t)
}

func TestSendCbbReleaseDetectorErrorEmail_DispatchesDiagnosticAlertEmail(t *testing.T) {
	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		sendCbbReleaseDetectorErrorEmail(ctx, errors.New("gerrit <503> & timeout"))
		return nil
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB release detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "https://skia-temporal-ui.corp.goog/namespaces/perf-internal/workflows/")
	assert.Contains(t, capturedBody, "gerrit &lt;503&gt; &amp; timeout")
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_NoNewBuilds_SkipsWaitForClSubmission(t *testing.T) {
	recorder := newCheckRecorder()
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).Return((*PendingReleaseCL)(nil), nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result ChromeReleaseInfo
	require.NoError(t, env.GetWorkflowResult(&result))
	assert.Empty(t, result.Builds)
	assert.True(t, recorder.passed["daily_run"])
	env.AssertNotCalled(t, "WaitForClSubmissionActivity", mock.Anything, mock.Anything)
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_PendingCL_PollsSubmissionAndReturnsCommitInfo(t *testing.T) {
	recorder := newCheckRecorder()
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()

	pending := &PendingReleaseCL{
		ChangeID: "chromium%2Fsrc~12345",
		Builds:   []BuildInfo{edgeStable},
	}
	expected := &ChromeReleaseInfo{
		CommitPosition: "1704567",
		CommitHash:     "ee7ef8016281439932a81bdac80a66f9a31efb62",
		Builds:         nil,
	}
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).Return(pending, nil).Once()
	env.OnActivity(WaitForClSubmissionActivity, mock.Anything, pending).Return(expected, nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var result ChromeReleaseInfo
	require.NoError(t, env.GetWorkflowResult(&result))
	assert.Equal(t, *expected, result)
	assert.True(t, recorder.passed["daily_run"])
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_DetectAndUploadFails_SendsAlertEmailAndSkipsDailyRun(t *testing.T) {
	recorder := newCheckRecorder()
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).
		Return(nil, errors.New("chromiumdash 503 service unavailable"))

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	assert.Contains(t, env.GetWorkflowError().Error(), "chromiumdash 503 service unavailable")
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB release detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "chromiumdash 503 service unavailable")
	assert.False(t, recorder.passed["daily_run"])
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_WaitForClSubmissionFails_SendsAlertEmailAndSkipsDailyRun(t *testing.T) {
	recorder := newCheckRecorder()
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()

	pending := &PendingReleaseCL{
		ChangeID: "chromium%2Fsrc~99999",
		Builds:   []BuildInfo{edgeStable},
	}
	env.OnActivity(DetectAndUploadReleasesActivity, mock.Anything, mock.Anything, false).Return(pending, nil).Once()
	env.OnActivity(WaitForClSubmissionActivity, mock.Anything, pending).
		Return(nil, errors.New("CL chromium%2Fsrc~99999 was abandoned before submission"))

	var capturedTo []string
	var capturedSubject, capturedBody string
	env.OnActivity(SendEmailActivity, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		capturedTo = args.Get(1).([]string)
		capturedSubject = args.Get(2).(string)
		capturedBody = args.Get(3).(string)
	}).Return(nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	assert.Contains(t, env.GetWorkflowError().Error(), "CL chromium%2Fsrc~99999 was abandoned before submission")
	assert.Equal(t, []string{errorNotificationEmail}, capturedTo)
	assert.Equal(t, "CBB release detection failed", capturedSubject)
	assert.Contains(t, capturedBody, "CL chromium%2Fsrc~99999 was abandoned before submission")
	assert.False(t, recorder.passed["daily_run"])
	env.AssertExpectations(t)
}

func TestCbbNewReleaseDetectorWorkflow_LegacyVersion_CallsGetChromeReleasesInfoActivity(t *testing.T) {
	recorder := newCheckRecorder()
	testSuite := &testsuite.WorkflowTestSuite{}
	testSuite.SetMetricsHandler(recorder)
	env := testSuite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CbbGetBrowserVersionsWorkflow, workflow.RegisterOptions{Name: workflows.CbbGetBrowserVersions})
	env.OnGetVersion("split-cbb-release-activities", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "safari").Return(safariWithStp255, nil).Once()
	env.OnWorkflow(workflows.CbbGetBrowserVersions, mock.Anything, "edge").Return([]BuildInfo{edgeStable}, nil).Once()
	env.OnActivity(GetChromeReleasesInfoActivity, mock.Anything, mock.Anything, false).Return(&ChromeReleaseInfo{
		CommitPosition: "1704567",
		CommitHash:     "ee7ef8016281439932a81bdac80a66f9a31efb62",
		Builds:         nil,
	}, nil).Once()
	env.OnActivity(DownloadSafariTPActivity, mock.Anything, false).Return("255", nil).Once()

	env.ExecuteWorkflow(CbbNewReleaseDetectorWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.True(t, recorder.passed["daily_run"])
	env.AssertExpectations(t)
}
