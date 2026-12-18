// Copyright 2017 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package state_machine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/config"
	"go.skia.org/infra/autoroll/go/modes"
	"go.skia.org/infra/autoroll/go/notifier"
	"go.skia.org/infra/autoroll/go/revision"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/gcs"
	"go.skia.org/infra/go/gcs/mem_gcsclient"
)

const (
	gcsPrefix = "test-roller"
)

// A completely mocked implementation of RollCLImpl.
type TestRollCLImpl struct {
	t            *testing.T
	attempt      int
	attemptStart time.Time
	closedStatus string
	closedMsg    string
	isDryRun     bool
	isCommitted  bool
	normalResult string
	dryRunResult string
	rollingFrom  *revision.Revision
	rollingTo    *revision.Revision
}

// Return a TestRollCLImpl instance.
func NewTestRollCLImpl(t *testing.T, rollingTo *revision.Revision, isDryRun bool) *TestRollCLImpl {
	return &TestRollCLImpl{
		t:         t,
		isDryRun:  isDryRun,
		rollingTo: rollingTo,
	}
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) AddComment(context.Context, string) error {
	return nil
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) Attempt() int {
	return r.attempt
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) AttemptStart() time.Time {
	return r.attemptStart
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) Close(ctx context.Context, status, msg string) error {
	r.closedStatus = status
	r.closedMsg = msg
	return nil
}

// Assert that we closed the CL with the given status.
func (r *TestRollCLImpl) AssertClosed(status string) {
	require.Equal(r.t, status, r.closedStatus)
}

