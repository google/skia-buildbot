// Copyright 2018 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package td

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.skia.org/infra/go/common"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/luciauth"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/sklog/cloudlogging"
	"go.skia.org/infra/go/sklog/sklogimpl"
	"go.skia.org/infra/go/sklog/stdlogging"
	"go.skia.org/infra/go/util"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	compute "google.golang.org/api/compute/v1"
)

const (
	// PubsubTopicLogs is the PubSub topic name for task driver logs.
	PubsubTopicLogs = "task-driver-logs"

	// logID is the StackDriver log ID for all Task Drivers. Logs are labeled
	// with task ID and step ID as well, and those labels should be used for
	// filtering in most cases.
	logID = "task-driver"

	// StepIDRoot is the fixed ID of the root step.
	StepIDRoot = "root"

	// Environment variables provided to all Swarming tasks.
	envVarSwarmingBot    = "SWARMING_BOT_ID"
	envVarSwarmingServer = "SWARMING_SERVER"
	envVarSwarmingTask   = "SWARMING_TASK_ID"

	// EnvVarWrappedStepID indicates that a task driver is nested inside of
	// another, with the given step ID as its parent.
	EnvVarWrappedStepID = "TASK_DRIVER_WRAPPED_STEP_ID"
)

var (
	// BaseEnv is the basic set of environment variables provided to all steps.
	BaseEnv = []string{
		"CHROME_HEADLESS=1",
		"GIT_USER_AGENT=git/1.9.1", // I don't think this version matters.
	}

	// Auth scopes required for all task_drivers.
	authScopes = []string{compute.CloudPlatformScope}
)

// RunProperties are properties for a single run of a Task Driver.
type RunProperties struct {
	Local            bool   `json:"local"`
	SwarmingBot      string `json:"swarmingBot,omitempty"`
	SwarmingServer   string `json:"swarmingServer,omitempty"`
	SwarmingTask     string `json:"swarmingTask,omitempty"`
	LouhiExecutionID string `json:"louhiExecutionId,omitempty"`
	LouhiProjectID   string `json:"louhiProjectId,omitempty"`
	LouhiFlowName    string `json:"louhiFlowName,omitempty"`
}

// Validate implements util.Validator.
func (p *RunProperties) Validate() error {
	hasSwarming := p.SwarmingBot != "" || p.SwarmingServer != "" || p.SwarmingTask != ""
	hasLouhi := p.LouhiExecutionID != "" || p.LouhiProjectID != "" || p.LouhiFlowName != ""
	if p.Local {
		if p.SwarmingBot != "" {
			return skerr.Fmt("SwarmingBot must be empty for local runs!")
		}
		if p.SwarmingServer != "" {
			return skerr.Fmt("SwarmingServer must be empty for local runs!")
		}
		if p.SwarmingTask != "" {
			return skerr.Fmt("SwarmingTask must be empty for local runs!")
		}
		if hasLouhi {
			return skerr.Fmt("Louhi properties must be empty for local runs!")
		}
	} else if hasLouhi {
		if hasSwarming {
			return skerr.Fmt("Swarming properties must be empty for Louhi runs!")
		}
		if p.LouhiExecutionID == "" {
			return skerr.Fmt("LouhiExecutionID is required for Louhi runs!")
		}
		if p.LouhiProjectID == "" {
			return skerr.Fmt("LouhiProjectID is required for Louhi runs!")
		}
		if p.LouhiFlowName == "" {
			return skerr.Fmt("LouhiFlowName is required for Louhi runs!")
		}
	} else {
		if p.SwarmingBot == "" {
			return skerr.Fmt("SwarmingBot is required for non-local runs!")
		}
		if p.SwarmingServer == "" {
			return skerr.Fmt("SwarmingServer is required for non-local runs!")
		}
		if p.SwarmingTask == "" {
			return skerr.Fmt("SwarmingTask is required for non-local runs!")
		}
	}
	return nil
}

