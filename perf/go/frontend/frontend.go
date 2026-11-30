// Copyright 2014 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

// Package frontend contains the Go code that servers the Perf web UI.
package frontend

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/unrolled/secure"
	"go.opencensus.io/trace"
	"go.skia.org/infra/go/alogin"
	"go.skia.org/infra/go/alogin/proxylogin"
	"go.skia.org/infra/go/baseapp"
	infraCache "go.skia.org/infra/go/cache"
	"go.skia.org/infra/go/calc"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/paramtools"
	"go.skia.org/infra/go/roles"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/sklog/sklogimpl"
	"go.skia.org/infra/go/sql/pool"
	"go.skia.org/infra/perf/go/alerts"
	"go.skia.org/infra/perf/go/anomalies"
	anomalies_impl "go.skia.org/infra/perf/go/anomalies/impl"
	"go.skia.org/infra/perf/go/anomalygroup"
	"go.skia.org/infra/perf/go/builders"
	"go.skia.org/infra/perf/go/chromeperf"
	"go.skia.org/infra/perf/go/config"
	"go.skia.org/infra/perf/go/config/validate"
	"go.skia.org/infra/perf/go/culprit"
	"go.skia.org/infra/perf/go/dataframe"
	"go.skia.org/infra/perf/go/dfbuilder"
	"go.skia.org/infra/perf/go/dryrun"
	"go.skia.org/infra/perf/go/favorites"
	"go.skia.org/infra/perf/go/frontend/api"
	perfgit "go.skia.org/infra/perf/go/git"
	"go.skia.org/infra/perf/go/git/formatter"

	"go.skia.org/infra/perf/go/graphsshortcut"
	"go.skia.org/infra/perf/go/issuetracker"
	"go.skia.org/infra/perf/go/notify"
	"go.skia.org/infra/perf/go/notifytypes"
	"go.skia.org/infra/perf/go/playground/anomaly"
	"go.skia.org/infra/perf/go/progress"
	"go.skia.org/infra/perf/go/psrefresh"
	"go.skia.org/infra/perf/go/regression"
	"go.skia.org/infra/perf/go/regression/continuous"
	"go.skia.org/infra/perf/go/regression/refiner"
	"go.skia.org/infra/perf/go/regrshortcut"
	"go.skia.org/infra/perf/go/shortcut"
	"go.skia.org/infra/perf/go/sql/expectedschema"
	"go.skia.org/infra/perf/go/subscription"
	"go.skia.org/infra/perf/go/trace_visibility/sqlconfigstore"
	"go.skia.org/infra/perf/go/tracecache"
	"go.skia.org/infra/perf/go/tracestore"
	"go.skia.org/infra/perf/go/tracing"
	"go.skia.org/infra/perf/go/types"
	"go.skia.org/infra/perf/go/urlprovider"
	"go.skia.org/infra/perf/go/userissue"
	"go.skia.org/infra/pinpoint/go/pinpoint"
	pp_service "go.skia.org/infra/pinpoint/go/service"
)

const (
	// regressionCountDuration is how far back we look for regression in the /_/reg/count endpoint.
	regressionCountDuration = -14 * 24 * time.Hour

	// paramsetRefresherPeriod is how often we refresh our canonical paramset from the OPS's
	// stored in the last two tiles.
	paramsetRefresherPeriod = 1 * time.Hour

	// startClusterDelay is the time we wait between starting each clusterer, to avoid hammering
	// the trace store all at once.
	startClusterDelay = 2 * time.Second

	// longRunningRequestTimeout is a limit on long running processes.
	longRunningRequestTimeout = 20 * time.Minute

	// How often to update the git repo from origin.
	gitRepoUpdatePeriod = time.Minute

	// defaultDatabaseTimeout is the context timeout used when the frontend is
	// making a request that involves the database. For more complex requests
	// use config.QueryMaxRuntime.
	defaultDatabaseTimeout = time.Minute

	// livenessTimeout is the context timeout used when checking the health
	// status of the frontend to cockroachDB. If the health check fails,
	// then the pod will restart. Queries to the CDB regressions table takes
	// < 1 second.
	livenessTimeout = 10 * time.Second
)

var (
	// googleAnalyticsSnippet is rendered into page html templates for configs
	// that specfy a value for [config.Config.GoogleAnalyticsMeasurementID], aka
	// 'ga_measurement_id' in the config's json file.
	//go:embed googleanalytics.html
	googleAnalyticsSnippet string

	// cookieConsentSnippet adds a cookie consent banner that gets rendered into
	// the perf-scaffold-sk element's footer if it is present, or at the bottom
	// of the body element otherwise.
	//go:embed cookieconsent.html
	cookieConsentSnippet string

	// resourceHintsSnippet is rendered into the <head> of every page. It
	// preconnects to the third-party origins all pages depend on and references
	// the Google Fonts stylesheets directly from the HTML.
	//
	// The shared theme CSS (elements-sk and perf themes.scss) pulls those
	// stylesheets in via @import, which the browser can only discover after the
	// page CSS has been downloaded and parsed, serializing a render-blocking
	// chain of HTML -> page CSS -> fonts CSS -> font files. Referencing the same
	// URLs from the HTML lets the preload scanner fetch them in parallel with
	// the page CSS; the later @import is then served from cache.
	//go:embed resourcehints.html
	resourceHintsSnippet string

	serverStartupTime = time.Now().Unix()
)

// Frontend is the server for the Perf web UI.
type Frontend struct {
	perfGit perfgit.Git

	db pool.Pool

	templates *template.Template

	templatesMutex sync.RWMutex

	loadTemplatesOnce sync.Once

	anomalygroupStore anomalygroup.Store

	culpritStore culprit.Store

	regStore regression.Store

	regrShortcutStore regrshortcut.Store

	subStore subscription.Store

	favStore favorites.Store

	continuous []*continuous.Continuous

	// provides access to the ingested files.
	ingestedFS fs.FS

	alertStore alerts.Store

	shortcutStore shortcut.Store

	configProvider alerts.ConfigProvider

	graphsShortcutStore graphsshortcut.Store

	notifier notify.Notifier

	traceStore tracestore.TraceStore

	metadataStore tracestore.MetadataStore

	userIssueStore userissue.Store

	dryrunRequests *dryrun.Requests

	paramsetRefresher psrefresh.ParamSetRefresher

	dfBuilder dataframe.DataFrameBuilder

	traceCache *tracecache.TraceCache

	// distFileSystem is the ./dist directory of files produced by Bazel.
	distFileSystem http.FileSystem

	flags *config.FrontendFlags

	// progressTracker tracks long running web requests.
	progressTracker progress.Tracker

	loginProvider alogin.Login

	// The HOST parsed out of Config.URL.
	host string

	anomalyStore anomalies.Store

	chromeperfAnomalyStore anomalies.Store

	pinpoint *pinpoint.Client

	alertGroupClient chromeperf.AlertGroupApiClient

	anomalyApiClient chromeperf.AnomalyApiClient

	chromeperfClient chromeperf.ChromePerfClient

	urlProvider *urlprovider.URLProvider

	issuetracker issuetracker.IssueTracker

	appVersion string
	buildDate  string
	// schemaVersion is the currently running database schema version.
	schemaVersion            int32
	commitHashRangeFormatter types.CommitHashRangeFormatter

	// Channels used for the DevMode UI live-reload feature.
	uiLiveReloadTriggerChan chan string
	uiLiveReloadClients     map[chan string]bool
	uiLiveReloadClientsMu   sync.Mutex
}

// triggerReloadHandler is an endpoint used by the local development script (e.g., hot-reload.sh)
// to signal that a file has changed and the frontend needs to be refreshed.
func (f *Frontend) triggerReloadHandler(w http.ResponseWriter, r *http.Request) {
	reloadType := r.URL.Query().Get("type")
	if reloadType == "" {
		reloadType = "full"
	}
	select {
	case f.uiLiveReloadTriggerChan <- reloadType:
	default:
	}
	w.WriteHeader(http.StatusOK)
}

