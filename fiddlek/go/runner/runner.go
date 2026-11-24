// Copyright 2016 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Functions for the last mile of a fiddle, i.e. formatting the draw.cpp and
// then compiling and executing the code by dispatching a request to a fiddler.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opencensus.io/plugin/ochttp"
	"go.opencensus.io/trace"
	"go.skia.org/infra/fiddlek/go/linenumbers"
	"go.skia.org/infra/fiddlek/go/types"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/k8s"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/go/util/limitwriter"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// cppPrefix is a format string for the code that makes it compilable.
	cppPrefix = `#include "skia.h"
#include "fiddle_main.h"
DrawOptions GetDrawOptions() {
  static const char *path = %s; // Either a string, or 0.
  return DrawOptions(%d, %d, true, true, %v, %v, %v, %v, %v, path, %s, %d, %d, %d, %s);
}

%s
`
	// numRetries is the number of time to try to find a pod to run the fiddle
	// on before giving up.
	numRetries = 8

	// maxPodsPerTry is the maximum number of distinct pods tried per retry attempt.
	maxPodsPerTry = 10

	// defaultRetryBaseDelay is the base exponential backoff delay between retry
	// attempts. Across numRetries-1 sleeps, this spans 12.7s (>2 pod refresh cycles).
	defaultRetryBaseDelay = 100 * time.Millisecond

	// podDeleteTimeout bounds each Kubernetes API call to delete a used fiddler pod.
	podDeleteTimeout = 10 * time.Second

	// maxDeleteAttempts is the maximum number of attempts to delete a used pod
	// (initial delete plus retries during fiddlerIPsOneStep refreshes).
	maxDeleteAttempts = 3

	// fiddlerPort is the HTTP port served by fiddler pods (see --port in
	// fiddlek/go/fiddler/main.go).
	fiddlerPort = "8000"

	// localrunURL stands in for a fiddler pods URL when running locally.
	defaultLocalRunURL = "http://localhost:" + fiddlerPort + "/run"
)

var (
	runTotal      = metrics2.GetCounter("run_total", nil)
	runFailures   = metrics2.GetCounter("run_failures", nil)
	runExhaustion = metrics2.GetCounter("run_exhaustion", nil)
	podsTotal     = metrics2.GetInt64Metric("pods_total", nil)
	podsIdle      = metrics2.GetInt64Metric("pods_idle", nil)

	alreadyRunningFiddleErr = errors.New("Fiddle already running.")
	failedToSendErr         = errors.New("Failed to send request to fiddler.")
)

func toGrMipMapped(b bool) string {
	if b {
		return "skgpu::Mipmapped::kYes"
	} else {
		return "skgpu::Mipmapped::kNo"
	}
}

type fiddlerPod struct {
	Name string
	IP   string
}

type podDeleteState struct {
	attempts  int
	inFlight  bool
	succeeded bool
}

type Runner struct {
	sourceDir string
	local     bool
	// k8sClient is always nil when local is true.
	k8sClient      k8s.Client
	rand           *rand.Rand
	podURL         func(ip string) string
	retryBaseDelay time.Duration
	deleteWG       sync.WaitGroup

	mutex        sync.Mutex // mutex protects the members below.
	skiaGitHash  string
	fiddlerPods  []fiddlerPod
	deletedPods  map[string]*podDeleteState
	k8sNamespace string
}

func newWithK8sClient(local bool, sourceDir, k8sNamespace string, k8sClient k8s.Client) *Runner {
	return &Runner{
		sourceDir:      sourceDir,
		local:          local,
		k8sClient:      k8sClient,
		rand:           rand.New(rand.NewSource(time.Now().UnixNano())),
		podURL:         func(ip string) string { return fmt.Sprintf("http://%s:%s", ip, fiddlerPort) },
		retryBaseDelay: defaultRetryBaseDelay,
		fiddlerPods:    []fiddlerPod{},
		deletedPods:    map[string]*podDeleteState{},
		k8sNamespace:   k8sNamespace,
	}
}

