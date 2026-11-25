// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientauthenticationv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"

	"go.skia.org/infra/go/common"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/gitiles"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/k8s"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	livenessMetric       = "k8s_deployer"
	gitstoreSubscriberID = "k8s-deployer"

	// inClusterCAPath is the cluster CA certificate mounted into every pod
	// which has automountServiceAccountToken enabled.
	inClusterCAPath = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

	// cloudPlatformScope is the OAuth2 scope used to authenticate to the GKE
	// control plane with Google credentials.
	cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

	// printExecCredentialFlag invokes k8s-deployer as a Kubernetes client-go
	// exec credential plugin.
	printExecCredentialFlag = "--print_exec_credential"

	// execCredentialExpiryMargin is subtracted from a token's expiry in
	// ExecCredential.status.expirationTimestamp so client-go refreshes before
	// the token expires on the server. Must be smaller than the GCE/GKE
	// metadata server's ~4-5m cache refresh threshold so a refresh returns a
	// rotated token.
	execCredentialExpiryMargin = 2 * time.Minute
)

var (
	errorLogRegex      = regexp.MustCompile(`Warning:.*`)
	errorIgnoreRegexes = []*regexp.Regexp{
		regexp.MustCompile(`Warning: resource namespaces/gmp-public is missing the kubectl.kubernetes.io/last-applied-configuration annotation which is required by kubectl apply.`),
		regexp.MustCompile(`Warning: resource namespaces/gmp-system is missing the kubectl.kubernetes.io/last-applied-configuration annotation which is required by kubectl apply.`),
	}

	// Default kubectl apply --prune allowlist, excluding core/v1/Endpoints
	// which is deprecated in Kubernetes v1.33+ and triggers API server warnings.
	pruneAllowlist = []string{
		"core/v1/ConfigMap",
		"core/v1/Namespace",
		"core/v1/PersistentVolumeClaim",
		"core/v1/PersistentVolume",
		"core/v1/Pod",
		"core/v1/ReplicationController",
		"core/v1/Secret",
		"core/v1/Service",
		"batch/v1/Job",
		"batch/v1/CronJob",
		"networking.k8s.io/v1/Ingress",
		"apps/v1/DaemonSet",
		"apps/v1/Deployment",
		"apps/v1/ReplicaSet",
		"apps/v1/StatefulSet",
	}
)