// liveReloadHandler is a Server-Sent Events (SSE) endpoint that the browser connects to
// when running in DevMode. It keeps a persistent connection open and listens for reload
// signals. When a signal is received, it pushes an event to the browser, prompting it
// to update the UI.
func (f *Frontend) liveReloadHandler(w http.ResponseWriter, r *http.Request) {
	// Set headers for SSE (Server-Sent Events) streaming.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Send initial response to establish the connection.
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	} else if fl, ok := w.(interface{ Flush() }); ok {
		fl.Flush()
	}

	sklog.Infof("Live reload handler connected")

	clientChan := make(chan string, 1)
	f.uiLiveReloadClientsMu.Lock()
	f.uiLiveReloadClients[clientChan] = true
	f.uiLiveReloadClientsMu.Unlock()

	defer func() {
		f.uiLiveReloadClientsMu.Lock()
		delete(f.uiLiveReloadClients, clientChan)
		f.uiLiveReloadClientsMu.Unlock()
	}()

	for {
		select {
		case reloadType := <-clientChan:
			// Reload event sent to the browser.
			if _, err := fmt.Fprintf(w, "data: %s\n\n", reloadType); err != nil {
				sklog.Errorf("Failed to send live reload event: %s", err)
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			} else if fl, ok := w.(interface{ Flush() }); ok {
				fl.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}

// Accumulates updates to be sent to clients by liveReloadHandler to prevent too
// many reloads. Note that this introduces a small delay in the loop - feel free
// to reduce if the rest of the loop is fast enough.
func (f *Frontend) uiLiveReloadDebouncer() {
	var pendingType string
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}

	for {
		select {
		case t := <-f.uiLiveReloadTriggerChan:
			if pendingType == "" || t == "full" {
				pendingType = t
			}
			timer.Reset(100 * time.Millisecond)

		case <-timer.C:
			if pendingType != "" {
				f.uiLiveReloadClientsMu.Lock()
				for clientChan := range f.uiLiveReloadClients {
					select {
					case clientChan <- pendingType:
						sklog.Infof("Sending %s reload trigger to a client", pendingType)
					default:
						sklog.Infof("Dropped %s reload trigger", pendingType)
					}
				}
				f.uiLiveReloadClientsMu.Unlock()
				pendingType = ""
			}
		}
	}
}

// New returns a new Frontend instance.
func New(flags *config.FrontendFlags) (*Frontend, error) {
	f := &Frontend{
		flags:                   flags,
		uiLiveReloadTriggerChan: make(chan string, 50),
		uiLiveReloadClients:     make(map[chan string]bool),
	}
	f.initialize()

	if flags.DevMode {
		go f.uiLiveReloadDebouncer()
	}

	return f, nil
}

func fileContentsFromFileSystem(fileSystem http.FileSystem, filename string) (string, error) {
	f, err := fileSystem.Open(filename)
	if err != nil {
		return "", skerr.Wrapf(err, "Failed to open %q", filename)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", skerr.Wrapf(err, "Failed to read %q", filename)
	}
	if err := f.Close(); err != nil {
		return "", skerr.Wrapf(err, "Failed to close %q", filename)
	}
	return string(b), nil
}

var templateFilenames = []string{
	"newindex.html",
	"multiexplore.html",
	"multiexplore-v2.html",
	"clusters2.html",
	"playground.html",
	"triage.html",
	"alerts.html",
	"help.html",
	"dryrunalert.html",
	"favorites.html",
	"extralinks.html",
	"revisions.html",
	"regressions.html",
	"report.html",
}

func (f *Frontend) loadTemplatesImpl() error {
	templates := template.New("")
	for _, filename := range templateFilenames {
		contents, err := fileContentsFromFileSystem(f.distFileSystem, filename)
		if err != nil {
			if f.flags.DevMode {
				return fmt.Errorf("Fail in fileContentsFromFileSystem: %w", err)
			}
			sklog.Fatalf("Fail in fileContentsFromFileSystem: %v", err)
		}
		templates = templates.New(filename).Delims("{%", "%}").Option("missingkey=error")
		_, err = templates.Parse(contents)
		if err != nil {
			if f.flags.DevMode {
				return fmt.Errorf("Fail in Parse: %w", err)
			}
			sklog.Fatalf("Fail in Parse: %v", err)
		}
	}
	for name, snippet := range map[string]string{"googleanalytics": googleAnalyticsSnippet, "cookieconsent": cookieConsentSnippet, "resourcehints": resourceHintsSnippet} {
		templates = templates.New(name).Delims("{%", "%}").Option("missingkey=error")
		_, err := templates.Parse(snippet)
		if err != nil {
			if f.flags.DevMode {
				return fmt.Errorf("Fail in Parse: %w", err)
			}
			sklog.Fatalf("Fail in Parse: %v", err)
		}
	}

	f.templatesMutex.Lock()
	defer f.templatesMutex.Unlock()
	f.templates = templates
	return nil
}

func (f *Frontend) loadTemplates() error {
	if f.flags.DevMode {
		return f.loadTemplatesImpl()
	}
	var err error
	f.loadTemplatesOnce.Do(func() {
		err = f.loadTemplatesImpl()
	})
	return err
}

// SkPerfConfig is the configuration data that will appear
// in Javascript under the window.perf variable.
type SkPerfConfig struct {
	InstanceUrl                    string             `json:"instance_url"`                                 // The root host url of the running instance.
	InstanceName                   string             `json:"instance_name"`                                // The name of the instance.
	HeaderImageURL                 string             `json:"header_image_url"`                             // The URL of the image to display in the header.
	Radius                         int                `json:"radius"`                                       // The number of commits when doing clustering.
	KeyOrder                       []string           `json:"key_order"`                                    // The order of the keys to appear first in query-sk elements.
	NumShift                       int                `json:"num_shift"`                                    // The number of commits the shift navigation buttons should jump.
	Interesting                    float32            `json:"interesting"`                                  // The threshold for a cluster to be interesting.
	StepUpOnly                     bool               `json:"step_up_only"`                                 // If true then only regressions that are a step up are displayed.
	CommitRangeURL                 string             `json:"commit_range_url"`                             // A URI Template to be used for expanding details on a range of commits. See cluster-summary2-sk.
	Demo                           bool               `json:"demo"`                                         // True if this is a demo page, as opposed to being in production. Used to make puppeteer tests deterministic.
	DisplayGroupBy                 bool               `json:"display_group_by"`                             // True if the Group By section of Alert config should be displayed.
	HideListOfCommitsOnExplore     bool               `json:"hide_list_of_commits_on_explore"`              // True if the commit-detail-panel-sk element on the Explore details tab should be hidden.
	Notifications                  notifytypes.Type   `json:"notifications"`                                // The type of notifications that can be sent.
	FetchChromePerfAnomalies       bool               `json:"fetch_chrome_perf_anomalies"`                  // If true explore-sk will show the bisect button
	FetchAnomaliesFromSql          bool               `json:"fetch_anomalies_from_sql"`                     // If true new anomalies API will be used.
	BothAnomalySources             bool               `json:"both_anomaly_sources,omitempty"`               // If true, both anomaly sources are configured and available to be toggled.
	FeedbackURL                    string             `json:"feedback_url"`                                 // The URL for the Provide Feedback link
	ChatURL                        string             `json:"chat_url"`                                     // The URL for the Ask the Team link
	HelpURLOverride                string             `json:"help_url_override"`                            // If specified, this URL will override the help link
	TraceFormat                    config.TraceFormat `json:"trace_format"`                                 // Trace formatter to use
	NeedAlertAction                bool               `json:"need_alert_action"`                            // Action to take for the alert.
	BugHostURL                     string             `json:"bug_host_url"`                                 // The URL for the bug host for the instance.
	GitRepoUrl                     string             `json:"git_repo_url"`                                 // The URL for the associated git repo.
	KeysForCommitRange             []string           `json:"keys_for_commit_range"`                        // The link keys for commit range url display of individual points.
	KeysForUsefulLinks             []string           `json:"keys_for_useful_links"`                        // The link keys for useful information of individual points i.e. build page, tracing.
	SkipCommitDetailDisplay        bool               `json:"skip_commit_detail_display"`                   // Do not display commit detail
	ImageTag                       string             `json:"image_tag"`                                    // The image tag that the running instance is built from, typically a git commit hash.
	RemoveDefaultStatValue         bool               `json:"remove_default_stat_value"`                    // experimental flag to remove the default stat=value on queries.
	EnableSkiaBridgeAggregation    bool               `json:"enable_skia_bridge_aggregation"`               // experimental flag to enable aggregation at skia_bridge.
	ShowJsonResourceDisplay        bool               `json:"show_json_file_display"`                       // Boolean to display json commit detail or not
	ShowTriageLink                 bool               `json:"show_triage_link"`                             // Boolean to display traige link on side panel or not
	ShowExploreLink                *bool              `json:"show_explore_link,omitempty"`                  // Boolean to display explore link or not
	ShowClusteringLink             *bool              `json:"show_clustering_link,omitempty"`               // Boolean to display clustering link or not
	ShowPlaygroundLink             *bool              `json:"show_playground_link,omitempty"`               // Boolean to display playground link or not
	ShowPinpointLink               *bool              `json:"show_pinpoint_link,omitempty"`                 // Boolean to display pinpoint link or not
	ShowBisectBtn                  bool               `json:"show_bisect_btn"`                              // Boolean to display bisect button or not
	ShowNewPinpointBackendCheckbox bool               `json:"show_new_pinpoint_backend_checkbox,omitempty"` // Boolean to show new pinpoint backend checkbox
	ShowHashRangesInTooltip        bool               `json:"show_hash_ranges_in_tooltip,omitempty"`        // Boolean to display hash ranges instead of commit positions in tooltip.
	AlwaysShowCommitInfo           bool               `json:"always_show_commit_info"`                      // Boolean to display commit author and hash.
	AppVersion                     string             `json:"app_version"`                                  // The git revision of the buildbot repo this instance was built from.
	BuildDate                      string             `json:"build_date,omitempty"`                         // The date the build was created.
	SchemaVersion                  int                `json:"schema_version,omitempty"`                     // The current SQL database schema version.
	EnableV2UI                     bool               `json:"enable_v2_ui"`                                 // True if V2 UI can be toggled.
	DefaultToExploreV2             bool               `json:"default_to_explore_v2,omitempty"`              // True if V2 is default for explore-multi and report-page.
	EnableOnlyRegressionsOption    bool               `json:"enable_only_regressions_option,omitempty"`
	EnableSplitAllOption           bool               `json:"enable_split_all_option,omitempty"`
	DevMode                        bool               `json:"dev_mode"`
	ExtraLinks                     *config.ExtraLinks `json:"extra_links"` // Extra links to be display on a dedicated page.
	DisableShortcutUpdate          bool               `json:"disable_shortcut_update,omitempty"`
	DefaultToManualPlotMode        bool               `json:"default_to_manual_plot_mode,omitempty"`
	SheriffConfigUrl               string             `json:"sheriff_config_url,omitempty"`
	TraceTransform                 bool               `json:"trace_transform,omitempty"` // True if custom trace transformations are enabled.
}

// getPageContext returns the value of `window.perf` serialized as JSON.
//
// These are values that the JS running in the browser needs to operate and
// should be present on every page. Returned as template.JS so that the template
// expansion correctly renders this as executable JS.
func (f *Frontend) getPageContext() (template.JS, error) {
	imageTag := os.Getenv("IMAGE_TAG")
	if f.flags.DevMode {
		imageTag = fmt.Sprintf("Dev Server: %s", time.Unix(serverStartupTime, 0).Format("06/01/02 3:04 PM MST"))
	}

	pc := SkPerfConfig{
		InstanceUrl:                    config.Config.URL,
		InstanceName:                   config.Config.InstanceName,
		HeaderImageURL:                 config.Config.HeaderImageURL,
		Radius:                         f.flags.Radius,
		KeyOrder:                       strings.Split(f.flags.KeyOrder, ","),
		NumShift:                       f.flags.NumShift,
		Interesting:                    float32(f.flags.Interesting),
		StepUpOnly:                     f.flags.StepUpOnly,
		CommitRangeURL:                 f.flags.CommitRangeURL,
		Demo:                           config.Config.Demo,
		DisplayGroupBy:                 f.flags.DisplayGroupBy,
		HideListOfCommitsOnExplore:     f.flags.HideListOfCommitsOnExplore,
		Notifications:                  config.Config.NotifyConfig.Notifications,
		FetchChromePerfAnomalies:       config.Config.FetchChromePerfAnomalies,
		FetchAnomaliesFromSql:          config.Config.FetchAnomaliesFromSql,
		BothAnomalySources:             config.Config.SwitchBetweenAnomalySources,
		FeedbackURL:                    config.Config.FeedbackURL,
		ChatURL:                        config.Config.ChatURL,
		HelpURLOverride:                config.Config.HelpURLOverride,
		TraceFormat:                    config.Config.TraceFormat,
		NeedAlertAction:                config.Config.NeedAlertAction,
		BugHostURL:                     config.Config.BugHostUrl,
		GitRepoUrl:                     config.Config.GitRepoConfig.URL,
		KeysForCommitRange:             config.Config.DataPointConfig.KeysForCommitRange,
		KeysForUsefulLinks:             config.Config.DataPointConfig.KeysForUsefulLinks,
		SkipCommitDetailDisplay:        config.Config.DataPointConfig.SkipCommitDetailDisplay,
		ImageTag:                       imageTag,
		RemoveDefaultStatValue:         config.Config.Experiments.RemoveDefaultStatValue,
		EnableSkiaBridgeAggregation:    config.Config.Experiments.EnableSkiaBridgeAggregation,
		ShowJsonResourceDisplay:        config.Config.DataPointConfig.ShowJsonResourceDisplay,
		AlwaysShowCommitInfo:           config.Config.DataPointConfig.AlwaysShowCommitInfo,
		ShowTriageLink:                 config.Config.ShowTriageLink,
		ShowExploreLink:                config.Config.ShowExploreLink,
		ShowClusteringLink:             config.Config.ShowClusteringLink,
		ShowPlaygroundLink:             config.Config.ShowPlaygroundLink,
		ShowPinpointLink:               config.Config.ShowPinpointLink,
		ShowBisectBtn:                  config.Config.ShowBisectBtn,
		ShowNewPinpointBackendCheckbox: config.Config.ShowNewPinpointBackendCheckbox,
		ShowHashRangesInTooltip:        config.Config.ShowHashRangesInTooltip,
		AppVersion:                     f.appVersion,
		BuildDate:                      f.buildDate,
		SchemaVersion:                  int(atomic.LoadInt32(&f.schemaVersion)),
		EnableV2UI:                     config.Config.EnableV2UI,
		DefaultToExploreV2:             config.Config.DefaultToExploreV2,
		EnableOnlyRegressionsOption:    config.Config.EnableOnlyRegressionsOption,
		EnableSplitAllOption:           config.Config.EnableSplitAllOption,
		DevMode:                        f.flags.DevMode,
		ExtraLinks:                     config.Config.ExtraLinks,
		DisableShortcutUpdate:          f.flags.DisableShortcutUpdate,
		DefaultToManualPlotMode:        config.Config.DefaultToManualPlotMode,
		TraceTransform:                 config.Config.Experiments.TraceTransform,
	}

	if config.Config.MaintenanceConfig.GitilesRepoUrl != "" && config.Config.MaintenanceConfig.SheriffConfigPath != "" {
		pc.SheriffConfigUrl = fmt.Sprintf("%s/+/{revision}/%s", config.Config.MaintenanceConfig.GitilesRepoUrl, config.Config.MaintenanceConfig.SheriffConfigPath)
	}

	var buff bytes.Buffer
	jsonEncoder := json.NewEncoder(&buff)
	jsonEncoder.SetIndent("", "  ")
	err := jsonEncoder.Encode(pc)
	if err != nil {
		sklog.Errorf("Failed to JSON encode window.perf context: %s", err)
	}

	return template.JS(buff.String()), nil
}

func (f *Frontend) templateHandler(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if err := f.loadTemplates(); err != nil {
			sklog.Errorf("Failed to load templates: %v", err)
			http.NotFound(w, r)
			return
		}
		context, err := f.getPageContext()
		if err != nil {
			sklog.Errorf("Failed to JSON encode window.perf context: %s", err)
		}
		f.templatesMutex.RLock()
		tmpl := f.templates
		f.templatesMutex.RUnlock()
		if tmpl == nil {
			http.NotFound(w, r)
			return
		}
		if err := tmpl.ExecuteTemplate(w, name, map[string]interface{}{
			"context":                      context,
			"GoogleAnalyticsMeasurementID": config.Config.GoogleAnalyticsMeasurementID,
			// Look in //machine/pages/BUILD.bazel for where the nonce templates are injected.
			"Nonce":        secure.CSPNonce(r.Context()),
			"InstanceName": config.Config.InstanceName,
		}); err != nil {
			sklog.Errorf("Failed to expand template: %v", err)
		}
	}
}