// See documentation for state_machine.RollCLImpl interface.
func (r *TestRollCLImpl) IsClosed() bool {
	return r.closedStatus != ""
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsFinished() bool {
	return r.normalResult != ""
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsSuccess() bool {
	return r.normalResult == "SUCCESS"
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsDryRunFinished() bool {
	return r.dryRunResult != ""
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsDryRunSuccess() bool {
	return r.dryRunResult == "SUCCESS"
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsManual() bool {
	return false
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IssueID() string {
	return "0"
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IssueURL() string {
	return "http://codereview/123"
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) Result() string {
	return autoroll.ROLL_RESULT_SUCCESS
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) RollingFrom() *revision.Revision {
	return r.rollingFrom
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) RollingTo() *revision.Revision {
	return r.rollingTo
}

// Mark the roll as a success.
func (r *TestRollCLImpl) SetSucceeded() {
	r.isCommitted = true
	r.normalResult = "SUCCESS"
	r.closedStatus = autoroll.ROLL_RESULT_SUCCESS
}

// Mark the roll as a failure.
func (r *TestRollCLImpl) SetFailed() {
	r.normalResult = "FAILED"
}

// Mark the roll as a success.
func (r *TestRollCLImpl) SetDryRunSucceeded() {
	r.dryRunResult = "SUCCESS"
}

// Mark the roll as a failure.
func (r *TestRollCLImpl) SetDryRunFailed() {
	r.dryRunResult = "FAILED"
}

// Clear the mocked roll results.
func (r *TestRollCLImpl) ClearResult() {
	r.normalResult = ""
	r.dryRunResult = ""
}

// Mark the roll as committed.
func (r *TestRollCLImpl) SetCommitted() {
	r.isCommitted = true
	r.closedStatus = autoroll.ROLL_RESULT_SUCCESS
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) IsCommitted() bool {
	return r.isCommitted
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) SwitchToDryRun(ctx context.Context) error {
	r.isDryRun = true
	return nil
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) SwitchToNormal(ctx context.Context) error {
	r.isDryRun = false
	return nil
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) RemoveFromCQ(ctx context.Context) error {
	return nil
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) RetryDryRun(ctx context.Context) error {
	r.isDryRun = true
	r.dryRunResult = ""
	r.attempt++
	r.attemptStart = time.Now()
	return nil
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) RetryCQ(ctx context.Context) error {
	r.isDryRun = false
	r.normalResult = ""
	r.attempt++
	r.attemptStart = time.Now()
	return nil
}

// Assert that the roll is in dry run mode.
func (r *TestRollCLImpl) AssertDryRun() {
	require.True(r.t, r.isDryRun)
}

// Assert that the roll is not in dry run mode.
func (r *TestRollCLImpl) AssertNotDryRun() {
	require.False(r.t, r.isDryRun)
}

// See documentation for RollCLImpl.
func (r *TestRollCLImpl) Update(ctx context.Context) error {
	return nil
}

// A completely mocked implementation of AutoRollerImpl. Allows setting results
// for every member function.
type TestAutoRollerImpl struct {
	t *testing.T

	createNewRollResult *TestRollCLImpl
	createNewRollError  error
	onUploadNewRoll     func()

	failureThrottle *Throttler

	getActiveRollResult *TestRollCLImpl

	getCurrentRevResult *revision.Revision
	getCurrentRevError  error

	getNextRollRevResult *revision.Revision
	getNextRollRevError  error

	getModeResult         modes.Mode
	rolledPast            map[string]bool
	safetyThrottle        *Throttler
	uploadFailureThrottle *Throttler
	cleanupThrottle       *Throttler
	successThrottle       *Throttler
	dryRunSuccessThrottle *Throttler
	updateError           error

	rollWindowOpen bool

	// This is in chronological order and needs to be reversed before returning
	// it from GetLastNRollRevs.
	rollingToHistory []string

	// These can be overridden for testing.
	maxRollCLsToSameRevision int
	maxRollCQAttempts        int

	requestedCleanup    bool
	requestCleanupError error
}

// Return a TestAutoRollerImpl instance.
func NewTestAutoRollerImpl(t *testing.T, ctx context.Context, gcsClient gcs.GCSClient) *TestAutoRollerImpl {
	failureThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	safetyThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	cleanupThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	successThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	dryRunSuccessThrottle, err := NewThrottler(ctx, gcsClient, "", time.Duration(0), 0)
	require.NoError(t, err)
	return &TestAutoRollerImpl{
		t:                     t,
		failureThrottle:       failureThrottle,
		getModeResult:         modes.ModeRunning,
		rolledPast:            map[string]bool{},
		safetyThrottle:        safetyThrottle,
		uploadFailureThrottle: uploadFailureThrottle,
		cleanupThrottle:       cleanupThrottle,
		successThrottle:       successThrottle,
		dryRunSuccessThrottle: dryRunSuccessThrottle,
		rollWindowOpen:        true,
	}
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) UploadNewRoll(ctx context.Context, from, to *revision.Revision, dryRun bool) (RollCLImpl, error) {
	if r.onUploadNewRoll != nil {
		r.onUploadNewRoll()
	}
	if r.createNewRollError != nil {
		return nil, r.createNewRollError
	}
	r.getActiveRollResult = r.createNewRollResult
	if r.getActiveRollResult == nil {
		r.getActiveRollResult = NewTestRollCLImpl(r.t, to, dryRun)
	}
	r.createNewRollResult = nil
	r.rollingToHistory = append(r.rollingToHistory, to.Id)
	return r.getActiveRollResult, nil
}

// Set the result of UploadNewRoll. If this is not called before UploadNewRoll,
// an empty TestRollCLImpl will be used.
func (r *TestAutoRollerImpl) SetUploadNewRollResult(roll *TestRollCLImpl, err error) {
	r.createNewRollResult = roll
	r.createNewRollError = err
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) GetActiveRoll() RollCLImpl {
	// Return raw nil if r.getActiveRollResult is nil. This prevents breaks
	// because we check whether `AutoRollerImpl.GetActiveRoll() == nil`
	// is true in the state machine; simply `return r.getActiveRollResult`
	// would return a RollCLImpl interface instance which contains nil,
	// as opposed to nil itself, and the equality check would return false.
	if r.getActiveRollResult == nil {
		return nil
	}
	return r.getActiveRollResult
}

// Set the result of GetActiveRoll. Note that the active roll is automatically
// set during UploadNewRoll so this should only be needed for initial setup or
// when setting an error to be returned.
func (r *TestAutoRollerImpl) SetActiveRoll(roll *TestRollCLImpl) {
	r.getActiveRollResult = roll
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) GetCurrentRev() *revision.Revision {
	return r.getCurrentRevResult
}

// Set the result of GetCurrentRev.
func (r *TestAutoRollerImpl) SetCurrentRev(rev string) {
	r.getCurrentRevResult = &revision.Revision{Id: rev}
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) GetNextRollRev() *revision.Revision {
	return r.getNextRollRevResult
}

// Set the result of GetNextRollRev.
func (r *TestAutoRollerImpl) SetNextRollRev(rev string) {
	r.getNextRollRevResult = &revision.Revision{Id: rev}
}

// See documentation for GetRevisionsInRoll.
func (r *TestAutoRollerImpl) GetRevisionsInRoll(ctx context.Context, roll RollCLImpl) []*revision.Revision {
	return []*revision.Revision{roll.RollingTo()}
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) GetLastNRollRevs(n int) []string {
	rv := make([]string, 0, n)
	for i := len(r.rollingToHistory) - 1; i >= 0; i-- {
		rv = append(rv, r.rollingToHistory[i])
		if len(rv) >= n {
			break
		}
	}
	return rv
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) GetMode() modes.Mode {
	return r.getModeResult
}

// Set the result of GetMode.
func (r *TestAutoRollerImpl) SetMode(ctx context.Context, mode modes.Mode) {
	r.getModeResult = mode
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) RolledPast(ctx context.Context, rev *revision.Revision) (bool, error) {
	rv, ok := r.rolledPast[rev.Id]
	require.True(r.t, ok)
	delete(r.rolledPast, rev.Id)
	return rv, nil
}

// Set the result of RolledPast.
func (r *TestAutoRollerImpl) SetRolledPast(rev string, result bool) {
	_, ok := r.rolledPast[rev]
	require.False(r.t, ok)
	r.rolledPast[rev] = result
}

// See documentation for AutoRollerImpl.
func (r *TestAutoRollerImpl) UpdateRepos(ctx context.Context) error {
	return r.updateError
}

// Set the error returned from Update.
func (r *TestAutoRollerImpl) SetUpdateError(err error) {
	r.updateError = err
}

// Return a Throttler indicating that we have failed to roll too many
// times within a time period.
func (r *TestAutoRollerImpl) FailureThrottle() *Throttler {
	return r.failureThrottle
}

// Return a Throttler indicating that we have attempted to upload too
// many CLs within a time period.
func (r *TestAutoRollerImpl) SafetyThrottle() *Throttler {
	return r.safetyThrottle
}

// Return a Throttler tracking consecutive CL upload failures within a time
// period (reset on successful upload).
func (r *TestAutoRollerImpl) UploadFailureThrottle() *Throttler {
	return r.uploadFailureThrottle
}

// Return a Throttler limiting how frequently the roller can automatically
// request local data cleanup (reset on successful upload).
func (r *TestAutoRollerImpl) CleanupThrottle() *Throttler {
	return r.cleanupThrottle
}

// Return a Throttler indicating whether we have successfully rolled too
// many times within a time period.
func (r *TestAutoRollerImpl) SuccessThrottle() *Throttler {
	return r.successThrottle
}

// Return a Throttler indicating whether we have too recently completed a
// dry run successfully.
func (r *TestAutoRollerImpl) DryRunSuccessThrottle() *Throttler {
	return r.dryRunSuccessThrottle
}

// Return true if we're allowed to upload rolls.
func (r *TestAutoRollerImpl) InRollWindow(time.Time) bool {
	return r.rollWindowOpen
}

func (r *TestAutoRollerImpl) GetConfig() *config.Config {
	return &config.Config{
		MaxRollCqAttempts:        int32(r.maxRollCQAttempts),
		MaxRollClsToSameRevision: int32(r.maxRollCLsToSameRevision),
	}
}

func (r *TestAutoRollerImpl) RequestCleanup(ctx context.Context, reason string) error {
	if r.requestCleanupError != nil {
		return r.requestCleanupError
	}
	r.requestedCleanup = true
	return nil
}

// Assert that the StateMachine is in the given state.
func checkState(t *testing.T, sm *AutoRollStateMachine, wanted string) {
	require.Equal(t, wanted, sm.Current())
}

// Perform a state transition and assert that we ended up in the given state.
func checkNextState(t *testing.T, sm *AutoRollStateMachine, wanted string) {
	require.NoError(t, sm.NextTransition(context.Background()))
	require.Equal(t, wanted, sm.Current())
}

// Shared setup.
func setup(t *testing.T) (context.Context, *AutoRollStateMachine, *TestAutoRollerImpl, gcs.GCSClient, func()) {

	ctx := context.Background()
	gcsClient := mem_gcsclient.New("test-bucket")
	rollerImpl := NewTestAutoRollerImpl(t, ctx, gcsClient)
	rollerImpl.SetNextRollRev("HEAD")
	rollerImpl.SetCurrentRev("HEAD")
	n, err := notifier.New(ctx, "fake", "fake", "fake", nil, nil, nil, nil)
	require.NoError(t, err)
	sm, err := New(ctx, rollerImpl, n, gcsClient, "test-roller")
	require.NoError(t, err)
	return ctx, sm, rollerImpl, gcsClient, func() {}
}

func TestNormal(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	failureThrottle, err := NewThrottler(ctx, gcsClient, "fail_counter", time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	checkState(t, sm, S_NORMAL_IDLE)

	// Ensure that we stay idle.
	checkNextState(t, sm, S_NORMAL_IDLE)

	// Create a new roll.
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()

	// Still active.
	checkNextState(t, sm, S_NORMAL_ACTIVE)

	// Roll finished successfully.
	roll.SetSucceeded()
	rev := r.GetNextRollRev()
	r.SetCurrentRev(rev.Id)
	checkNextState(t, sm, S_NORMAL_SUCCESS)
	r.SetRolledPast("HEAD+1", true)
	checkNextState(t, sm, S_NORMAL_IDLE)

	// Ensure that we stay idle.
	checkNextState(t, sm, S_NORMAL_IDLE)

	// Create a new roll.
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_ACTIVE)

	// This one failed, but there's no new commit. Ensure that we retry
	// the active CL after a wait.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	// Should stay throttled.
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	// We still have to respect mode changes.
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertDryRun()
	r.SetMode(ctx, modes.ModeRunning)
	require.NoError(t, roll.RetryCQ(ctx))
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	// Someone might forcibly submit the CL while we're throttled.
	roll.SetSucceeded()
	r.SetRolledPast("HEAD+2", true)
	r.SetNextRollRev("HEAD+3")
	checkNextState(t, sm, S_NORMAL_SUCCESS)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)

	// Hack the timer to fake that the throttling has expired, then ensure
	// that we retry the CQ.
	counterFile := "fail_counter"
	require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
	failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	uploaded := r.GetActiveRoll()
	require.Equal(t, roll, uploaded)

	// Failed again, and now there's a new commit. Ensure that we exit
	// failure-throttling, close the active CL and upload another.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	r.SetNextRollRev("HEAD+4")
	checkNextState(t, sm, S_NORMAL_IDLE)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	uploaded = r.GetActiveRoll()
	require.NotEqual(t, roll, uploaded)

	// Failed yet again, with yet another new commit. Ensure that we close
	// the active CL and upload another, without failure-throttling.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetFailed()
	r.SetNextRollRev("HEAD+5")
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_IDLE)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	uploaded = r.GetActiveRoll()
	require.NotEqual(t, roll, uploaded)

	// Roll succeeded.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()
	roll.SetSucceeded()
	r.SetCurrentRev(r.GetNextRollRev().Id)
	checkNextState(t, sm, S_NORMAL_SUCCESS)
	r.SetRolledPast("HEAD+5", true)
	checkNextState(t, sm, S_NORMAL_IDLE)

	// Upload a new roll, which fails. Ensure that we can stop the roller
	// from the throttled state.
	r.SetNextRollRev("HEAD+6")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
	// We don't reopen the CL and go back to throttled state in this case.
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)

	// Close the roll window.
	r.rollWindowOpen = false
	checkNextState(t, sm, S_NORMAL_WAIT_FOR_WINDOW)
	checkNextState(t, sm, S_NORMAL_WAIT_FOR_WINDOW)
	r.rollWindowOpen = true
	checkNextState(t, sm, S_NORMAL_IDLE)
}

func TestDryRun(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	failureThrottle, err := NewThrottler(ctx, gcsClient, "fail_counter", time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	// Switch to dry run.
	r.SetCurrentRev("HEAD")
	r.SetNextRollRev("HEAD")
	checkState(t, sm, S_NORMAL_IDLE)
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)

	// Create a new roll.
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)

	// Still active.
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertDryRun()

	// Roll finished successfully, leave it open for a bit.
	roll.SetDryRunSucceeded()
	checkNextState(t, sm, S_DRY_RUN_SUCCESS)
	checkNextState(t, sm, S_DRY_RUN_SUCCESS_LEAVING_OPEN)
	checkNextState(t, sm, S_DRY_RUN_SUCCESS_LEAVING_OPEN)
	checkNextState(t, sm, S_DRY_RUN_SUCCESS_LEAVING_OPEN)

	// A new commit landed. Assert that we closed the CL, upload another.
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	roll.AssertClosed(autoroll.ROLL_RESULT_DRY_RUN_SUCCESS)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)

	// This one failed, but there's no new commit. Ensure that we retry
	// the active CL after a wait.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertDryRun()
	roll.SetDryRunFailed()
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	// Should stay throttled.
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	// We still have to respect mode changes.
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll.SetFailed()
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	// Someone might forcibly submit the CL while we're throttled.
	roll.SetSucceeded()
	r.SetRolledPast("HEAD+2", true)
	r.SetNextRollRev("HEAD+3")
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetDryRunFailed()
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	// Hack the timer to fake that the throttling has expired, then ensure
	// that we retry the CQ.
	counterFile := "fail_counter"
	require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
	failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	uploaded := r.GetActiveRoll()
	require.Equal(t, roll, uploaded)

	// Failed again, and now there's a new commit. Ensure that we exit
	// failure-throttling, close the active CL and upload another.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertDryRun()
	roll.SetDryRunFailed()
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	r.SetNextRollRev("HEAD+4")
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	roll.AssertClosed(autoroll.ROLL_RESULT_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	uploaded = r.GetActiveRoll()
	require.NotEqual(t, roll, uploaded)

	// Failed yet again, with yet another new commit. Ensure that we close
	// the active CL and upload another, without failure-throttling.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetDryRunFailed()
	r.SetNextRollRev("HEAD+5")
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	roll.AssertClosed(autoroll.ROLL_RESULT_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	uploaded = r.GetActiveRoll()
	require.NotEqual(t, roll, uploaded)

	// This one failed too. Ensure that we can stop the roller from the
	// throttled state.
	uploaded.(*TestRollCLImpl).SetDryRunFailed()
	checkNextState(t, sm, S_DRY_RUN_FAILURE)
	checkNextState(t, sm, S_DRY_RUN_FAILURE_THROTTLED)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	roll.AssertClosed(autoroll.ROLL_RESULT_DRY_RUN_FAILURE)
	// We don't reopen the CL and go back to throttled state in this case.
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)

	// Close the roll window. In dry run mode we ignore the window.
	r.rollWindowOpen = false
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	r.rollWindowOpen = true
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)

	// Somebody landed the CL.
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetCommitted()
	r.SetRolledPast(roll.RollingTo().Id, true)
	checkNextState(t, sm, S_NORMAL_SUCCESS)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_DRY_RUN_IDLE)

	// Somebody abandoned the CL.
	r.SetNextRollRev("HEAD+6")
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	require.NoError(t, roll.SwitchToNormal(ctx))
	roll.SetFailed()
	require.NoError(t, roll.Close(ctx, autoroll.ROLL_RESULT_FAILURE, "abandoned"))
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_DRY_RUN_IDLE)

	// Test dry run success throttle.
	dryRunSuccessThrottle, err := NewThrottler(ctx, gcsClient, "dry_run_success_counter", time.Hour, 1)
	require.NoError(t, err)
	r.dryRunSuccessThrottle = dryRunSuccessThrottle
	r.SetNextRollRev("HEAD+7")
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetDryRunSucceeded()
	checkNextState(t, sm, S_DRY_RUN_SUCCESS)
	checkNextState(t, sm, S_DRY_RUN_SUCCESS_LEAVING_OPEN)
	// A new commit landed, but we don't close the CL.
	r.SetNextRollRev("HEAD+8")
	checkNextState(t, sm, S_DRY_RUN_SUCCESS_LEAVING_OPEN)
	// Forcibly unthrottle.
	require.NoError(t, gcsClient.DeleteFile(ctx, "dry_run_success_counter"))
}