func New(local bool, sourceDir, k8sNamespace string) (*Runner, error) {
	var k8sClient k8s.Client
	if !local {
		var err error
		k8sClient, err = k8s.NewInClusterClient(context.Background())
		if err != nil {
			return nil, skerr.Wrapf(err, "Failed to get in-cluster k8s client")
		}
	}
	return newWithK8sClient(local, sourceDir, k8sNamespace, k8sClient), nil
}

// Start loads the fiddler IPs and then starts a goroutine to update the IPs in the background.
func (r *Runner) Start(ctx context.Context) error {
	// Start the IP refresher.
	if err := r.fiddlerIPsOneStep(ctx); err != nil {
		return skerr.Wrapf(err, "Failed initial population of fiddlerIPs")
	}
	go r.fiddlerIPsRefresher(ctx)
	return nil
}

// isPodReady returns true if the pod is running, not terminating, and its
// PodReady condition is True.
func isPodReady(p v1.Pod) bool {
	if p.Status.Phase != v1.PodRunning || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == v1.PodReady {
			return c.Status == v1.ConditionTrue
		}
	}
	return false
}

// fiddlerIPsOneStep refreshes the list of Ready fiddler pods just once and
// retries any previously failed pod deletions for pods still active in Kubernetes.
func (r *Runner) fiddlerIPsOneStep(ctx context.Context) error {
	var pods []fiddlerPod
	readyNames := map[string]struct{}{}
	undeletedNames := map[string]struct{}{}
	if r.local {
		pods = []fiddlerPod{{Name: "local", IP: "127.0.0.1"}}
	} else {
		podList, err := r.k8sClient.ListPods(ctx, r.k8sNamespace, metav1.ListOptions{
			LabelSelector: "app=fiddler",
		})
		if err != nil {
			return skerr.Wrapf(err, "Could not list fiddler pods")
		}
		pods = make([]fiddlerPod, 0, len(podList))
		for _, p := range podList {
			if p.DeletionTimestamp == nil {
				undeletedNames[p.Name] = struct{}{}
			}
			// Note that the PodIP can be the empty string. Who knew?
			if p.Status.PodIP != "" && isPodReady(p) {
				readyNames[p.Name] = struct{}{}
				pods = append(pods, fiddlerPod{
					Name: p.Name,
					IP:   p.Status.PodIP,
				})
			}
		}
	}
	r.mutex.Lock()
	filtered := make([]fiddlerPod, 0, len(pods))
	for _, p := range pods {
		if _, deleted := r.deletedPods[p.Name]; !deleted {
			filtered = append(filtered, p)
		}
	}
	var toRetry []string
	for name, state := range r.deletedPods {
		if state.inFlight {
			continue
		}
		if state.succeeded {
			if _, stillReady := readyNames[name]; !stillReady {
				delete(r.deletedPods, name)
			}
			continue
		}
		if _, stillUndeleted := undeletedNames[name]; !stillUndeleted {
			delete(r.deletedPods, name)
			continue
		}
		if state.attempts < maxDeleteAttempts {
			state.attempts++
			state.inFlight = true
			toRetry = append(toRetry, name)
		} else {
			delete(r.deletedPods, name)
		}
	}
	r.fiddlerPods = filtered
	r.mutex.Unlock()

	for _, name := range toRetry {
		r.startPodDelete(ctx, name)
	}
	return nil
}

// fiddlerIPsRefresher will repeatedly refresh the list of fiddler pod IP addresses
// until the passed in context is cancelled.
func (r *Runner) fiddlerIPsRefresher(ctx context.Context) {
	fiddlerIPLiveness := metrics2.NewLiveness("fiddler_ips")
	util.RepeatCtx(ctx, 5*time.Second, func(ctx context.Context) {
		if err := r.fiddlerIPsOneStep(ctx); err != nil {
			sklog.Warningf("Failed to refresh fiddler IPs: %s", err)
		} else {
			fiddlerIPLiveness.Reset()
		}
	})
}