// newParamsetProvider returns a regression.ParamsetProvider which produces a paramset
// for the current tiles.
func newParamsetProvider(pf psrefresh.ParamSetRefresher) regression.ParamsetProvider {
	return func() paramtools.ReadOnlyParamSet {
		return pf.GetAll()
	}
}

func (f *Frontend) loadAppVersion() {
	// Read the application version file.
	if f.flags.VersionFile == "" {
		f.appVersion = fmt.Sprintf("dev-%s", time.Now().Format(time.RFC3339))
	} else {
		versionData, err := os.ReadFile(f.flags.VersionFile)
		if err != nil {
			sklog.Errorf("Failed to read version file at %s: %s", f.flags.VersionFile, err)
			f.appVersion = ""
		} else {
			f.appVersion = strings.TrimSpace(string(versionData))
		}
	}
	sklog.Infof("Application version: %s", f.appVersion)
}

func (f *Frontend) loadBuildDate() {
	// Read the build date file.
	if f.flags.BuildDateFile == "" {
		f.buildDate = "-"
	} else {
		dateData, err := os.ReadFile(f.flags.BuildDateFile)
		if err != nil {
			sklog.Errorf("Failed to read build date file at %s: %s", f.flags.BuildDateFile, err)
			f.buildDate = ""
		} else {
			f.buildDate = strings.TrimSpace(string(dateData))
		}
	}
	sklog.Infof("Build date: %s", f.buildDate)
}