func main() {
	// Fast-exit before common.InitWithMust when invoked by kubectl as an exec
	// credential plugin so stdout contains only the ExecCredential JSON and no
	// Prometheus server is started.
	if len(os.Args) == 2 && (os.Args[1] == printExecCredentialFlag || os.Args[1] == "-print_exec_credential") {
		if err := runPrintExecCredential(context.Background(), os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to obtain exec credential: %s\n", err)
			os.Exit(1)
		}
		return
	}

	autoDeleteCrashingStatefulSetPods := flag.Bool("auto_delete_crashing_statefulset_pods", false, "If set, delete out-of-date and crashing StatefulSet pods after applying changes.")
	configRepo := flag.String("config_repo", "https://skia.googlesource.com/k8s-config.git", "Repo containing Kubernetes configurations.")
	configSubdir := flag.String("config_subdir", "", "Subdirectory within the config repo to apply to this cluster.")
	configFiles := common.NewMultiStringFlag("config_file", nil, "Individual config files to apply. Supports regex. Incompatible with --prune.")
	interval := flag.Duration("interval", 10*time.Minute, "How often to re-apply configurations to the cluster")
	port := flag.String("port", ":8000", "HTTP service port for the web server (e.g., ':8000')")
	promPort := flag.String("prom_port", ":20000", "Metrics service address (e.g., ':20000')")
	prune := flag.Bool("prune", false, "Whether to run 'kubectl apply' with '--prune'")
	kubectl := flag.String("kubectl", "kubectl", "Path to the kubectl executable.")
	k8sServer := flag.String("k8s_server", "", "Address of the Kubernetes server.")
	googleAuth := flag.Bool("google_auth", false, "If set, authenticate kubectl to the cluster using the pod's Google credentials (e.g. Workload Identity) via a generated kubeconfig, instead of relying on the kubectl wrapper to obtain credentials. Requires --k8s_server.")
	printExecCredential := flag.Bool("print_exec_credential", false, "If set as the sole argument, print a Kubernetes ExecCredential JSON object for the pod's Google credentials to stdout and exit.")

	common.InitWithMust(
		"k8s_deployer",
		common.PrometheusOpt(promPort),
	)
	defer sklog.Flush()

	if *printExecCredential {
		sklog.Fatal("--print_exec_credential must be passed as the sole argument.")
	}
	if *configRepo == "" {
		sklog.Fatal("config_repo is required.")
	}
	if *configSubdir == "" {
		// Note: this wouldn't be required if we had separate config repos per
		// cluster.
		sklog.Fatal("config_subdir is required.")
	}
	var configFileRegexes []*regexp.Regexp
	if len(*configFiles) > 0 {
		if *prune {
			sklog.Fatal("--config_file is incompatible with --prune.")
		}
		for _, expr := range *configFiles {
			re, err := regexp.Compile(expr)
			if err != nil {
				sklog.Fatal(err)
			}
			configFileRegexes = append(configFileRegexes, re)
		}
	}

	ctx := context.Background()

	var kubeconfigExecPath string
	if *googleAuth {
		if *k8sServer == "" {
			sklog.Fatal("--google_auth requires --k8s_server.")
		}
		if _, err := google.DefaultTokenSource(ctx, cloudPlatformScope); err != nil {
			sklog.Fatalf("Failed to create Google token source: %s", err)
		}
		var err error
		kubeconfigExecPath, err = os.Executable()
		if err != nil {
			sklog.Fatalf("Failed to determine executable path: %s", err)
		}
	}

	// Gitiles repo.
	repo, err := gitiles.NewRepo(ctx, *configRepo)
	if err != nil {
		sklog.Fatal(err)
	}

	// Kubernetes API client.
	var client k8s.Client
	if *autoDeleteCrashingStatefulSetPods {
		client, err = k8s.NewInClusterClient(ctx)
		if err != nil {
			sklog.Fatalf("Failed to get in-cluster client: %s", err)
		}
	}

	// Apply configurations in a loop.  Note that we could respond directly to
	// commits in the repo via GitStore and PubSub, but that would require
	// access to BigTable, and with a relatively small interval we won't notice
	// too much of a delay.
	liveness := metrics2.NewLiveness(livenessMetric)
	go util.RepeatCtx(ctx, *interval, func(ctx context.Context) {
		applyErr := applyConfigs(ctx, repo, *kubectl, *k8sServer, kubeconfigExecPath, *configSubdir, configFileRegexes, *prune, client)
		if applyErr != nil {
			sklog.Errorf("Failed to apply configs to cluster: %s", applyErr)
		}

		// Delete any outdated and crash-looping StatefulSet pods.  These do not
		// get updated via "kubectl apply" and must be deleted explicitly in
		// order to be updated.
		var deleteErr error
		if *autoDeleteCrashingStatefulSetPods {
			deleteErr = deleteCrashingStatefulSetPods(ctx, client)
			if deleteErr != nil {
				sklog.Errorf("Failed to delete crashing StatefulSet pods: %s", deleteErr)
			}
		}
		if applyErr == nil && deleteErr == nil {
			liveness.Reset()
		}
	})

	// Run health check server.
	httputils.RunHealthCheckServer(*port)
}