func TestNormalToDryRun(t *testing.T) {
	ctx, sm, r, _, cleanup := setup(t)
	defer cleanup()

	// Upload a roll and switch it in and out of dry run mode.
	checkState(t, sm, S_NORMAL_IDLE)
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	roll.AssertNotDryRun()
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll.AssertDryRun()
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll.AssertNotDryRun()
}

func TestStopped(t *testing.T) {
	ctx, sm, r, _, cleanup := setup(t)
	defer cleanup()

	// Switch in and out of stopped mode.
	checkState(t, sm, S_NORMAL_IDLE)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	checkNextState(t, sm, S_STOPPED)
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)

	r.SetNextRollRev("HEAD+1")
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
}

func testSafetyThrottle(t *testing.T, mode modes.Mode, attemptCount int64, period time.Duration) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	safetyThrottle, err := NewThrottler(ctx, gcsClient, "attempt_counter", period, attemptCount)
	require.NoError(t, err)
	r.safetyThrottle = safetyThrottle
	uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "upload_failure_counter", period, attemptCount)
	require.NoError(t, err)
	r.uploadFailureThrottle = uploadFailureThrottle

	// Upload a bunch of CLs, fail fast until we're throttled.
	checkState(t, sm, S_NORMAL_IDLE)
	r.SetMode(ctx, mode)
	require.NoError(t, sm.NextTransition(ctx))
	n := 1
	r.SetNextRollRev(fmt.Sprintf("HEAD+%d", n))
	for i := int64(0); i < attemptCount; i++ {
		require.NoError(t, sm.NextTransition(ctx))
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		n++
		r.SetNextRollRev(fmt.Sprintf("HEAD+%d", n))
		if mode == modes.ModeDryRun {
			roll.SetDryRunFailed()
		} else {
			roll.SetFailed()
		}
		require.NoError(t, sm.NextTransition(ctx))
		require.NoError(t, sm.NextTransition(ctx))
		if mode == modes.ModeDryRun {
			roll.AssertClosed(autoroll.ROLL_RESULT_DRY_RUN_FAILURE)
		} else {
			roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
		}
	}
	// Now we should be throttled.
	throttled := S_NORMAL_SAFETY_THROTTLED
	if mode == modes.ModeDryRun {
		throttled = S_DRY_RUN_SAFETY_THROTTLED
	}
	checkNextState(t, sm, throttled)

	// All CL uploads succeeded and only CQ failed, so cleanup should not be
	// requested.
	require.False(t, r.requestedCleanup)

	// Make sure we stay throttled.
	checkNextState(t, sm, throttled)

	// Make sure we get unthrottled when it's time.

	// Rather than waiting for the time window to pass, create a new
	// Throttler to fake it, assuming that the counter works as
	// it should.
	safetyThrottle, err = NewThrottler(ctx, gcsClient, "attempt_counter2", period, attemptCount)
	require.NoError(t, err)
	r.safetyThrottle = safetyThrottle
	require.Equal(t, throttled, sm.Current())
	idle := S_NORMAL_IDLE
	if mode == modes.ModeDryRun {
		idle = S_DRY_RUN_IDLE
	}
	checkNextState(t, sm, idle)
}