// loadSchemaVersion queries the database to retrieve the currently applied SQL schema version.
func (f *Frontend) loadSchemaVersion(ctx context.Context) {
	if f.db == nil {
		return
	}
	ver, err := expectedschema.GetCurrentVersion(ctx, f.db)
	if err != nil {
		sklog.Errorf("Failed to load current schema version from DB: %s", err)
		atomic.StoreInt32(&f.schemaVersion, 0)
	} else {
		atomic.StoreInt32(&f.schemaVersion, int32(ver))
	}
	sklog.Infof("Currently running on schema version: %d", atomic.LoadInt32(&f.schemaVersion))
}

// initialize the application.
func (f *Frontend) initialize() {
	rand.Seed(time.Now().UnixNano())

	runtime.GOMAXPROCS(runtime.NumCPU())

	// Record UID and GID.
	sklog.Infof("Running as %d:%d", os.Getuid(), os.Getgid())

	ctx := context.Background()
	// Init metrics.
	metrics2.InitPrometheus(f.flags.PromPort)
	_ = metrics2.NewLiveness("uptime", nil)

	f.loadAppVersion()
	f.loadBuildDate()

	tags := map[string]string{
		"date": f.buildDate,
		"hash": f.appVersion,
	}
	metrics2.GetInt64Metric("build_info", tags).Update(1)

	// Add tracker for long running requests.
	var err error
	f.progressTracker, err = progress.NewTracker("/_/status/")
	if err != nil {
		sklog.Fatalf("Failed to initialize Tracker: %s", err)
	}
	f.progressTracker.Start(ctx)

	// Keep HTTP request metrics.
	severities := sklogimpl.AllSeverities()
	metricLookup := make([]metrics2.Counter, len(severities))
	for _, sev := range severities {
		metricLookup[sev] = metrics2.GetCounter("num_log_lines", map[string]string{"level": sev.String()})
	}
	metricsCallback := func(severity sklogimpl.Severity) {
		metricLookup[severity].Inc(1)
	}
	sklogimpl.SetMetricsCallback(metricsCallback)

	// Load the config file.
	if err := validate.LoadAndValidate(f.flags.ConfigFilename); err != nil {
		sklog.Fatalf("Fail in LoadAndValidate: %v", err)
	}
	if f.flags.ConnectionString != "" {
		config.Config.DataStoreConfig.ConnectionString = f.flags.ConnectionString
	}
	if f.flags.FeedbackURL != "" {
		config.Config.FeedbackURL = f.flags.FeedbackURL
	}
	cfg := config.Config

	if err := tracing.Init(f.flags.DevMode, cfg); err != nil {
		sklog.Fatalf("Failed to start tracing: %s", err)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		sklog.Fatalf("Fail in Parse: %v", err)
	}
	f.host = u.Host

	// Configure login.
	f.loginProvider, err = proxylogin.New(
		cfg.AuthConfig.HeaderName,
		cfg.AuthConfig.EmailRegex)
	if err != nil {
		sklog.Fatalf("Failed to initialize login: %s", err)
	}

	// Fix up resources dir values.
	if f.flags.ResourcesDir == "" {
		_, filename, _, _ := runtime.Caller(1)
		f.flags.ResourcesDir = filepath.Join(filepath.Dir(filename), "../../dist")
	}

	f.distFileSystem = http.Dir(f.flags.ResourcesDir)

	sklog.Info("About to init GCS.")
	f.ingestedFS, err = builders.NewIngestedFSFromConfig(ctx, config.Config)
	if err != nil {
		sklog.Fatalf("Failed to authenicate to storage provider: %s", err)
	}

	sklog.Info("About to parse templates.")
	if err := f.loadTemplates(); err != nil {
		sklog.Fatalf("Failed to load templates: %v", err)
	}

	sklog.Info("About to build trace store.")

	f.traceStore, err = builders.NewTraceStoreFromConfig(ctx, config.Config)
	if err != nil {
		sklog.Fatalf("Failed to build TraceStore: %s", err)
	}
	if !f.flags.DisableMetricsUpdate {
		go f.traceStore.StartBackgroundMetricsGathering()
	}

	f.metadataStore, err = builders.NewMetadataStoreFromConfig(ctx, config.Config)
	if err != nil {
		sklog.Fatalf("Failed to build MetadataStore: %s", err)
	}

	sklog.Info("About to build perfgit.")

	f.perfGit, err = builders.NewPerfGitFromConfig(ctx, f.flags.LocalToProd, config.Config)
	if err != nil {
		sklog.Fatalf("Failed to build perfgit.Git: %s", err)
	}

	f.db, err = builders.NewDBPoolFromConfig(ctx, config.Config, false)
	if err != nil {
		sklog.Fatalf("Failed to obtain database pool: %s", err)
	}

	f.loadSchemaVersion(ctx)

	// Start a background goroutine to periodically log if the database schema needs a migration.
	// This ensures container logs are informative and active while waiting in GKE/Kubernetes.
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				sklog.Infof("Context canceled, stopping schema readiness logging.")
				return
			case <-ticker.C:
				err := expectedschema.VerifySchemaVersion(ctx, f.db)
				if err == nil {
					sklog.Info("Database schema is fully up-to-date! Ready to serve traffic.")
					f.loadSchemaVersion(ctx)
					return
				}
				sklog.Infof("Database schema is not ready yet: %s. Waiting for migration job to complete...", err)
			}
		}
	}()

	// If running locally, lets force the service to use a local cache since
	// redis cannot be used outside GCP.
	if f.flags.DevMode && config.Config.QueryConfig.CacheConfig.Enabled {
		config.Config.QueryConfig.CacheConfig.Type = config.LocalCache
	}
	var infraCache infraCache.Cache
	if config.Config.QueryConfig.CacheConfig.Enabled {
		var err error
		infraCache, err = builders.GetCacheFromConfig(ctx, *config.Config)
		if err != nil {
			sklog.Fatalf("Error creating cache from the config : %v", err)
		}

		f.traceCache = tracecache.New(infraCache)
	}
	sklog.Info("About to build dfbuilder.")

	sklog.Info("Filter parent traces: %s", config.Config.FilterParentTraces)
	f.dfBuilder = dfbuilder.NewDataFrameBuilderFromTraceStore(
		f.perfGit,
		f.traceStore,
		f.traceCache,
		f.flags.NumParamSetsForQueries,
		dfbuilder.Filtering(config.Config.FilterParentTraces),
		config.Config.QueryConfig.CommitChunkSize,
		config.Config.QueryConfig.MaxEmptyTilesForQuery,
		config.Config.Experiments.PreflightSubqueriesForExistingKeys,
		config.Config.QueryConfig.IncludedParams)

	sklog.Info("About to build paramset refresher.")

	paramsetRefresher := psrefresh.NewDefaultParamSetRefresher(f.traceStore, f.flags.NumParamSetsForQueries, f.dfBuilder, config.Config.QueryConfig, config.Config.Experiments)
	if config.Config.QueryConfig.CacheConfig.Enabled {
		f.paramsetRefresher = psrefresh.NewCachedParamSetRefresher(paramsetRefresher, infraCache)
	} else {
		f.paramsetRefresher = paramsetRefresher
	}

	if err := f.paramsetRefresher.Start(paramsetRefresherPeriod); err != nil {
		sklog.Fatalf("Failed to build paramsetRefresher: %s", err)
	}

	f.urlProvider = urlprovider.New(f.perfGit)

	alerts.DefaultSparse = f.flags.DefaultSparse

	sklog.Info("About to build alertStore.")
	f.alertStore, err = builders.NewAlertStoreFromConfig(ctx, config.Config)
	if err != nil {
		sklog.Fatalf("Fail to NewAlertStoreFromConfig: %v", err)
	}
	f.shortcutStore, err = builders.NewShortcutStoreFromConfig(ctx, f.flags.LocalToProd, config.Config)
	if err != nil {
		sklog.Fatalf("Fail to NewShortcutStoreFromConfig: %v", err)
	}
	f.graphsShortcutStore, err = builders.NewGraphsShortcutStoreFromConfig(ctx, f.flags.LocalToProd, config.Config)
	if err != nil {
		sklog.Fatalf("Fail to NewGraphsShortcutStoreFromConfig: %v", err)
	}

	if f.flags.NoEmail {
		config.Config.NotifyConfig.Notifications = notifytypes.None
	}

	f.configProvider, err = alerts.NewConfigProvider(ctx, f.alertStore, 600)
	if err != nil {
		sklog.Fatalf("Failed to create alerts configprovider: %s", err)
	}

	f.userIssueStore, err = builders.NewUserIssueStoreFromConfig(ctx, cfg)
	if err != nil {
		sklog.Fatalf("Failed to build userissue.Store: %s", err)
	}

	f.regStore, err = builders.NewRegressionStoreFromConfig(ctx, cfg, f.configProvider)
	if err != nil {
		sklog.Fatalf("Failed to build regression.Store: %s", err)
	}

	f.regrShortcutStore, err = builders.NewRegressionsShortcutStoreFromConfig(ctx, f.flags.LocalToProd, cfg)
	if err != nil {
		sklog.Fatalf("Failed to build regrShortcutStore.Store: %s", err)
	}

	f.commitHashRangeFormatter = formatter.NewCommitHashRangeFormatter(f.perfGit)

	if (cfg.IssueTrackerConfig.IssueTrackerAPIKeySecretProject != "" && cfg.IssueTrackerConfig.IssueTrackerAPIKeySecretName != "") || f.flags.DevMode {
		f.issuetracker, err = issuetracker.NewIssueTracker(ctx, issuetracker.IssueTrackerDeps{
			Cfg:                      cfg.IssueTrackerConfig,
			FetchAnomaliesFromSql:    config.Config.FetchAnomaliesFromSql,
			OverrideBugComponent:     config.Config.Experiments.OverrideBugComponent,
			RegStore:                 f.regStore,
			RegrShortcutStore:        f.regrShortcutStore,
			UserIssueStore:           f.userIssueStore,
			DevMode:                  f.flags.DevMode,
			UrlBase:                  cfg.URL,
			CommitHashRangeFormatter: f.commitHashRangeFormatter,
		})
		if err != nil {
			sklog.Fatalf("Failed to build issuetracker client: %s", err)
		}
	}

	f.notifier, err = notify.New(ctx, notify.NotifierDeps{
		Cfg:                    &config.Config.NotifyConfig,
		URL:                    config.Config.URL,
		CommitRangeURITemplate: f.flags.CommitRangeURL,
		TraceStore:             f.traceStore,
		FS:                     f.ingestedFS,
		IssueTracker:           f.issuetracker,
	})
	if err != nil {
		sklog.Fatalf("Failed to create issue tracker: %v", err)
	}

	f.culpritStore, err = builders.NewCulpritStoreFromConfig(ctx, cfg)
	if err != nil {
		sklog.Fatalf("Failed to build culprit.Store: %s", err)
	}

	sklog.Debug("Creating anomalygroup store.")
	f.anomalygroupStore, err = builders.NewAnomalyGroupStoreFromConfig(ctx, config.Config)
	if err != nil {
		sklog.Fatalf("Error creating anomalygroup store. %s", err)
	}

	f.subStore, err = builders.NewSubscriptionStoreFromConfig(ctx, cfg)
	if err != nil {
		sklog.Fatalf("Failed to build subscription.Store: %s", err)
	}

	f.favStore, err = builders.NewFavoriteStoreFromConfig(ctx, cfg)
	if err != nil {
		sklog.Fatalf("Failed to build favorite.Store: %s", err)
	}

	// Ongoing migration to Spanner.
	if config.Config.FetchAnomaliesFromSql {
		// Use new source (Spanner) for anomalies.
		f.anomalyStore, err = anomalies_impl.NewSqlAnomaliesStore(f.regStore, f.perfGit)
		if err != nil {
			sklog.Fatalf("Failed to build anomalies.Store: %s", err)
		}
	}
	if config.Config.FetchChromePerfAnomalies {
		// Use old source (ChromePerf anomalies API) for anomalies.
		f.anomalyApiClient, err = chromeperf.NewAnomalyApiClient(ctx, f.perfGit, config.Config)
		if err != nil {
			sklog.Fatalf("Failed to build chrome anomaly api client: %s", err)
		}
		f.chromeperfAnomalyStore, err = anomalies_impl.New(f.anomalyApiClient)
		if err != nil {
			sklog.Fatalf("Failed to build anomalies.Store: %s", err)
		}
		if f.anomalyStore == nil {
			f.anomalyStore = f.chromeperfAnomalyStore
		}
	}

	if config.Config.FetchChromePerfAnomalies {
		// The option name is bit misleading here - FetchChromePerfAnomalies
		// controls a bunch of related features that utilize the ChromePerf API.
		// TODO(ansid): rename it or make a separate option.

		f.pinpoint, err = pinpoint.New(ctx)
		if err != nil {
			sklog.Fatalf("Failed to build pinpoint.Client: %s", err)
		}

		f.alertGroupClient, err = chromeperf.NewAlertGroupApiClient(ctx)
		if err != nil {
			sklog.Fatalf("Failed to build alert group client: %s", err)
		}

		f.chromeperfClient, err = chromeperf.NewChromePerfClient(ctx, "", true)
		if err != nil {
			sklog.Fatalf("Failed to build chromeperf client: %s", err)
		}

	}

	paramsProvider := newParamsetProvider(f.paramsetRefresher)

	regressionRefiner := f.resolveRegressionRefiner(false)
	dryRunRefiner := f.resolveRegressionRefiner(true)

	f.dryrunRequests = dryrun.New(f.perfGit, f.progressTracker, f.shortcutStore, f.dfBuilder, paramsProvider, dryRunRefiner)

	if f.flags.DoClustering {
		go func() {
			for i := 0; i < f.flags.NumContinuousParallel; i++ {
				// Start running continuous clustering looking for regressions.
				time.Sleep(startClusterDelay)
				c := continuous.New(f.perfGit, f.shortcutStore, f.configProvider, f.regStore, f.notifier, paramsProvider, *f.urlProvider,
					f.dfBuilder, cfg, f.flags, regressionRefiner)
				f.continuous = append(f.continuous, c)
				go c.Run(context.Background())
			}
		}()
	}
}