func applyConfigs(ctx context.Context, repo *gitiles.Repo, kubectl, k8sServer, kubeconfigExecPath, configSubdir string, configFileRegexes []*regexp.Regexp, prune bool, client k8s.Client) error {
	// Download the configs from Gitiles instead of maintaining a local Git
	// checkout, to avoid dealing with Git, persistent checkouts, etc.

	// Obtain the current set of configurations for the cluster.
	head, err := repo.Details(ctx, "main")
	if err != nil {
		return skerr.Wrapf(err, "failed to get most recent commit")
	}
	files, err := repo.ListFilesRecursiveAtRef(ctx, configSubdir, head.Hash)
	if err != nil {
		return skerr.Wrapf(err, "failed to list configs")
	}

	// Read the config contents in the given directory.
	eg := util.NewNamedErrGroup()
	contents := make(map[string][]byte, len(files))
	contentsMtx := sync.Mutex{}
	sklog.Infof("Downloading config files at %s", head.Hash)
	for _, file := range files {
		file := file // https://golang.org/doc/faq#closures_and_goroutines

		// Ensure that the file matches any provided regular expressions.
		if len(configFileRegexes) > 0 {
			match := false
			for _, re := range configFileRegexes {
				if re.MatchString(file) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}

		// Download the file contents.
		eg.Go(file, func() error {
			fullPath := path.Join(configSubdir, file)
			sklog.Infof("  %s", fullPath)
			fileContents, err := repo.ReadFileAtRef(ctx, fullPath, head.Hash)
			if err != nil {
				return skerr.Wrapf(err, "failed to retrieve contents of %s", fullPath)
			}
			contentsMtx.Lock()
			defer contentsMtx.Unlock()
			contents[file] = fileContents
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return skerr.Wrapf(err, "failed to download configs")
	}

	// Write the config contents to a temporary dir.
	tmp, err := os.MkdirTemp("", "")
	if err != nil {
		return skerr.Wrapf(err, "failed to create temp dir")
	}
	defer util.RemoveAll(tmp)

	for path, fileContents := range contents {
		fullPath := filepath.Join(tmp, path)
		dir := filepath.Dir(fullPath)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := os.MkdirAll(dir, os.ModePerm); err != nil {
				return skerr.Wrapf(err, "failed to create %s", dir)
			}
		}
		if err := os.WriteFile(fullPath, fileContents, os.ModePerm); err != nil {
			return skerr.Wrapf(err, "failed to create %s", fullPath)
		}
	}

	// Apply the configs to the cluster.
	// Note: this is a very naive approach.  We rely on the Kubernetes server to
	// determine when changes actually need to be made.  We could instead use
	// the REST API to load the full set of configuration which is actually
	// running on the server, diff that against the checked-in config files,
	// and then explicitly make only the changes we want to make.  That would be
	// a much more complicated and error-prone approach, but it would allow us
	// to partially apply configurations in the case of a failure and to alert
	// on specific components which fail to apply for whatever reason.
	cmd := []string{kubectl}
	if kubeconfigExecPath != "" {
		// Write the kubeconfig outside of the config dir, so that it is not
		// applied to the cluster along with the configs.
		kubeconfigDir, err := os.MkdirTemp("", "kubeconfig")
		if err != nil {
			return skerr.Wrapf(err, "failed to create kubeconfig dir")
		}
		defer util.RemoveAll(kubeconfigDir)
		kubeconfigPath, err := writeKubeconfig(kubeconfigDir, k8sServer, inClusterCAPath, kubeconfigExecPath)
		if err != nil {
			return skerr.Wrapf(err, "failed to write kubeconfig")
		}
		cmd = append(cmd, "--kubeconfig", kubeconfigPath)
	}
	cmd = append(cmd, "apply")
	if k8sServer != "" {
		cmd = append(cmd, "--server", k8sServer)
	}
	if prune {
		cmd = append(cmd, "--prune", "--all")
		for _, gvk := range pruneAllowlist {
			cmd = append(cmd, "--prune-allowlist="+gvk)
		}
	}
	cmd = append(cmd, "-f", ".")
	output, err := exec.RunCwd(ctx, tmp, cmd...)
	if err != nil {
		return skerr.Wrapf(err, "failed to apply configs: %s", output)
	}
	sklog.Info("Output from kubectl")
	for _, line := range strings.Split(output, "\n") {
		if isError(line) {
			sklog.Error(line)
		} else {
			sklog.Info(line)
		}
	}
	return nil
}

// writeKubeconfig writes a kubeconfig file to dir which authenticates to the
// given Kubernetes server via a client-go exec credential plugin invoking
// execPath with --print_exec_credential. This allows kubectl to refresh the
// pod's Google OAuth2 access token mid-command without gcloud or
// gke-gcloud-auth-plugin. Returns the path to the kubeconfig file.
func writeKubeconfig(dir, server, caPath, execPath string) (string, error) {
	if execPath == "" {
		return "", skerr.Fmt("execPath is required")
	}
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %q
    certificate-authority: %q
users:
- name: k8s-deployer
  user:
    exec:
      apiVersion: %s
      command: %q
      args:
      - %q
      interactiveMode: Never
contexts:
- name: default
  context:
    cluster: cluster
    user: k8s-deployer
current-context: default
`, server, caPath, clientauthenticationv1.SchemeGroupVersion.String(), execPath, printExecCredentialFlag)
	kubeconfigPath := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte(kubeconfig), 0600); err != nil {
		return "", skerr.Wrapf(err, "failed to write %s", kubeconfigPath)
	}
	return kubeconfigPath, nil
}

func runPrintExecCredential(ctx context.Context, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ts, err := google.DefaultTokenSource(ctx, cloudPlatformScope)
	if err != nil {
		return skerr.Wrapf(err, "failed to create Google token source")
	}
	return writeExecCredential(w, ts, time.Now)
}

func writeExecCredential(w io.Writer, ts oauth2.TokenSource, now func() time.Time) error {
	tok, err := ts.Token()
	if err != nil {
		return skerr.Wrapf(err, "failed to obtain access token")
	}
	if tok.AccessToken == "" {
		return skerr.Fmt("obtained an empty access token")
	}
	cred := clientauthenticationv1.ExecCredential{
		TypeMeta: metav1.TypeMeta{
			APIVersion: clientauthenticationv1.SchemeGroupVersion.String(),
			Kind:       "ExecCredential",
		},
		Status: &clientauthenticationv1.ExecCredentialStatus{
			Token: tok.AccessToken,
		},
	}
	if !tok.Expiry.IsZero() {
		exp := execCredentialExpiration(tok.Expiry, now())
		t := metav1.NewTime(exp.UTC())
		cred.Status.ExpirationTimestamp = &t
	}
	if err := json.NewEncoder(w).Encode(cred); err != nil {
		return skerr.Wrapf(err, "failed to encode ExecCredential")
	}
	return nil
}

// execCredentialExpiration returns the expirationTimestamp to report to
// client-go for a token expiring at tokenExpiry. When remaining lifetime is
// short, it clamps to half the remaining lifetime so client-go still refreshes
// early without re-executing the plugin on every request.
func execCredentialExpiration(tokenExpiry, now time.Time) time.Time {
	remaining := tokenExpiry.Sub(now)
	if remaining <= 0 {
		return tokenExpiry
	}
	exp := tokenExpiry.Add(-execCredentialExpiryMargin)
	halfway := now.Add(remaining / 2)
	if exp.Before(halfway) {
		return halfway
	}
	return exp
}

func isError(logLine string) bool {
	if !errorLogRegex.MatchString(logLine) {
		return false
	}
	for _, re := range errorIgnoreRegexes {
		if re.MatchString(logLine) {
			return false
		}
	}
	return true
}

// deleteCrashingStatefulSetPods finds all pods which are crash-looping and are
// owned by a StatefulSet which is outdated and deletes them.  This should
// prevent needing to manually run "kubectl delete pod" when a fix has landed
// for a StatefulSet but the new pod hasn't started because the old pod is
// crash-looping.
func deleteCrashingStatefulSetPods(ctx context.Context, client k8s.Client) error {
	namespaces, err := client.ListNamespaces(ctx, metav1.ListOptions{})
	if err != nil {
		return skerr.Wrapf(err, "failed to retrieve namespaces")
	}
	for _, namespace := range namespaces {
		pods, err := client.ListPods(ctx, namespace.Name, metav1.ListOptions{})
		if err != nil {
			return skerr.Wrapf(err, "failed to retrieve pods in namespace %q", namespace.Name)
		}
		for _, pod := range pods {
			// Find the StatefulSet that owns this pod, if any.
			statefulSetName := ""
			for _, ownerRef := range pod.ObjectMeta.OwnerReferences {
				if ownerRef.Kind == "StatefulSet" {
					statefulSetName = ownerRef.Name
					break
				}
			}
			if statefulSetName == "" {
				continue
			}

			// Is any container in the pod crashing?
			isCrashing := false
			for _, containerStatus := range pod.Status.ContainerStatuses {
				if containerStatus.State.Waiting != nil && containerStatus.State.Waiting.Reason == "CrashLoopBackOff" {
					isCrashing = true
				}
			}
			if !isCrashing {
				continue
			}

			// Does the StatefulSet have a pending update?
			statefulSet, err := client.GetStatefulSet(ctx, namespace.Name, statefulSetName, metav1.GetOptions{})
			if err != nil {
				return skerr.Wrapf(err, "failed to retrieve statefulset %q in namespace %q", statefulSetName, namespace.Name)
			}
			if statefulSet.Status.CurrentRevision != statefulSet.Status.UpdateRevision {
				// Delete the pod.
				sklog.Infof("Deleting crash-looping and outdated pod %q in namespace %q", pod.Name, namespace.Name)
				if err := client.DeletePod(ctx, namespace.Name, pod.Name, metav1.DeleteOptions{}); err != nil {
					return skerr.Wrapf(err, "failed to delete pod %q in namespace %q", pod.Name, namespace.Name)
				}
			}
		}
	}
	return nil
}