// prepCodeToCompile adds the line numbers and the right prefix code
// to the fiddle so it compiles and links correctly.
//
//	code - The code to compile.
//	opts - The user's options about how to run that code.
//
// Returns the prepped code.
func (r *Runner) prepCodeToCompile(code string, opts types.Options) string {
	code = linenumbers.LineNumbers(code)
	sourceImage := "0"
	if opts.Source != 0 {
		filename := fmt.Sprintf("%d.png", opts.Source)
		sourceImage = fmt.Sprintf("%q", filepath.Join(r.sourceDir, filename))
	}
	pdf := true
	skp := true
	if opts.Animated {
		pdf = false
		skp = false
	}
	offscreen_mipmap := toGrMipMapped(opts.OffScreenMipMap)
	source_mipmap := toGrMipMapped(opts.SourceMipMap)
	offscreen_width := opts.OffScreenWidth
	if offscreen_width == 0 {
		offscreen_width = 64
	}
	offscreen_height := opts.OffScreenHeight
	if offscreen_height == 0 {
		offscreen_height = 64
	}
	return fmt.Sprintf(cppPrefix, sourceImage, opts.Width, opts.Height, pdf, skp, opts.SRGB, opts.F16, opts.TextOnly, source_mipmap, offscreen_width, offscreen_height, opts.OffScreenSampleCount, offscreen_mipmap, code)
}

// ValidateOptions validates that the options make sense.
func ValidateOptions(opts types.Options) error {
	if opts.Animated {
		if opts.Duration <= 0 {
			return skerr.Fmt("Animation duration must be > 0.")
		}
		if opts.Duration > 60 {
			return skerr.Fmt("Animation duration must be < 60s.")
		}
	} else {
		opts.Duration = 0
	}
	if opts.OffScreen {
		if opts.OffScreenMipMap {
			if opts.OffScreenTexturable == false {
				return skerr.Fmt("OffScreenMipMap can only be true if OffScreenTexturable is true.")
			}
		}
		if opts.OffScreenWidth <= 0 || opts.OffScreenHeight <= 0 {
			return skerr.Fmt("OffScreen Width and Height must be > 0.")
		}
		if opts.OffScreenSampleCount < 0 {
			return skerr.Fmt("OffScreen SampleCount must be >= 0.")
		}
	}
	return nil
}

// singleRun sends a fiddle request to url and returns the parsed result, whether
// the target pod may have accepted the request (and therefore will shut down),
// and any error.
func (r *Runner) singleRun(ctx context.Context, url string, body io.Reader) (*types.Result, bool, error) {
	ctx, span := trace.StartSpan(ctx, "run.singleRun")
	defer span.End()

	//	client := httputils.NewTimeoutClient()
	client := &http.Client{Transport: &ochttp.Transport{}}
	var output bytes.Buffer

	var requestSent atomic.Bool
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() {
			requestSent.Store(true)
		},
	})
	req, err := http.NewRequestWithContext(traceCtx, http.MethodPost, url, body)
	if err != nil {
		sklog.Errorf("Failed to create POST request: %s", err)
		return nil, false, failedToSendErr
	}

	// Pods come and go, so don't keep the connection alive.
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		sklog.Errorf("Failed to POST to %q: %s", url, err)
		return nil, requestSent.Load(), failedToSendErr
	}
	defer util.Close(resp.Body)
	span.Annotate([]trace.Attribute{
		trace.Int64Attribute("status code", int64(resp.StatusCode)),
	}, "fiddler response")

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, false, alreadyRunningFiddleErr
	}
	n, err := io.Copy(limitwriter.New(&output, types.MAX_JSON_SIZE), resp.Body)
	if n == types.MAX_JSON_SIZE {
		return nil, true, skerr.Fmt("Response too large, truncated at %d bytes.", n)
	}
	truncOutput := util.Truncate(output.String(), 20)
	sklog.Infof("Got response: %q", truncOutput)
	if err != nil {
		return nil, true, skerr.Fmt("Failed to read response: %s", err)
	}
	// Parse the output into types.Result.
	res := &types.Result{}
	if err := json.Unmarshal(output.Bytes(), res); err != nil {
		sklog.Errorf("Received erroneous output: %q", truncOutput)
		return nil, true, skerr.Fmt("Failed to decode results from run at %q: %s, %q", url, err, truncOutput)
	}
	if strings.HasPrefix(res.Execute.Errors, "Invalid JSON Request") {
		sklog.Errorf("Failed to send valid JSON: res.Execute.Errors : %s", res.Execute.Errors)
		return nil, true, failedToSendErr
	}
	return res, true, nil
}