// helpHandler handles the GET of the main page.
func (f *Frontend) helpHandler(w http.ResponseWriter, r *http.Request) {
	sklog.Infof("Help Handler: %q\n", r.URL.Path)
	if err := f.loadTemplates(); err != nil {
		sklog.Errorf("Failed to load templates: %v", err)
		http.NotFound(w, r)
		return
	}
	context, err := f.getPageContext()
	if err != nil {
		sklog.Errorf("Failed to JSON encode window.perf context: %s", err)
	}

	if r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html")
		calcContext := calc.NewContext(nil, nil)
		templateContext := struct {
			Nonce                        string
			Funcs                        map[string]calc.Func
			GoogleAnalyticsMeasurementID string
			Context                      template.JS
			InstanceName                 string
		}{
			Nonce:                        secure.CSPNonce(r.Context()),
			Funcs:                        calcContext.Funcs,
			GoogleAnalyticsMeasurementID: config.Config.GoogleAnalyticsMeasurementID,
			Context:                      context,
			InstanceName:                 config.Config.InstanceName,
		}
		f.templatesMutex.RLock()
		tmpl := f.templates
		f.templatesMutex.RUnlock()
		if tmpl == nil {
			http.NotFound(w, r)
			return
		}
		if err := tmpl.ExecuteTemplate(w, "help.html", templateContext); err != nil {
			sklog.Errorf("Failed to expand template: %v", err)
		}
	}
}