func testSafetyThrottleUploadFailures(t *testing.T, mode modes.Mode, attemptCount int64, period time.Duration) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	safetyThrottle, err := NewThrottler(ctx, gcsClient, "attempt_counter", period, attemptCount)
	require.NoError(t, err)
	r.safetyThrottle = safetyThrottle
	uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "upload_failure_counter", period, attemptCount)
	require.NoError(t, err)
	r.uploadFailureThrottle = uploadFailureThrottle
	cleanupThrottle, err := NewThrottler(ctx, gcsClient, "cleanup_counter", 24*time.Hour, 1)
	require.NoError(t, err)
	r.cleanupThrottle = cleanupThrottle

	checkState(t, sm, S_NORMAL_IDLE)
	r.SetMode(ctx, mode)
	require.NoError(t, sm.NextTransition(ctx))
	idle := S_NORMAL_IDLE
	active := S_NORMAL_ACTIVE
	failure := S_NORMAL_FAILURE
	throttled := S_NORMAL_SAFETY_THROTTLED
	if mode == modes.ModeDryRun {
		idle = S_DRY_RUN_IDLE
		active = S_DRY_RUN_ACTIVE
		failure = S_DRY_RUN_FAILURE
		throttled = S_DRY_RUN_SAFETY_THROTTLED
	}
	checkState(t, sm, idle)

	r.SetNextRollRev("HEAD+1")
	r.SetUploadNewRollResult(nil, errors.New("upload failed"))
	for i := int64(0); i < attemptCount; i++ {
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		checkState(t, sm, idle)
	}

	// If RequestCleanup fails, the transition fails without incrementing
	// CleanupThrottle or resetting UploadFailureThrottle so a subsequent retry
	// still requests cleanup.
	r.requestCleanupError = errors.New("cleanup db error")
	require.ErrorContains(t, sm.NextTransition(ctx), "cleanup db error")
	checkState(t, sm, idle)
	require.False(t, r.requestedCleanup)
	require.False(t, r.cleanupThrottle.IsThrottled())

	r.requestCleanupError = nil
	checkNextState(t, sm, throttled)
	require.True(t, r.requestedCleanup)
	require.False(t, r.uploadFailureThrottle.IsThrottled())
	require.True(t, r.cleanupThrottle.IsThrottled())

	// After the safety throttle expires, another full streak of upload failures
	// should NOT request cleanup again while CleanupThrottle is active, though
	// UploadFailureThrottle should still reset.
	r.requestedCleanup = false
	require.NoError(t, r.safetyThrottle.Reset(ctx))
	checkNextState(t, sm, idle)
	for i := int64(0); i < attemptCount; i++ {
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		checkState(t, sm, idle)
	}
	checkNextState(t, sm, throttled)
	require.False(t, r.requestedCleanup)
	require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
	require.True(t, r.cleanupThrottle.IsThrottled())

	// A successful upload resets CleanupThrottle so future upload-failure
	// streaks can request cleanup again.
	require.NoError(t, r.safetyThrottle.Reset(ctx))
	checkNextState(t, sm, idle)
	r.SetUploadNewRollResult(nil, nil)
	checkNextState(t, sm, active)
	require.Equal(t, int64(0), r.cleanupThrottle.Get())
	require.False(t, r.cleanupThrottle.IsThrottled())
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	r.SetNextRollRev("HEAD+2")
	if mode == modes.ModeDryRun {
		roll.SetDryRunFailed()
	} else {
		roll.SetFailed()
	}
	checkNextState(t, sm, failure)
	checkNextState(t, sm, idle)

	// Simulate all but one attempt timestamp still being in the sliding window
	// (rather than advancing a mock clock): after unthrottling, a single upload
	// failure re-throttles SafetyThrottle but should not request another cleanup
	// until UploadFailureThrottle reaches its full threshold again.
	r.requestedCleanup = false
	r.SetUploadNewRollResult(nil, errors.New("upload failed"))
	safetyThrottle, err = NewThrottler(ctx, gcsClient, "attempt_counter_sliding", period, attemptCount)
	require.NoError(t, err)
	for i := int64(0); i < attemptCount-1; i++ {
		require.NoError(t, safetyThrottle.Inc(ctx))
	}
	r.safetyThrottle = safetyThrottle
	require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
	checkState(t, sm, idle)
	checkNextState(t, sm, throttled)
	require.False(t, r.requestedCleanup)
	require.False(t, r.cleanupThrottle.IsThrottled())

	// Now expire safetyThrottle and fail a full streak again; because the
	// earlier successful upload reset CleanupThrottle, cleanup is requested.
	require.NoError(t, r.safetyThrottle.Reset(ctx))
	require.NoError(t, r.uploadFailureThrottle.Reset(ctx))
	checkNextState(t, sm, idle)
	for i := int64(0); i < attemptCount; i++ {
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		checkState(t, sm, idle)
	}
	checkNextState(t, sm, throttled)
	require.True(t, r.requestedCleanup)
	require.True(t, r.cleanupThrottle.IsThrottled())
}