// Run executes fiddle_run and then parses the JSON output into types.Results.
//
//	local - Boolean, true if we are running locally.
func (r *Runner) Run(ctx context.Context, local bool, req *types.FiddleContext) (*types.Result, error) {
	ctx, span := trace.StartSpan(ctx, "run.Run")
	defer span.End()

	if len(req.Code) > types.MAX_CODE_SIZE {
		return nil, skerr.Fmt("Code size is too large.")
	}
	reqToSend := *req
	reqToSend.Code = r.prepCodeToCompile(req.Code, req.Options)
	runTotal.Inc(1)
	sklog.Infof("%q Sending: %q", req.Hash, reqToSend.Code)

	b, err := json.Marshal(reqToSend)
	if err != nil {
		return nil, skerr.Wrapf(err, "Failed to encode request")
	}

	// If not local then use the k8s api to pick an open fiddler pod to send
	// the request to. Send a GET / to each one until you find an idle instance.
	if local {
		res, _, err := r.singleRun(ctx, getLocalURL(ctx), bytes.NewReader(b))
		return res, err
	}
	// Try to run the fiddle on an open pod. If all pods are busy then
	// wait a bit and try again.
	for tries := 0; tries < numRetries; tries++ {
		if ctx.Err() != nil {
			return nil, skerr.Wrap(ctx.Err())
		}
		pods := r.randPods()
		for _, p := range pods {
			rootURL := r.podURL(p.IP)
			sklog.Infof("%q Trying: %q (%s)", req.Hash, rootURL, p.Name)
			// Run the fiddle in the open pod.
			ret, podConsumed, err := r.singleRun(ctx, rootURL+"/run", bytes.NewReader(b))
			if podConsumed {
				r.deleteUsedPod(ctx, p)
			}
			if err == alreadyRunningFiddleErr || err == failedToSendErr {
				sklog.Warningf("%q Couldn't run on pod %s: %s", req.Hash, p.Name, err)
				if ctx.Err() != nil {
					return nil, skerr.Wrap(ctx.Err())
				}
				continue
			}
			return ret, skerr.Wrapf(err, "Problem running fiddle %s", req.Hash)
		}
		if tries < numRetries-1 {
			// Let the pods run and see if any new ones open up.
			timer := time.NewTimer(r.retryBaseDelay * (1 << uint64(tries)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, skerr.Wrap(ctx.Err())
			case <-timer.C:
			}
		}
	}
	runExhaustion.Inc(1)
	return nil, skerr.Fmt("%q Failed to find an available server to run the fiddle.", req.Hash)
}

// deleteUsedPod removes pod from the local Ready list immediately and deletes
// it asynchronously in Kubernetes so the ReplicaSet creates a fresh pod without
// triggering kubelet CrashLoopBackOff on single-request container exit.
func (r *Runner) deleteUsedPod(ctx context.Context, pod fiddlerPod) {
	r.mutex.Lock()
	for i, p := range r.fiddlerPods {
		if p.Name == pod.Name {
			r.fiddlerPods = slices.Delete(r.fiddlerPods, i, i+1)
			break
		}
	}
	if _, exists := r.deletedPods[pod.Name]; exists {
		r.mutex.Unlock()
		return
	}
	r.deletedPods[pod.Name] = &podDeleteState{attempts: 1, inFlight: true}
	r.mutex.Unlock()

	r.startPodDelete(ctx, pod.Name)
}

func (r *Runner) startPodDelete(ctx context.Context, name string) {
	deleteCtx := context.WithoutCancel(ctx)
	r.deleteWG.Add(1)
	go func() {
		defer r.deleteWG.Done()
		callCtx, cancel := context.WithTimeout(deleteCtx, podDeleteTimeout)
		defer cancel()
		err := r.k8sClient.DeletePod(callCtx, r.k8sNamespace, name, metav1.DeleteOptions{})
		succeeded := err == nil || apierrors.IsNotFound(err)
		if !succeeded {
			sklog.Warningf("Failed to delete used fiddler pod %q: %s", name, err)
		}
		r.mutex.Lock()
		if state, ok := r.deletedPods[name]; ok {
			state.inFlight = false
			if succeeded {
				state.succeeded = true
			} else if state.attempts >= maxDeleteAttempts {
				delete(r.deletedPods, name)
			}
		}
		r.mutex.Unlock()
	}()
}

func (r *Runner) pods() []fiddlerPod {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return append([]fiddlerPod(nil), r.fiddlerPods...)
}

// randPods returns up to maxPodsPerTry distinct random Ready pods without replacement.
//
// Only return a subset, not the full list, as this may lead to a thundering
// herd problem. I.e. A large number of incoming requests will hit the backends
// and cause requests to fail, so requests have to look further down the list
// of pods, increasing traffic further.
func (r *Runner) randPods() []fiddlerPod {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	n := len(r.fiddlerPods)
	if n == 0 {
		return nil
	}
	pods := append([]fiddlerPod(nil), r.fiddlerPods...)
	count := min(maxPodsPerTry, n)
	for i := 0; i < count; i++ {
		j := i + r.rand.Intn(n-i)
		pods[i], pods[j] = pods[j], pods[i]
	}
	return pods[:count]
}

func singlePodVersion(client *http.Client, address string) (string, types.State, bool) {
	rootURL := fmt.Sprintf("http://%s:%s", address, fiddlerPort)
	req, err := http.NewRequest("GET", rootURL, nil)
	if err != nil {
		sklog.Infof("Failed to create request for fiddler status: %s", err)
		return "", types.ERROR, false
	}
	// Pods come and go, so don't keep the connection alive.
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		sklog.Infof("Failed to request fiddler status: %s", err)
		return "", types.ERROR, false
	}
	defer util.Close(resp.Body)
	var fiddlerResp types.FiddlerMainResponse
	if err := json.NewDecoder(resp.Body).Decode(&fiddlerResp); err != nil {
		sklog.Warningf("Failed to read status body: %s", err)
		return "", types.ERROR, false
	}
	if fiddlerResp.State == types.IDLE {
		return fiddlerResp.Version, fiddlerResp.State, true
	}
	return "", fiddlerResp.State, false
}