// A simple endpoint for kubernetes to ping to check if the service is ready.
func (f *Frontend) readiness(h http.Handler) http.Handler {
	s := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readiness" {
			ctx, cancel := context.WithTimeout(r.Context(), defaultDatabaseTimeout)
			defer cancel()
			if err := expectedschema.VerifySchemaVersion(ctx, f.db); err != nil {
				httputils.ReportError(w, err, "Database schema needs migration.", http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		h.ServeHTTP(w, r)
	}
	return http.HandlerFunc(s)
}

// liveness is used by the front end service to verify that cockroachDB
// connections are still working. /liveness handler is polled by
// kubernetes probes. If the connection is down, the pod will restart
// and connection to CDB should re-establish.
func (f *Frontend) liveness(h http.Handler) http.Handler {
	s := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/liveness" {
			ctx, cancel := context.WithTimeout(r.Context(), livenessTimeout)
			defer cancel()

			if err := f.favStore.Liveness(ctx); err != nil {
				httputils.ReportError(w, err, "Health check - failed to connect to CockroachDB.", http.StatusInternalServerError)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		h.ServeHTTP(w, r)
	}
	return http.HandlerFunc(s)
}

// gotoHandler handles redirecting from a git hash to either the explore,
// clustering, or triage page.
//
// Sets begin and end to a range of commits on either side of the selected
// commit.
//
// Preserves query parameters that are passed into /g/ and passes them onto the
// target URL.
func (f *Frontend) gotoHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), defaultDatabaseTimeout)
	defer cancel()

	if r.Method != "GET" {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		httputils.ReportError(w, err, "Could not parse query parameters.", http.StatusInternalServerError)
		return
	}
	gotoQuery := r.Form
	hash := chi.URLParam(r, "hash")
	dest := chi.URLParam(r, "dest")
	index, err := f.perfGit.CommitNumberFromGitHash(ctx, hash)
	if err != nil {
		httputils.ReportError(w, err, "Could not look up git hash.", http.StatusInternalServerError)
		return
	}
	lastIndex, err := f.perfGit.CommitNumberFromTime(ctx, time.Time{})
	if err != nil {
		httputils.ReportError(w, fmt.Errorf("Failed to find last commit"), "Failed to find last commit.", http.StatusInternalServerError)
		return
	}

	delta := config.GotoRange
	// If redirecting to the Triage page then always show just a single commit.
	if dest == "t" {
		delta = 0
	}
	begin := int(index) - delta
	if begin < 0 {
		begin = 0
	}
	end := int(index) + delta
	if end > int(lastIndex) {
		end = int(lastIndex)
	}
	details, err := f.perfGit.CommitSliceFromCommitNumberSlice(ctx, []types.CommitNumber{
		types.CommitNumber(begin),
		types.CommitNumber(end)})
	if err != nil {
		httputils.ReportError(w, err, "Could not convert indices to hashes.", http.StatusInternalServerError)
		return
	}
	// Always back up one second since we had an issue with duplicate times for
	// commits: skbug.com/10698.
	beginTime := details[0].Timestamp - 1
	endTime := details[1].Timestamp + 1
	gotoQuery.Set("begin", fmt.Sprintf("%d", beginTime))
	gotoQuery.Set("end", fmt.Sprintf("%d", endTime))

	if dest == "e" {
		http.Redirect(w, r, fmt.Sprintf("/e/?%s", gotoQuery.Encode()), http.StatusFound)
	} else if dest == "c" {
		gotoQuery.Set("offset", fmt.Sprintf("%d", index))
		http.Redirect(w, r, fmt.Sprintf("/c/?%s", gotoQuery.Encode()), http.StatusFound)
	} else if dest == "t" {
		gotoQuery.Set("subset", "all")
		http.Redirect(w, r, fmt.Sprintf("/t/?%s", gotoQuery.Encode()), http.StatusFound)
	}
}

func (f *Frontend) revisionHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), defaultDatabaseTimeout)
	defer cancel()
	ctx, span := trace.StartSpan(ctx, "revisionQueryRequest")
	defer span.End()
	revisionIdStr := r.URL.Query().Get("rev")
	revisionId, err := strconv.Atoi(revisionIdStr)
	if err != nil {
		httputils.ReportError(w, err, "Revision value is not an integer", http.StatusBadRequest)
		return
	}

	anomaliesForRevision, err := f.anomalyStore.GetAnomaliesAroundRevision(ctx, revisionId)
	if err != nil {
		httputils.ReportError(w, err, "Failed to get tests with anomalies for revision", http.StatusInternalServerError)
		return
	}
	// Create url for the test paths
	_, err = f.perfGit.CommitFromCommitNumber(ctx, types.CommitNumber(revisionId))
	if err != nil {
		sklog.Error("Error getting commit info")
	}

	revisionInfoMap := map[string]chromeperf.RevisionInfo{}
	for _, anomalyData := range anomaliesForRevision {
		key := anomalyData.GetKey()
		queryParams := url.Values{
			"highlight_anomalies": []string{anomalyData.Anomaly.Id},
		}
		if _, ok := revisionInfoMap[key]; !ok {
			exploreUrl := f.urlProvider.Explore(
				ctx,
				anomalyData.StartRevision,
				anomalyData.EndRevision,
				anomalyData.Params,
				true,
				queryParams)
			bugId := ""
			if anomalyData.Anomaly.BugId > 0 {
				bugId = strconv.Itoa(anomalyData.Anomaly.BugId)
			}

			startCommit, _ := f.perfGit.CommitFromCommitNumber(ctx, types.CommitNumber(anomalyData.StartRevision))
			startTime := startCommit.Timestamp

			endCommit, _ := f.perfGit.CommitFromCommitNumber(ctx, types.CommitNumber(anomalyData.EndRevision))
			endTime := time.Unix(endCommit.Timestamp, 0).AddDate(0, 0, 1).Unix()

			revisionInfoMap[key] = chromeperf.RevisionInfo{
				StartRevision: anomalyData.StartRevision,
				EndRevision:   anomalyData.EndRevision,
				StartTime:     startTime,
				EndTime:       endTime,
				Master:        anomalyData.GetParamValue("master"),
				Bot:           anomalyData.GetParamValue("bot"),
				Benchmark:     anomalyData.GetParamValue("benchmark"),
				TestPath:      anomalyData.GetTestPath(),
				BugId:         bugId,
				ExploreUrl:    exploreUrl,
				Query:         f.urlProvider.GetQueryStringFromParameters(anomalyData.Params),
				AnomalyIds:    []string{anomalyData.Anomaly.Id},
			}
		} else {
			revInfo := revisionInfoMap[key]
			if anomalyData.StartRevision < revInfo.StartRevision {
				revInfo.StartRevision = anomalyData.StartRevision
			}

			if anomalyData.EndRevision > revInfo.EndRevision {
				revInfo.EndRevision = anomalyData.EndRevision
			}

			revInfo.AnomalyIds = append(revInfo.AnomalyIds, anomalyData.Anomaly.Id)
			revisionInfoMap[key] = revInfo
		}
	}

	revisionInfos := []chromeperf.RevisionInfo{}
	for _, info := range revisionInfoMap {
		revisionInfos = append(revisionInfos, info)
	}
	sklog.Infof("Returning %d anomaly groups", len(revisionInfoMap))
	if err := json.NewEncoder(w).Encode(revisionInfos); err != nil {
		sklog.Errorf("Failed to write or encode output: %s", err)
	}
}