func TestSafetyThrottle(t *testing.T) {
	testSafetyThrottle(t, modes.ModeRunning, 3, 30*time.Minute)
}

func TestSafetyThrottleDryRun(t *testing.T) {
	testSafetyThrottle(t, modes.ModeDryRun, 3, 30*time.Minute)
}

func TestSafetyThrottleUploadFailures(t *testing.T) {
	testSafetyThrottleUploadFailures(t, modes.ModeRunning, 3, 30*time.Minute)
}

func TestSafetyThrottleUploadFailuresDryRun(t *testing.T) {
	testSafetyThrottleUploadFailures(t, modes.ModeDryRun, 3, 30*time.Minute)
}

func TestSafetyThrottleMixedUploadAndCQFailures(t *testing.T) {
	t.Run("CQFailuresThenSingleUploadFailure", func(t *testing.T) {
		ctx, sm, r, gcsClient, cleanup := setup(t)
		defer cleanup()

		safetyThrottle, err := NewThrottler(ctx, gcsClient, "attempt_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.safetyThrottle = safetyThrottle
		uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "upload_failure_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.uploadFailureThrottle = uploadFailureThrottle

		// Two successful uploads whose CQ fails quickly.
		for i := 1; i <= 2; i++ {
			r.SetNextRollRev(fmt.Sprintf("HEAD+%d", i))
			checkNextState(t, sm, S_NORMAL_ACTIVE)
			roll := r.GetActiveRoll().(*TestRollCLImpl)
			r.SetNextRollRev(fmt.Sprintf("HEAD+%d", i+1))
			roll.SetFailed()
			checkNextState(t, sm, S_NORMAL_FAILURE)
			checkNextState(t, sm, S_NORMAL_IDLE)
		}

		// Followed by a single upload failure that trips the safety throttle.
		r.SetUploadNewRollResult(nil, errors.New("transient upload error"))
		require.ErrorContains(t, sm.NextTransition(ctx), "transient upload error")
		checkState(t, sm, S_NORMAL_IDLE)
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.False(t, r.requestedCleanup)
	})

	t.Run("UploadFailureThenCQFailures", func(t *testing.T) {
		ctx, sm, r, gcsClient, cleanup := setup(t)
		defer cleanup()

		safetyThrottle, err := NewThrottler(ctx, gcsClient, "attempt_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.safetyThrottle = safetyThrottle
		uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "upload_failure_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.uploadFailureThrottle = uploadFailureThrottle

		// One upload failure, followed by two successful uploads that fail CQ.
		r.SetNextRollRev("HEAD+1")
		r.SetUploadNewRollResult(nil, errors.New("transient upload error"))
		require.ErrorContains(t, sm.NextTransition(ctx), "transient upload error")
		checkState(t, sm, S_NORMAL_IDLE)
		require.Equal(t, int64(1), r.uploadFailureThrottle.Get())

		r.SetUploadNewRollResult(nil, nil)
		for i := 1; i <= 2; i++ {
			r.SetNextRollRev(fmt.Sprintf("HEAD+%d", i))
			checkNextState(t, sm, S_NORMAL_ACTIVE)
			require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
			roll := r.GetActiveRoll().(*TestRollCLImpl)
			r.SetNextRollRev(fmt.Sprintf("HEAD+%d", i+1))
			roll.SetFailed()
			checkNextState(t, sm, S_NORMAL_FAILURE)
			checkNextState(t, sm, S_NORMAL_IDLE)
		}

		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.False(t, r.requestedCleanup)
	})

	t.Run("ResetOnSuccessPreventsCleanupOnNonConsecutiveFailures", func(t *testing.T) {
		ctx, sm, r, gcsClient, cleanup := setup(t)
		defer cleanup()

		safetyThrottle, err := NewThrottler(ctx, gcsClient, "attempt_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.safetyThrottle = safetyThrottle
		uploadFailureThrottle, err := NewThrottler(ctx, gcsClient, "upload_failure_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.uploadFailureThrottle = uploadFailureThrottle

		// Two upload failures, then one successful upload (which must reset the
		// failure counter) whose CQ fails.
		r.SetNextRollRev("HEAD+1")
		r.SetUploadNewRollResult(nil, errors.New("upload error"))
		require.ErrorContains(t, sm.NextTransition(ctx), "upload error")
		require.ErrorContains(t, sm.NextTransition(ctx), "upload error")
		require.Equal(t, int64(2), r.uploadFailureThrottle.Get())

		r.SetUploadNewRollResult(nil, nil)
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		r.SetNextRollRev("HEAD+2")
		roll.SetFailed()
		checkNextState(t, sm, S_NORMAL_FAILURE)
		checkNextState(t, sm, S_NORMAL_IDLE)
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.False(t, r.requestedCleanup)

		// Simulate one attempt expiring from the safety throttle sliding window
		// (2 remaining), then a third non-consecutive upload failure. Without
		// the reset on success, UploadFailureThrottle would reach 3 and request
		// cleanup here.
		safetyThrottle, err = NewThrottler(ctx, gcsClient, "attempt_counter_sliding", 30*time.Minute, 3)
		require.NoError(t, err)
		require.NoError(t, safetyThrottle.Inc(ctx))
		require.NoError(t, safetyThrottle.Inc(ctx))
		r.safetyThrottle = safetyThrottle
		checkNextState(t, sm, S_NORMAL_IDLE)

		r.SetUploadNewRollResult(nil, errors.New("upload error"))
		require.ErrorContains(t, sm.NextTransition(ctx), "upload error")
		require.Equal(t, int64(1), r.uploadFailureThrottle.Get())
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.False(t, r.requestedCleanup)
	})
}

func TestSafetyThrottleUploadFailuresPersistsAcrossReboot(t *testing.T) {
	newInstance := func(ctx context.Context, gcsClient gcs.GCSClient) (*AutoRollStateMachine, *TestAutoRollerImpl) {
		r := NewTestAutoRollerImpl(t, ctx, gcsClient)
		r.SetCurrentRev("HEAD")
		r.SetNextRollRev("HEAD+1")
		var err error
		r.safetyThrottle, err = NewThrottler(ctx, gcsClient, gcsPrefix+"/attempt_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.uploadFailureThrottle, err = NewThrottler(ctx, gcsClient, gcsPrefix+"/upload_failure_counter", 30*time.Minute, 3)
		require.NoError(t, err)
		r.cleanupThrottle, err = NewThrottler(ctx, gcsClient, gcsPrefix+"/cleanup_counter", 24*time.Hour, 1)
		require.NoError(t, err)
		n, err := notifier.New(ctx, "fake", "fake", "fake", nil, nil, nil, nil)
		require.NoError(t, err)
		sm, err := New(ctx, r, n, gcsClient, gcsPrefix)
		require.NoError(t, err)
		return sm, r
	}

	t.Run("MidStreakReboot", func(t *testing.T) {
		ctx := context.Background()
		gcsClient := mem_gcsclient.New("test-bucket")

		sm, r := newInstance(ctx, gcsClient)
		r.SetUploadNewRollResult(nil, errors.New("upload failed"))
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		checkState(t, sm, S_NORMAL_IDLE)

		// Simulate reboot: reload throttlers and state machine from GCS.
		sm, r = newInstance(ctx, gcsClient)
		r.SetUploadNewRollResult(nil, errors.New("upload failed"))
		require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
		checkState(t, sm, S_NORMAL_IDLE)

		// Simulate another reboot before entering S_NORMAL_SAFETY_THROTTLED.
		sm, r = newInstance(ctx, gcsClient)
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.True(t, r.requestedCleanup)
		require.True(t, r.cleanupThrottle.IsThrottled())
	})

	t.Run("CleanupThrottlePersistsAcrossReboot", func(t *testing.T) {
		ctx := context.Background()
		gcsClient := mem_gcsclient.New("test-bucket")

		sm, r := newInstance(ctx, gcsClient)
		r.SetUploadNewRollResult(nil, errors.New("upload failed"))
		for i := 0; i < 3; i++ {
			require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
			checkState(t, sm, S_NORMAL_IDLE)
		}
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.True(t, r.requestedCleanup)
		require.True(t, r.cleanupThrottle.IsThrottled())

		// Simulate cleanup + restart: reload all throttlers and state machine
		// from GCS, then let SafetyThrottle expire while CleanupThrottle stays
		// active.
		sm, r = newInstance(ctx, gcsClient)
		require.True(t, r.cleanupThrottle.IsThrottled())
		require.NoError(t, r.safetyThrottle.Reset(ctx))
		checkNextState(t, sm, S_NORMAL_IDLE)

		r.SetUploadNewRollResult(nil, errors.New("upload failed"))
		for i := 0; i < 3; i++ {
			require.ErrorContains(t, sm.NextTransition(ctx), "upload failed")
			checkState(t, sm, S_NORMAL_IDLE)
		}
		checkNextState(t, sm, S_NORMAL_SAFETY_THROTTLED)
		require.False(t, r.requestedCleanup)
		require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
		require.True(t, r.cleanupThrottle.IsThrottled())

		// A successful upload resets CleanupThrottle and persists the reset.
		require.NoError(t, r.safetyThrottle.Reset(ctx))
		checkNextState(t, sm, S_NORMAL_IDLE)
		r.SetUploadNewRollResult(nil, nil)
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		require.Equal(t, int64(0), r.cleanupThrottle.Get())

		sm, r = newInstance(ctx, gcsClient)
		require.False(t, r.cleanupThrottle.IsThrottled())
	})

	t.Run("NotIncrementedDuringSuccessfulUpload", func(t *testing.T) {
		ctx := context.Background()
		gcsClient := mem_gcsclient.New("test-bucket")

		sm, r := newInstance(ctx, gcsClient)
		uploadCalled := false
		r.onUploadNewRoll = func() {
			uploadCalled = true
			require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
		}
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		require.True(t, uploadCalled)
		require.Equal(t, int64(0), r.uploadFailureThrottle.Get())
	})
}

func TestPersistence(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	check := func() {
		n, err := notifier.New(ctx, "fake", "fake", "fake", nil, nil, nil, nil)
		require.NoError(t, err)
		sm2, err := New(ctx, r, n, gcsClient, gcsPrefix)
		require.NoError(t, err)
		require.Equal(t, sm.Current(), sm2.Current())
	}

	// Go through a series of transitions and verify that we get the same
	// state back from a duplicate state machine.
	check()
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	check()
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	check()
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_IDLE)
	check()
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	check()
}

func TestSuccessThrottle(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	counterFile := "success_counter"
	successThrottle, err := NewThrottler(ctx, gcsClient, counterFile, 30*time.Minute, 1)
	require.NoError(t, err)
	r.successThrottle = successThrottle

	checkNextState(t, sm, S_NORMAL_IDLE)
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	roll.SetSucceeded()
	checkNextState(t, sm, S_NORMAL_SUCCESS)
	r.SetRolledPast("HEAD+1", true)

	// We should've incremented the counter, which should put us in the
	// SUCCESS_THROTTLED state.
	checkNextState(t, sm, S_NORMAL_SUCCESS_THROTTLED)
	checkNextState(t, sm, S_NORMAL_SUCCESS_THROTTLED)
	// We should still respect switches to dry run in this state.
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	// And when we switch back we should still be throttled.
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_SUCCESS_THROTTLED)
	// Now, stop the roller, restart it, and ensure that we're still
	// throttled.
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_SUCCESS_THROTTLED)
	// This would continue for the next 30 minutes... Instead, we'll hack
	// the counter to pretend it timed out.
	require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
	successThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
	require.NoError(t, err)
	r.successThrottle = successThrottle
	checkNextState(t, sm, S_NORMAL_IDLE)
}

func TestNilCurrentRoll(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	// Verify that every state in the state machine handles a nil current
	// roll without crashing.
	states := sm.s.ListStates()
	require.Equal(t, 20, len(states))
	stateFile := "test-roller/state_machine"
	n, err := notifier.New(ctx, "fake", "fake", "fake", nil, nil, nil, nil)
	require.NoError(t, err)

	for _, state := range states {
		require.NoError(t, gcsClient.SetFileContents(ctx, stateFile, gcs.FILE_WRITE_OPTS_TEXT, []byte(state)))
		sm, err := New(ctx, r, n, gcsClient, "test-roller")
		require.NoError(t, err)
		require.Equal(t, state, sm.Current())
		require.True(t, r.GetActiveRoll() == nil) // As opposed to typed nil.
		require.NoError(t, sm.NextTransition(ctx))
	}
}

func TestAbandonAfterTooManyAttempts(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetFailed()
		checkNextState(t, sm, S_NORMAL_FAILURE)
		checkNextState(t, sm, expectedState)
	}

	for i := 0; i < sm.getMaxRollCQAttempts()-1; i++ {
		failCQ(S_NORMAL_FAILURE_THROTTLED)

		// Hack the timer to fake that the throttling has expired, then ensure
		// that we end up at the expected state.
		require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
		failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
		require.NoError(t, err)
		r.failureThrottle = failureThrottle
	}
	failCQ(S_NORMAL_IDLE)
}

func TestAbandonAfterTooManyAttemptsDryRun(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_DRY_RUN_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetDryRunFailed()
		checkNextState(t, sm, S_DRY_RUN_FAILURE)
		checkNextState(t, sm, expectedState)
	}

	for i := 0; i < sm.getMaxRollCQAttempts()-1; i++ {
		failCQ(S_DRY_RUN_FAILURE_THROTTLED)

		// Hack the timer to fake that the throttling has expired, then ensure
		// that we end up at the expected state.
		require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
		failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
		require.NoError(t, err)
		r.failureThrottle = failureThrottle
	}
	failCQ(S_DRY_RUN_IDLE)
}