// Copy returns a copy of the RunProperties.
func (p *RunProperties) Copy() *RunProperties {
	if p == nil {
		return nil
	}
	return &RunProperties{
		Local:            p.Local,
		SwarmingBot:      p.SwarmingBot,
		SwarmingServer:   p.SwarmingServer,
		SwarmingTask:     p.SwarmingTask,
		LouhiExecutionID: p.LouhiExecutionID,
		LouhiProjectID:   p.LouhiProjectID,
		LouhiFlowName:    p.LouhiFlowName,
	}
}

// StartRunWithErr begins a new test automation run, returning any error which
// occurs.
func StartRunWithErr(projectId, taskId, taskName, output *string, local *bool) (context.Context, error) {
	common.Init()

	// TODO(borenet): Catch SIGINT, SIGKILL and report.

	// Gather RunProperties.
	swarmingBot := os.Getenv(envVarSwarmingBot)
	swarmingServer := os.Getenv(envVarSwarmingServer)
	swarmingTask := os.Getenv(envVarSwarmingTask)

	// "reproduce" is supplied by "swarming.py reproduce" and indicates that
	// this is actually a local run, but --local won't have been provided
	// because the command was copied directly from the Swarming task.
	if swarmingTask == "reproduce" || swarmingBot == "reproduce" {
		*local = true
		swarmingBot = ""
		swarmingServer = ""
		swarmingTask = ""
	}
	if *local {
		// Check to make sure we're not actually running in production.
		// Note that the presence of SWARMING_SERVER does not indicate
		// that we're running in production, because it can be used with
		// swarming.py as an alternative to --swarming.
		errTmpl := "--local was supplied but %s environment variable was found. Was --local used by accident?"
		if swarmingBot != "" {
			return nil, skerr.Fmt(errTmpl, envVarSwarmingBot)
		} else if swarmingTask != "" {
			return nil, skerr.Fmt(errTmpl, envVarSwarmingTask)
		}
	} else {
		// Check to make sure that we're not running locally and the
		// user forgot to use --local.
		errTmpl := "--local was not supplied but environment variable %s was not found. Did you forget to use --local?"
		if swarmingBot == "" {
			return nil, skerr.Fmt(errTmpl, envVarSwarmingBot)
		} else if swarmingServer == "" {
			return nil, skerr.Fmt(errTmpl, envVarSwarmingServer)
		} else if swarmingTask == "" {
			return nil, skerr.Fmt(errTmpl, envVarSwarmingTask)
		}
	}

	props := &RunProperties{
		Local:          *local,
		SwarmingBot:    swarmingBot,
		SwarmingServer: swarmingServer,
		SwarmingTask:   swarmingTask,
	}
	ctx, err := StartRunWithOptions(context.Background(), RunOptions{
		ProjectID:  *projectId,
		TaskID:     *taskId,
		TaskName:   *taskName,
		Output:     *output,
		Properties: props,
	})
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	*taskId = getCtx(ctx).run.taskId
	return ctx, nil
}

// RunOptions configures a Task Driver run explicitly, without parsing standard
// Go flags or reading Swarming environment variables.
type RunOptions struct {
	ProjectID   string
	TaskID      string
	TaskName    string
	Output      string
	Properties  *RunProperties
	TokenSource oauth2.TokenSource
	// ParentStepID, when non-empty, starts this process as a new child step
	// nested under ParentStepID (for example, StepIDRoot for a Louhi stage)
	// rather than creating and finishing StepIDRoot.
	ParentStepID string
}