func (f *Frontend) loginStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sklog.Infof("X-WEBAUTH-USER header value: %s", r.Header.Get("X-WEBAUTH-USER"))
	if err := json.NewEncoder(w).Encode(f.loginProvider.Status(r)); err != nil {
		httputils.ReportError(w, err, "Failed to encode login status", http.StatusInternalServerError)
	}
}

// feMetric is the structure of the JSON we receive from the frontend when it sends metrics.
// The frontend metrics are defined in perf/modules/telemetry/telemetry.ts.
type feMetric struct {
	MetricName  string            `json:"metric_name"`
	MetricValue float64           `json:"metric_value"`
	Tags        map[string]string `json:"tags"`
	MetricType  string            `json:"metric_type"`
}

// feErrorLog is the structure of the JSON we receive from the frontend when it sends error logs.
type feErrorLog struct {
	Message   string `json:"message"`
	Source    string `json:"source"`
	ErrorCode string `json:"errorCode"`
	Endpoint  string `json:"endpoint"`
	Method    string `json:"method"`
	Url       string `json:"url"`
	Stack     string `json:"stack"`
}

func (f *Frontend) feErrorLogHandler(w http.ResponseWriter, r *http.Request) {
	var errorLog feErrorLog
	if err := json.NewDecoder(r.Body).Decode(&errorLog); err != nil {
		httputils.ReportError(w, err, "Failed to decode JSON.", http.StatusBadRequest)
		sklog.Warningf("Failed to decode JSON: %v", err)
		return
	}
	if errorLog.Message != "" {
		sklog.Errorf("Frontend Error Log: %v in %v from Url %v, ErrorCode: %v, Method: %v, Stack: %v", errorLog.Message, errorLog.Source, errorLog.Url, errorLog.ErrorCode, errorLog.Method, errorLog.Stack)
	}
	w.WriteHeader(http.StatusOK)
}

func (f *Frontend) feTelemetryHandler(w http.ResponseWriter, r *http.Request) {
	var metrics []feMetric
	if err := json.NewDecoder(r.Body).Decode(&metrics); err != nil {
		httputils.ReportError(w, err, "Failed to decode JSON.", http.StatusInternalServerError)
		return
	}

	for _, m := range metrics {
		switch m.MetricType {
		case "counter":
			metrics2.GetCounter(m.MetricName, m.Tags).Inc(int64(m.MetricValue))
		case "summary":
			metrics2.GetFloat64SummaryMetric(m.MetricName, m.Tags).Observe(m.MetricValue)
		default:
			sklog.Warningf("Unknown metric type: %s", m.MetricType)
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (f *Frontend) makeDistHandler() func(http.ResponseWriter, *http.Request) {
	fileServer := http.StripPrefix("/dist", http.FileServer(f.distFileSystem))
	return func(w http.ResponseWriter, r *http.Request) {
		if f.flags.DevMode {
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		} else {
			w.Header().Add("Cache-Control", "max-age=300")
		}
		fileServer.ServeHTTP(w, r)
	}
}

func oldMainHandler(w http.ResponseWriter, r *http.Request) {
	instanceConf := config.Config
	landingPath := instanceConf.LandingPageRelPath
	if landingPath == "" {
		landingPath = "/e"
	}
	if instanceConf.DefaultToManualPlotMode && strings.HasPrefix(landingPath, "/m") {
		if strings.Contains(landingPath, "?") {
			landingPath += "&manual_plot_mode=true"
		} else {
			landingPath += "?manual_plot_mode=true"
		}
	}
	http.Redirect(w, r, landingPath, http.StatusMovedPermanently)
}

func oldClustersHandler(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/c", http.StatusMovedPermanently)
}

func oldAlertsHandler(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/t", http.StatusMovedPermanently)
}

func (f *Frontend) RoleEnforcedHandler(role roles.Role, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.loginProvider.Status(r).EMail.String() == "" {
			http.Error(w, "User is not logged in or is not authorized.", http.StatusUnauthorized)
			return
		}

		if !f.loginProvider.HasRole(r, role) {
			http.Error(w, "User is not authenticated.", http.StatusForbidden)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// defaultsHandler returns the default settings
func (f *Frontend) defaultsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(config.Config.QueryConfig); err != nil {
		sklog.Errorf("Error writing the default query config json to response: %s", err)
	}
}

// GetHandler creates the http.Handler for all supported endpoints.
func (f *Frontend) GetHandler(allowedHosts []string) http.Handler {
	// Resources are served directly.
	router := chi.NewRouter()

	ah := []string{f.host}
	if len(allowedHosts) > 0 {
		ah = append(ah, allowedHosts...)
	}

	local := true
	if f.flags != nil {
		local = f.flags.DevMode
	}
	router.Use(baseapp.SecurityMiddleware(ah, local, nil))

	// All api paths must not end in a trailing slash.
	// The root path "/" is the only exception.
	// Requests with trailing slash are rewritten, so URL in the browser does not change,
	// and there are no redirects issued.
	router.Use(middleware.StripSlashes)

	if f.flags.DevMode {
		router.HandleFunc("/__trigger_reload", f.triggerReloadHandler)
	}

	router.HandleFunc("/dist/*", f.makeDistHandler())

	// Redirects for the old Perf URLs.
	router.HandleFunc("/", oldMainHandler)
	router.HandleFunc("/clusters", oldClustersHandler)
	router.HandleFunc("/alerts", oldAlertsHandler)

	// New endpoints that use ptracestore will go here.
	router.HandleFunc("/e", f.templateHandler("newindex.html"))
	router.HandleFunc("/m", f.templateHandler("multiexplore.html"))
	router.Group(func(r chi.Router) {
		r.Use(baseapp.SecurityMiddleware(ah, local, []baseapp.Option{baseapp.AllowWASM{}}))
		r.HandleFunc("/e2", f.templateHandler("multiexplore-v2.html"))
		r.HandleFunc("/u", f.templateHandler("report.html"))
	})
	router.HandleFunc("/c", f.templateHandler("clusters2.html"))
	router.HandleFunc("/pg", f.templateHandler("playground.html"))
	router.HandleFunc("/t", f.templateHandler("triage.html"))
	router.HandleFunc("/d", f.templateHandler("dryrunalert.html"))
	router.HandleFunc("/f", f.templateHandler("favorites.html"))
	router.HandleFunc("/l", f.templateHandler("extralinks.html"))
	router.HandleFunc("/v", f.templateHandler("revisions.html"))
	router.HandleFunc("/g/{dest:[ect]}/{hash:[a-zA-Z0-9]+}", f.gotoHandler)
	router.HandleFunc("/help", f.helpHandler)

	// The legacy page for /a/ is alerts.html.
	// Sheriff Config based alerts will route to regressions.html.
	if config.Config.NewAlertsPage {
		router.HandleFunc("/a", f.templateHandler("regressions.html"))
		// (b/391716594) Need an entry to set up test alerts for migration purposes.
		router.HandleFunc("/admin/alerts", f.templateHandler("alerts.html"))
	} else {
		router.HandleFunc("/a", f.templateHandler("alerts.html"))
		router.Get("/r2", f.templateHandler("regressions.html"))
	}

	// perfinsights: read-only anomaly insights for LLM agents, under /insights.
	if config.Config.EnableInsights {
		if err := f.mountInsights(router); err != nil {
			// Only log the error, the rest of Perf should continue to run.
			sklog.Errorf("Failed to serve perfinsights: %s", err)
		}
	}

	// TODO(ashwinpv): This should move to using the backend service.
	// JSON handlers.
	// Pinpoint JSON API handlers - /pinpoint/v1/...
	if ph, err := pp_service.NewJSONHandler(context.Background(), pp_service.New(nil, nil, config.Config.TemporalConfig.HostPort, config.Config.TemporalConfig.Namespace, config.Config.TemporalConfig.PinpointTaskQueue, f.flags.DevMode)); err != nil {
		// Only log the error, the service should continue to run.
		sklog.Error("Fail to initalize pinpoint service %s.", err)
	} else {
		router.Mount("/pinpoint", f.RoleEnforcedHandler(roles.Bisecter, ph))
	}

	// Common endpoint for all long-running requests.
	if f.progressTracker != nil {
		router.Get("/_/status/{id:[a-zA-Z0-9-]+}", f.progressTracker.Handler)
	}

	apis := f.getFrontendApis()

	for _, frontEndApi := range apis {
		frontEndApi.RegisterHandlers(router)
	}
	router.Get("/_/login/status", f.loginStatus)
	router.Post("/_/fe_telemetry", f.feTelemetryHandler)
	router.Post("/_/fe_error_log", f.feErrorLogHandler)
	router.Get("/_/defaults", f.defaultsHandler)
	router.Get("/_/revision", f.revisionHandler)
	router.Post("/_/playground/anomaly/v1/detect", anomaly.Handler)
	router.Get("/_/json", Proxy_GetHandler)
	router.Post("/_/chat", f.chatHandler)

	if f.flags.DevMode {
		router.Get("/_/dev/version", f.devVersionHandler)
	}

	return router
}

// getFrontendApis returns a list of apis supported by the Frontend service.
func (f *Frontend) getFrontendApis() []api.FrontendApi {

	var triageBackendSkia api.TriageBackend
	if config.Config.FetchAnomaliesFromSql {
		if f.issuetracker == nil {
			sklog.Fatalf("New triage backend requires issuetracker to run.")
		}
		triageBackendSkia = api.NewTriageBackend(f.issuetracker, f.regStore)
	}

	var triageBackendLegacy api.TriageBackend
	if config.Config.FetchChromePerfAnomalies {
		triageBackendLegacy = api.NewChromeperfTriageBackend(f.chromeperfClient)
	}

	wasmApi := api.NewWasmApi(f.traceStore, f.paramsetRefresher, config.DefaultWasmCacheDir)
	if !f.flags.DoClustering {
		wasmApi.Start(context.Background())
	}

	return []api.FrontendApi{
		wasmApi,
		api.NewFavoritesApi(f.loginProvider, f.favStore),
		api.NewAlertsApi(f.loginProvider, f.configProvider, f.alertStore, f.notifier, f.subStore, f.dryrunRequests),
		api.NewAnomaliesApi(f.loginProvider, f.chromeperfClient, f.perfGit, f.subStore, f.alertStore, f.culpritStore, f.regStore, f.regrShortcutStore, f.anomalygroupStore, sqlconfigstore.New(f.db)),
		api.NewRegressionsApi(f.loginProvider, f.configProvider, f.alertStore, f.regStore, f.perfGit, f.anomalyApiClient, f.urlProvider, f.graphsShortcutStore, f.alertGroupClient, f.progressTracker, f.shortcutStore, f.dfBuilder, f.paramsetRefresher),
		api.NewQueryApi(f.paramsetRefresher),
		api.NewTraceValuesApi(f.dfBuilder, f.perfGit, f.anomalyStore, f.chromeperfAnomalyStore),
		api.NewShortCutsApi(f.shortcutStore, f.graphsShortcutStore),
		api.NewGraphApi(f.flags.NumParamSetsForQueries, config.Config.QueryConfig.CommitChunkSize, config.Config.QueryConfig.MaxEmptyTilesForQuery, f.loginProvider, f.dfBuilder, f.perfGit, f.traceStore, f.metadataStore, f.traceCache, f.shortcutStore, f.graphsShortcutStore, f.anomalyStore, f.chromeperfAnomalyStore, f.progressTracker, f.ingestedFS),
		api.NewPinpointApi(f.loginProvider, f.pinpoint, f.flags.DevMode),
		api.NewSheriffConfigApi(f.loginProvider),
		api.NewTriageApi(f.loginProvider, triageBackendLegacy, triageBackendSkia, f.issuetracker),
		api.NewUserIssueApi(f.loginProvider, f.userIssueStore, f.issuetracker),
		api.NewMcpApi(f.dfBuilder, f.metadataStore),
	}
}

// Serve content on the configured endpoints.Serve.
//
// This method does not return.
func (f *Frontend) Serve() {
	// Start the internal server on the internal port if requested.
	if f.flags.InternalPort != "" {
		go func() {
			sklog.Infof("Internal server on %q", f.flags.InternalPort)
			httputils.ServePprof(f.flags.InternalPort)
		}()
	}

	var h http.Handler = f.GetHandler(config.Config.AllowedHosts)
	h = httputils.LoggingGzipRequestResponse(h)

	if !f.flags.DevMode {
		h = httputils.HealthzAndHTTPS(h)
		// add liveness and readiness handlers after https routing since these are applied in
		// reverse order to ensure k8 pod can access the endpoint without
		// 301 moved permanently status
		h = f.liveness(h)
		h = f.readiness(h)
	} else {
		// Special handling for live-reloading in dev mode (bypass gzip middleware,
		// it buffers Server-Sent Events).
		mux := http.NewServeMux()
		mux.HandleFunc("/__livereload", f.liveReloadHandler)
		mux.Handle("/", h)
		h = mux
	}

	http.Handle("/", h)

	sklog.Info("Ready to serve.")

	// We create our own server here instead of using http.ListenAndServe, so
	// that we don't expose the /debug/pprof endpoints to the open web.
	server := &http.Server{
		Addr:    f.flags.Port,
		Handler: h,
	}
	sklog.Fatal(server.ListenAndServe())
}

func (f *Frontend) devVersionHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Version string `json:"version"`
	}{
		Version: f.appVersion,
	}); err != nil {
		httputils.ReportError(w, err, "Failed to encode version", http.StatusInternalServerError)
	}
}

func (f *Frontend) chatHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputils.ReportError(w, err, "Failed to decode JSON.", http.StatusBadRequest)
		return
	}

	// Mock response
	resp := struct {
		Response string `json:"response"`
	}{
		Response: "This is a mock response from Gemini side panel. Backend integration pending.",
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		sklog.Errorf("Failed to encode response: %s", err)
		// Attempt to report error, though response might be partially written.
		httputils.ReportError(w, err, "Failed to encode response.", http.StatusInternalServerError)
	}
}