func TestAbandonAfterTooManyAttempts_Custom(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	r.maxRollCQAttempts = 6
	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetFailed()
		checkNextState(t, sm, S_NORMAL_FAILURE)
		checkNextState(t, sm, expectedState)
	}

	for i := 0; i < r.maxRollCQAttempts-1; i++ {
		failCQ(S_NORMAL_FAILURE_THROTTLED)

		// Hack the timer to fake that the throttling has expired, then ensure
		// that we end up at the expected state.
		require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
		failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
		require.NoError(t, err)
		r.failureThrottle = failureThrottle
	}
	failCQ(S_NORMAL_IDLE)
}

func TestTooManyRollCLs(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetFailed()
		checkNextState(t, sm, S_NORMAL_FAILURE)
		checkNextState(t, sm, expectedState)
	}
	failCL := func() {
		for i := 0; i < sm.getMaxRollCQAttempts()-1; i++ {
			failCQ(S_NORMAL_FAILURE_THROTTLED)

			// Hack the timer to fake that the throttling has expired, then ensure
			// that we end up at the expected state.
			require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
			failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
			require.NoError(t, err)
			r.failureThrottle = failureThrottle
		}
		failCQ(S_NORMAL_IDLE)
	}

	for i := 0; i < sm.getMaxRollCLsToSameRevision(); i++ {
		failCL()
	}
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)

	// Verify that stopping or offline-ing the roller, or a manual roll landing
	// gets us out of this state.
	for i := 0; i < sm.getMaxRollCLsToSameRevision(); i++ {
		failCL()
	}
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetCurrentRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_IDLE)
}