// StartRunWithOptions begins a new Task Driver run using explicit options.
func StartRunWithOptions(ctx context.Context, opts RunOptions) (context.Context, error) {
	if opts.Properties == nil {
		return nil, skerr.Fmt("RunProperties are required.")
	}
	props := opts.Properties.Copy()
	if err := props.Validate(); err != nil {
		return nil, skerr.Wrap(err)
	}
	if strings.Contains(opts.ParentStepID, "#") {
		return nil, skerr.Fmt("Parent step ID must not contain '#'.")
	}
	taskID := opts.TaskID
	if props.Local {
		// Prevent clobbering real task data for local tasks.
		hostname, err := os.Hostname()
		if err != nil {
			return nil, skerr.Wrap(err)
		}
		taskID = fmt.Sprintf("%s_%s", hostname, uuid.New())
	} else {
		if opts.ProjectID == "" {
			return nil, skerr.Fmt("Project ID is required.")
		}
		if taskID == "" {
			return nil, skerr.Fmt("Task ID is required.")
		}
		if strings.Contains(taskID, "#") {
			return nil, skerr.Fmt("Task ID must not contain '#'.")
		}
		if opts.TaskName == "" {
			return nil, skerr.Fmt("Task name is required.")
		}
	}

	var stepID string
	if opts.ParentStepID != "" {
		stepID = uuid.New().String()
	}

	// Connect receivers.
	receiver := MultiReceiver([]Receiver{
		&DebugReceiver{},
		newReportReceiver(opts.Output),
	})

	// Initialize Cloud Logging.
	if opts.ProjectID != "" && taskID != "" && opts.TaskName != "" {
		ts := opts.TokenSource
		if ts == nil {
			var err error
			if props.Local || props.LouhiExecutionID != "" {
				ts, err = google.DefaultTokenSource(ctx, authScopes...)
				if err != nil {
					return nil, skerr.Wrap(err)
				}
			} else {
				ts, err = luciauth.NewLUCIContextTokenSource(authScopes...)
				if err != nil {
					return nil, skerr.Wrapf(err, "Failed to obtain LUCI TokenSource")
				}
			}
		}
		labels := map[string]string{
			"taskId":   taskID,
			"taskName": opts.TaskName,
		}
		if stepID != "" {
			labels["stepId"] = stepID
		}
		logger, err := cloudlogging.New(ctx, opts.ProjectID, logID, ts, labels)
		if err != nil {
			return nil, skerr.Wrap(err)
		}
		sklogimpl.SetLogger(sklogimpl.MultiLogger{
			stdlogging.New(os.Stderr),
			logger,
		})
		cloudLogging, err := NewCloudLoggingReceiver(logger.Logger())
		if err != nil {
			return nil, skerr.Wrap(err)
		}
		receiver = append(receiver, cloudLogging)
	}

	// Dump environment variables.
	sklog.Infof("Environment:\n%s", strings.Join(os.Environ(), "\n"))

	// Set up and return the root-level Step.
	ctx = newRunWithParent(ctx, receiver, taskID, opts.TaskName, opts.ParentStepID, stepID, props)
	return ctx, nil
}

// StartRun begins a new test automation run, panicking if any setup fails.
func StartRun(projectId, taskId, taskName, output *string, local *bool) context.Context {
	ctx, err := StartRunWithErr(projectId, taskId, taskName, output, local)
	if err != nil {
		sklog.Fatalf("Failed task_driver.StartRun(): %s", err)
	}
	return ctx
}

// EndRun performs any cleanup work for the run. Should be deferred in main().
func EndRun(ctx context.Context) {
	defer util.Close(getCtx(ctx).run)

	// Mark the root step as finished.
	finishStep(ctx, recover())
}

// run represents a full test automation run.
type run struct {
	receiver    Receiver
	taskId      string
	stepCounter int64
}

// newRun returns a context.Context representing a Task Driver run, including
// creation of a root step.
func newRun(ctx context.Context, rec Receiver, taskId, taskName string, props *RunProperties) context.Context {
	return newRunWithParent(ctx, rec, taskId, taskName, "", "", props)
}