func (r *Runner) metricsSingleStep() {
	idleCount := 0
	// What versions of skia are all the fiddlers running.
	versions := map[string]int{}
	pods := r.pods()
	fastClient := httputils.NewFastTimeoutClient()
	for _, st := range types.AllStates {
		metrics2.GetCounter("fiddler_pod_state", map[string]string{"state": string(st)}).Reset()
	}
	for _, p := range pods {
		if ver, st, ok := singlePodVersion(fastClient, p.IP); ok {
			idleCount += 1
			versions[ver] += 1
			metrics2.GetCounter("fiddler_pod_state", map[string]string{"state": string(st)}).Inc(1)
		} else {
			metrics2.GetCounter("fiddler_pod_state", map[string]string{"state": string(st)}).Inc(1)
		}
	}
	// Report the version that appears the most. Usually there will only be one
	// hash, but we might run this in the middle of a fiddler rollout.
	max := 0
	r.mutex.Lock()
	defer r.mutex.Unlock()
	for k, v := range versions {
		if v > max {
			max = v
			r.skiaGitHash = k
		}
	}
	podsIdle.Update(int64(idleCount))
	podsTotal.Update(int64(len(pods)))
}

// Metrics captures metrics on the state of all the fiddler pods.
func (r *Runner) Metrics() {
	metricsLiveness := metrics2.NewLiveness("metrics")
	r.metricsSingleStep()
	for range time.Tick(30 * time.Second) {
		r.metricsSingleStep()
		metricsLiveness.Reset()
	}
}

func (r *Runner) Version() string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.skiaGitHash
}

type contextKeyType string

const localRunKey contextKeyType = "overwriteLocalRunURL"

func withLocalRunURL(ctx context.Context, localURL string) context.Context {
	return context.WithValue(ctx, localRunKey, localURL)
}

func getLocalURL(ctx context.Context) string {
	if u := ctx.Value(localRunKey); u != nil {
		switch v := u.(type) {
		case string:
			return v
		default:
			panic(fmt.Sprintf("Unknown value for localRunKey: %v", v))
		}
	}
	return defaultLocalRunURL
}