func TestTooManyRollCLsDryRun(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_DRY_RUN_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetDryRunFailed()
		checkNextState(t, sm, S_DRY_RUN_FAILURE)
		checkNextState(t, sm, expectedState)
	}
	failCL := func() {
		for i := 0; i < sm.getMaxRollCQAttempts()-1; i++ {
			failCQ(S_DRY_RUN_FAILURE_THROTTLED)

			// Hack the timer to fake that the throttling has expired, then ensure
			// that we end up at the expected state.
			require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
			failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
			require.NoError(t, err)
			r.failureThrottle = failureThrottle
		}
		failCQ(S_DRY_RUN_IDLE)
	}

	for i := 0; i < sm.getMaxRollCLsToSameRevision(); i++ {
		failCL()
	}
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
}

func TestTooManyRollCLs_Custom(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()
	r.maxRollCLsToSameRevision = 6

	counterFile := "fail_counter"
	failureThrottle, err := NewThrottler(ctx, gcsClient, counterFile, time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	r.SetNextRollRev("HEAD+1")

	failCQ := func(expectedState string) {
		checkNextState(t, sm, S_NORMAL_ACTIVE)
		roll := r.GetActiveRoll().(*TestRollCLImpl)
		roll.SetFailed()
		checkNextState(t, sm, S_NORMAL_FAILURE)
		checkNextState(t, sm, expectedState)
	}
	failCL := func() {
		for i := 0; i < sm.getMaxRollCQAttempts()-1; i++ {
			failCQ(S_NORMAL_FAILURE_THROTTLED)

			// Hack the timer to fake that the throttling has expired, then ensure
			// that we end up at the expected state.
			require.NoError(t, gcsClient.DeleteFile(ctx, counterFile))
			failureThrottle, err = NewThrottler(ctx, gcsClient, counterFile, time.Minute, 1)
			require.NoError(t, err)
			r.failureThrottle = failureThrottle
		}
		failCQ(S_NORMAL_IDLE)
	}

	for i := 0; i < r.maxRollCLsToSameRevision; i++ {
		failCL()
	}
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetNextRollRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)

	// Verify that stopping or offline-ing the roller, or a manual roll landing
	// gets us out of this state.
	for i := 0; i < r.maxRollCLsToSameRevision; i++ {
		failCL()
	}
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_TOO_MANY_CLS)
	r.SetCurrentRev("HEAD+2")
	checkNextState(t, sm, S_NORMAL_IDLE)
}