func newRunWithParent(ctx context.Context, rec Receiver, taskId, taskName, parentStepID, stepID string, props *RunProperties) context.Context {
	r := &run{
		receiver: rec,
		taskId:   taskId,
	}
	execRun := exec.GetRunFn(ctx)
	ctx = context.WithValue(ctx, contextKey, &Context{
		run:     r,
		execRun: execRun,
	})
	ctx = execCtx(ctx)
	env := exec.MergeEnv(os.Environ(), BaseEnv)
	if parentStepID != "" {
		if stepID == "" {
			stepID = uuid.New().String()
		}
		r.send(&Message{
			Type: MsgType_RunStarted,
			Run:  props,
		})
		ctx = newStep(ctx, stepID, &StepProperties{Id: parentStepID}, Props(taskName).Env(env))
	} else if wrappedStepID, ok := os.LookupEnv(EnvVarWrappedStepID); ok {
		// We don't send a RUN_STARTED message, or a STEP_STARTED message for
		// the root step, because we want all of the steps for this task driver
		// to nest under the step given by the environment variable. Instead,
		// set up a context which uses the wrapped step ID.
		rootProps := &StepProperties{
			Id:      wrappedStepID,
			Name:    taskName,
			Environ: env,
		}
		ctx = withChildCtx(ctx, &Context{
			step: rootProps,
		})
		// ReportReceiver needs a root step for its tree structure. Send a
		// message to any ReportReceivers (but not to any others) to create the
		// root step.
		msg := &Message{
			Type:   MsgType_StepStarted,
			StepId: StepIDRoot,
			Step:   rootProps,
		}
		var sendMsg func(Receiver)
		sendMsg = func(rec Receiver) {
			if multi, ok := rec.(MultiReceiver); ok {
				for _, elem := range multi {
					sendMsg(elem)
				}
			} else if report, ok := rec.(*ReportReceiver); ok {
				_ = report.HandleMessage(msg)
			}
		}
		sendMsg(rec)
	} else {
		r.send(&Message{
			Type: MsgType_RunStarted,
			Run:  props,
		})
		ctx = newStep(ctx, StepIDRoot, nil, Props(taskName).Env(env))
	}

	return ctx
}

// Send the given message to the receiver. Does not return an error, even if
// sending fails.
func (r *run) send(msg *Message) {
	msg.ID = uuid.New().String()
	msg.TaskId = r.taskId
	msg.Timestamp = time.Now().UTC()
	if err := msg.Validate(); err != nil {
		sklog.Error(err)
	}
	if err := r.receiver.HandleMessage(msg); err != nil {
		// Just log the error but don't return it.
		// TODO(borenet): How do we handle this?
		sklog.Error(err)
	}
}

// Send a Message indicating that a new step has started.
func (r *run) Start(props *StepProperties) {
	props.Index = int(atomic.AddInt64(&r.stepCounter, 1))
	msg := &Message{
		Type:   MsgType_StepStarted,
		StepId: props.Id,
		Step:   props,
	}
	r.send(msg)
}

// Send a Message with additional data for the current step.
func (r *run) AddStepData(id string, typ DataType, d interface{}) {
	msg := &Message{
		Type:     MsgType_StepData,
		StepId:   id,
		Data:     d,
		DataType: typ,
	}
	r.send(msg)
}

// Send a Message indicating that the current step has failed with the given
// error.
func (r *run) Failed(id string, err error) {
	msg := &Message{
		StepId: id,
		Error:  err.Error(),
	}
	if IsInfraError(err) {
		msg.Type = MsgType_StepException
	} else {
		msg.Type = MsgType_StepFailed
	}
	r.send(msg)
}

// Send a Message indicating that the current step has finished.
func (r *run) Finish(id string) {
	msg := &Message{
		Type:   MsgType_StepFinished,
		StepId: id,
	}
	r.send(msg)
}

// cbWriter is a wrapper around an io.Writer which runs a callback on the first
// call to Write().
type cbWriter struct {
	w  io.Writer
	cb func()
}

// See documentation for io.Writer interface.
func (w *cbWriter) Write(b []byte) (int, error) {
	if w.cb != nil {
		w.cb()
		w.cb = nil
	}
	return w.w.Write(b)
}

// Open a log stream.
func (r *run) LogStream(stepId, logName string, severity Severity) io.Writer {
	logId := uuid.New().String() // TODO(borenet): Come up with a better ID.
	w, err := r.receiver.LogStream(stepId, logId, severity)
	if err != nil {
		panic(err)
	}

	// Wrap the io.Writer with a cbWrite so that we only send step data for
	// log streams which are actually used.
	return &cbWriter{
		w: w,
		cb: func() {
			// Emit step data for the log stream.
			r.AddStepData(stepId, DataType_Log, &LogData{
				Name:     logName,
				Id:       logId,
				Severity: severity.String(),
			})
		},
	}
}

// Close the run.
func (r *run) Close() error {
	return r.receiver.Close()
}