// TODO(ansid): This is a temporary solution to allow the mock server to
// access the template engine. Ideally, we should find a better way to do this.
// InitForMock sets up the minimal fields needed to serve templates.
func (f *Frontend) InitForMock(dist http.FileSystem) {
	f.distFileSystem = dist
	_ = f.loadTemplatesImpl()
}

// TODO(ansid): This is a temporary solution to allow the mock server to
// access the template engine. Ideally, we should find a better way to do this.
// GetTemplates gives the mock access to the parsed template engine.
func (f *Frontend) GetTemplates() *template.Template {
	f.templatesMutex.RLock()
	defer f.templatesMutex.RUnlock()
	return f.templates
}

// TODO(ansid): This is a temporary solution to allow the mock server to
// access the dist handler. Ideally, we should find a better way to do this.
// MockDistHandler serves the /dist files using the production logic.
func (f *Frontend) MockDistHandler(w http.ResponseWriter, r *http.Request) {
	f.makeDistHandler()(w, r)
}

type delegatingRegressionRefiner struct {
	refiners map[string]regression.RegressionRefiner
}

func (f *Frontend) resolveRegressionRefiner(dryRun bool) regression.RegressionRefiner {
	refiners := map[string]regression.RegressionRefiner{
		regression.ImprovedRefinerName:      refiner.NewImprovedAnomalyBoundsRefiner(f.anomalyStore, f.regStore, f.traceStore, f.perfGit, config.MinStdDev, dryRun),
		regression.AnomalyBoundsRefinerName: refiner.NewAnomalyBoundsRefiner(config.MinStdDev),
		regression.DefaultRefinerName:       refiner.NewDefaultRegressionRefiner(),
	}

	return &delegatingRegressionRefiner{
		refiners: refiners,
	}
}

func (d *delegatingRegressionRefiner) Process(ctx context.Context, cfg *alerts.Alert, responses []*regression.RegressionDetectionResponse) ([]*regression.ConfirmedRegression, error) {
	// Use the same name the refiner metrics are labeled with.
	refinerName := regression.RefinerName(cfg)
	actualRefiner, ok := d.refiners[refinerName]
	if !ok {
		actualRefiner = d.refiners[regression.DefaultRefinerName]
	}

	return actualRefiner.Process(ctx, cfg, responses)
}