func TestOffline(t *testing.T) {
	ctx, sm, r, _, cleanup := setup(t)
	defer cleanup()

	// Switch the roller in and out of offline mode.
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	checkNextState(t, sm, S_OFFLINE)
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	r.SetMode(ctx, modes.ModeStopped)
	checkNextState(t, sm, S_STOPPED)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)

	// Ensure that we close open CLs, just like we do in "stopped" mode.
	r.SetNextRollRev("HEAD+1")
	r.SetMode(ctx, modes.ModeRunning)
	checkNextState(t, sm, S_NORMAL_IDLE)
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
	r.SetMode(ctx, modes.ModeDryRun)
	checkNextState(t, sm, S_DRY_RUN_IDLE)
	checkNextState(t, sm, S_DRY_RUN_ACTIVE)
	roll = r.GetActiveRoll().(*TestRollCLImpl)
	r.SetMode(ctx, modes.ModeOffline)
	checkNextState(t, sm, S_OFFLINE)
	roll.AssertClosed(autoroll.ROLL_RESULT_FAILURE)
}

func TestNormal_FailureThrottled_CLRetried(t *testing.T) {
	ctx, sm, r, gcsClient, cleanup := setup(t)
	defer cleanup()

	failureThrottle, err := NewThrottler(ctx, gcsClient, "fail_counter", time.Hour, 1)
	require.NoError(t, err)
	r.failureThrottle = failureThrottle

	checkNextState(t, sm, S_NORMAL_IDLE)
	r.SetNextRollRev("HEAD+1")
	checkNextState(t, sm, S_NORMAL_ACTIVE)
	roll := r.GetActiveRoll().(*TestRollCLImpl)
	require.Equal(t, "HEAD+1", roll.rollingTo.Id)
	roll.SetFailed()
	checkNextState(t, sm, S_NORMAL_FAILURE)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	checkNextState(t, sm, S_NORMAL_FAILURE_THROTTLED)
	roll.ClearResult()
	require.False(t, roll.IsFinished())
	require.False(t, roll.IsSuccess())
	checkNextState(t, sm, S_NORMAL_ACTIVE)
}
