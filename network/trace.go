package network

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/mathutil"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/retry"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/trace"
	"gitlab.com/gitlab-org/gitlab-runner/log"
)

var (
	ErrInvalidPatchTraceResponse = errors.New("received invalid patch trace response")
	ErrInvalidUpdateJobResponse  = errors.New("received invalid job update response")
)

type clientJobTrace struct {
	log            logrus.FieldLogger
	client         common.Network
	config         common.RunnerConfig
	jobCredentials *common.JobCredentials
	id             int64
	cancelFunc     context.CancelFunc
	abortFunc      context.CancelFunc

	debugModeEnabled bool

	buffer *trace.Buffer

	lock     sync.RWMutex
	state    common.JobState
	finished chan bool
	// completed is set once the job's final status is known. Later writes
	// are dropped, so the job log GitLab receives matches the final update.
	completed bool

	failureReason                spec.JobFailureReason
	supportedFailureReasonMapper common.SupportedFailureReasonMapper

	sentTrace int
	sentTime  time.Time

	updateInterval        time.Duration
	forceSendInterval     time.Duration
	finalUpdateBackoffMax time.Duration
	maxTracePatchSize     int

	failuresCollector common.FailuresCollector
	exitCode          int

	environmentKey string

	finalUpdateRetryLimit int

	// finalUpdates, when set, sends the final job update in the background,
	// so the job's slot and worker are free while GitLab answers it with 202.
	finalUpdates *sync.WaitGroup
	// finalUpdateErrorLog logs a failed background final update.
	finalUpdateErrorLog logrus.FieldLogger
}

// Success marks the job as Success and cleans up the trace. Either Success, Fail or Finish must be called
// and only once.
// When the final update is sent in the background, it returns nil and a
// failed update is logged.
func (c *clientJobTrace) Success() error {
	return c.complete("Success", nil, common.JobFailureData{})
}

func (c *clientJobTrace) complete(name string, err error, failureData common.JobFailureData) error {
	c.lock.Lock()

	if c.state != common.Running {
		c.lock.Unlock()
		return nil
	}

	if err == nil {
		c.state = common.Success
	} else {
		c.setFailure(failureData)
	}
	c.completed = true

	c.lock.Unlock()

	if c.finalUpdates == nil {
		return c.finishWithFinalUpdate()
	}

	c.finalUpdates.Go(func() {
		if err := c.finishWithFinalUpdate(); err != nil {
			// Same message as the logTerminationError helpers in common and
			// commands. The error field follows the LabKit field migration.
			c.finalUpdateErrorLog.WithFields(log.DeprecatedField("error", err)).
				Errorln(fmt.Sprintf("Job trace termination %q failed", name))
		}
	})

	return nil
}

// Fail marks the job as a Failure and cleans up the trace. Either Success, Fail or Finish must be called
// and only once.
// When the final update is sent in the background, it returns nil and a
// failed update is logged.
func (c *clientJobTrace) Fail(err error, failureData common.JobFailureData) error {
	return c.complete("Fail", err, failureData)
}

func (c *clientJobTrace) Write(data []byte) (n int, err error) {
	c.lock.RLock()
	completed := c.completed
	c.lock.RUnlock()
	if completed {
		return len(data), nil
	}

	return c.buffer.Write(data)
}

func (c *clientJobTrace) checksum() string {
	return c.buffer.Checksum()
}

func (c *clientJobTrace) bytesize() int {
	return c.buffer.Size()
}

// SetCancelFunc sets the function to be called by Cancel(). The function
// provided here should cancel the execution of any stages that are not
// absolutely required, whilst allowing for stages such as `after_script` to
// proceed.
func (c *clientJobTrace) SetCancelFunc(cancelFunc context.CancelFunc) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.cancelFunc = cancelFunc
}

// Cancel consumes the function set by SetCancelFunc.
func (c *clientJobTrace) Cancel() bool {
	c.lock.RLock()
	cancelFunc := c.cancelFunc
	c.lock.RUnlock()

	if cancelFunc == nil {
		return false
	}

	c.SetCancelFunc(nil)
	cancelFunc()
	return true
}

// SetAbortFunc sets the function to be called by Abort(). The function
// provided here should abort the execution of all stages.
func (c *clientJobTrace) SetAbortFunc(cancelFunc context.CancelFunc) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.abortFunc = cancelFunc
}

// Abort consumes function set by SetAbortFunc
// The abort always have much higher importance than Cancel
// as abort interrupts the execution, thus cancel is never
// called after the Abort
func (c *clientJobTrace) Abort() bool {
	c.lock.RLock()
	abortFunc := c.abortFunc
	c.lock.RUnlock()

	if abortFunc == nil {
		return false
	}

	c.SetCancelFunc(nil)
	c.SetAbortFunc(nil)

	abortFunc()
	return true
}

func (c *clientJobTrace) SetFailuresCollector(fc common.FailuresCollector) {
	c.failuresCollector = fc
}

func (c *clientJobTrace) SetSupportedFailureReasonMapper(f common.SupportedFailureReasonMapper) {
	c.supportedFailureReasonMapper = f
}

func (c *clientJobTrace) IsStdout() bool {
	return false
}

func (c *clientJobTrace) setFailure(data common.JobFailureData) {
	c.state = common.Failed
	c.exitCode = data.ExitCode
	c.failureReason = c.ensureSupportedFailureReason(data.Reason)

	if c.failuresCollector != nil {
		c.failuresCollector.RecordFailure(c.ensureNonEmptyFailureReason(data.Reason), c.config, data.Mode)
	}
}

func (c *clientJobTrace) ensureSupportedFailureReason(reason spec.JobFailureReason) spec.JobFailureReason {
	if c.supportedFailureReasonMapper == nil {
		return reason
	}

	return c.supportedFailureReasonMapper.Map(reason)
}

func (c *clientJobTrace) ensureNonEmptyFailureReason(reason spec.JobFailureReason) spec.JobFailureReason {
	// No specific reason means it's a script failure
	// (or Runner doesn't yet detect that it's something else)
	if reason == "" {
		return common.ScriptFailure
	}

	return reason
}

func (c *clientJobTrace) start() {
	c.finished = make(chan bool)
	c.state = common.Running
	c.setupLogLimit()
	go c.watch()
}

func (c *clientJobTrace) ensureAllTraceSent() error {
	for c.anyTraceToSend() {
		switch c.sendPatch().State {
		case common.PatchSucceeded:
			// we continue sending till we succeed
			continue
		case common.PatchAbort:
			return nil
		case common.PatchNotFound:
			return nil
		case common.PatchRangeMismatch:
			time.Sleep(c.getUpdateInterval())
		case common.PatchFailed:
			time.Sleep(c.getUpdateInterval())
			return ErrInvalidPatchTraceResponse
		}
	}

	return nil
}

// finalUpdate flushes the trace and sends the final job status. When
// ignoreTraceFailure is set, a trace flush failure no longer prevents the final
// job status from being sent, so the job can still reach its final state with
// a possibly incomplete trace.
func (c *clientJobTrace) finalUpdate(ignoreTraceFailure bool) error {
	// On final-update we want the Runner to fallback
	// to default interval and make Rails to override it
	c.setUpdateInterval(common.DefaultUpdateInterval)

	for {
		// Before sending update to ensure that trace is sent
		// as `sendUpdate()` can force Runner to rewind trace
		traceErr := c.ensureAllTraceSent()
		if traceErr != nil && !ignoreTraceFailure {
			return traceErr
		}

		switch c.sendUpdate() {
		case common.UpdateSucceeded:
			return nil
		case common.UpdateAbort:
			return nil
		case common.UpdateNotFound:
			return nil
		case common.UpdateAcceptedButNotCompleted:
			// Keep polling without counting against the retry limit, even
			// when the trace is incomplete: GitLab bounds how long it
			// answers 202 before it accepts the final job status.
			time.Sleep(c.getUpdateInterval())
		case common.UpdateTraceValidationFailed:
			time.Sleep(c.getUpdateInterval())
			if traceErr != nil {
				// Count this against the retry limit, as the trace
				// can't be sent to satisfy the request.
				return traceErr
			}
		case common.UpdateFailed:
			time.Sleep(c.getUpdateInterval())
			return ErrInvalidUpdateJobResponse
		}
	}
}

// Finish cleans up the trace without sending updates. Either Success, Fail or Finish must be called
// and only once.
func (c *clientJobTrace) Finish() {
	c.buffer.Finish()
	c.finished <- true
	c.buffer.Close()
}

func (c *clientJobTrace) finishWithFinalUpdate() error {
	c.buffer.Finish()
	c.finished <- true
	err := c.retryFinalUpdate(false)
	if errors.Is(err, ErrInvalidPatchTraceResponse) {
		// The trace could not be sent within the retry limit. Send the final
		// job status anyway, so that the job doesn't stay running until it
		// times out. The trace may be incomplete; the checksum and bytesize in
		// the update let GitLab detect it if it is.
		c.log.WithError(err).Warningln("Could not confirm the complete job trace was sent, sending final job status; the trace may be incomplete")
		err = c.retryFinalUpdate(true)
	}
	c.buffer.Close()

	return err
}

func (c *clientJobTrace) retryFinalUpdate(ignoreTraceFailure bool) error {
	return retry.NewNoValue(
		retry.New().
			WithMaxTries(c.finalUpdateRetryLimit).
			WithBackoff(time.Second, c.finalUpdateBackoffMax),
		func() error { return c.finalUpdate(ignoreTraceFailure) },
	).Run()
}

// incrementalUpdate returns a flag if jobs is supposed
// to be running, or whether it should be finished
func (c *clientJobTrace) incrementalUpdate() bool {
	patchResult := c.sendPatch()
	if patchResult.CancelRequested {
		c.Cancel()
	}

	switch patchResult.State {
	case common.PatchSucceeded:
		// We try to additionally touch job to check
		// it might be required if no content was send
		// for longer period of time.
		// This is needed to discover if it should be aborted
		touchResult := c.touchJob()
		if touchResult.CancelRequested {
			c.Cancel()
		}

		if touchResult.State == common.UpdateAbort {
			c.Abort()
			return false
		}
	case common.PatchAbort:
		c.Abort()
		return false
	}

	return true
}

func (c *clientJobTrace) anyTraceToSend() bool {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.buffer.Size() != c.sentTrace
}

func (c *clientJobTrace) sendPatch() common.PatchTraceResult {
	c.lock.RLock()
	content, err := c.buffer.Bytes(c.sentTrace, c.maxTracePatchSize)
	sentTrace := c.sentTrace
	c.lock.RUnlock()

	if err != nil {
		fields := make(logrus.Fields)
		var eerr *trace.InvalidOffsetError
		if errors.As(err, &eerr) {
			fields["offset"] = eerr.Offset
			fields["written"] = eerr.Written
			fields["n_value"] = eerr.N
		}

		c.log.WithError(err).WithFields(fields).Error("Failed to read trace buffer bytes")

		return common.PatchTraceResult{State: common.PatchFailed}
	}

	if len(content) == 0 {
		return common.PatchTraceResult{State: common.PatchSucceeded}
	}

	result := c.client.PatchTrace(c.config, c.jobCredentials, content, sentTrace, c.debugModeEnabled)

	c.setUpdateInterval(result.NewUpdateInterval)

	if result.State == common.PatchSucceeded || result.State == common.PatchRangeMismatch {
		c.lock.Lock()
		c.sentTime = time.Now()
		c.sentTrace = result.SentOffset
		c.lock.Unlock()
	}

	return result
}

func (c *clientJobTrace) setUpdateInterval(newUpdateInterval time.Duration) {
	if newUpdateInterval <= 0 {
		return
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	// Let's hope that this never happens, but if the server behaves bogus
	// do not have too long an interval.
	c.updateInterval = min(newUpdateInterval, common.MaxUpdateInterval)

	if c.config.IsFeatureFlagOn(featureflags.UseDynamicTraceForceSendInterval) {
		forceSend := c.updateInterval * common.TraceForceSendUpdateIntervalMultiplier
		c.forceSendInterval = mathutil.Clamp(forceSend, common.MinTraceForceSendInterval, common.MaxTraceForceSendInterval)
	}
}

// Update Coordinator that the job is still running.
func (c *clientJobTrace) touchJob() common.UpdateJobResult {
	c.lock.RLock()
	shouldRefresh := time.Since(c.sentTime) > c.forceSendInterval
	c.lock.RUnlock()

	if !shouldRefresh {
		return common.UpdateJobResult{State: common.UpdateSucceeded}
	}

	jobInfo := common.UpdateJobInfo{
		ID:    c.id,
		State: common.Running,
		Output: common.JobTraceOutput{
			Checksum: c.checksum(),
			Bytesize: c.bytesize(),
		},
	}

	result := c.client.UpdateJob(c.config, c.jobCredentials, jobInfo)

	c.setUpdateInterval(result.NewUpdateInterval)

	if result.State == common.UpdateSucceeded {
		c.lock.Lock()
		c.sentTime = time.Now()
		c.lock.Unlock()
	}

	return result
}

func (c *clientJobTrace) sendUpdate() common.UpdateState {
	c.lock.RLock()
	state := c.state
	environmentKey := c.environmentKey
	c.lock.RUnlock()

	jobInfo := common.UpdateJobInfo{
		ID:            c.id,
		State:         state,
		FailureReason: c.failureReason,
		Output: common.JobTraceOutput{
			Checksum: c.checksum(),
			Bytesize: c.bytesize(),
		},
		ExitCode:              c.exitCode,
		RuntimeEnvironmentKey: environmentKey,
	}

	result := c.client.UpdateJob(c.config, c.jobCredentials, jobInfo)

	c.setUpdateInterval(result.NewUpdateInterval)

	switch result.State {
	case common.UpdateSucceeded:
		c.lock.Lock()
		c.sentTime = time.Now()
		c.lock.Unlock()
	case common.UpdateTraceValidationFailed:
		c.lock.Lock()
		c.sentTime = time.Now()
		c.sentTrace = 0
		c.lock.Unlock()
	}

	return result.State
}

func (c *clientJobTrace) watch() {
	for {
		select {
		case <-time.After(c.getUpdateInterval()):
			if !c.incrementalUpdate() {
				// job is no longer running, wait for finish
				<-c.finished
				return
			}

		case <-c.finished:
			return
		}
	}
}

func (c *clientJobTrace) getUpdateInterval() time.Duration {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.updateInterval
}

func (c *clientJobTrace) setupLogLimit() {
	bytesLimit := c.config.OutputLimit * 1024 // convert to bytes
	if bytesLimit == 0 {
		bytesLimit = common.DefaultTraceOutputLimit
	}

	c.buffer.SetLimit(bytesLimit)
}

func (c *clientJobTrace) SetDebugModeEnabled(isEnabled bool) {
	c.debugModeEnabled = isEnabled
}

func (c *clientJobTrace) SetRuntimeEnvironmentKey(key string) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.environmentKey = key
}

func newJobTrace(
	client common.Network,
	config common.RunnerConfig,
	jobCredentials *common.JobCredentials,
	log logrus.FieldLogger,
) (*clientJobTrace, error) {
	buffer, err := trace.New()
	if err != nil {
		return nil, err
	}

	return &clientJobTrace{
		log:                   log,
		finalUpdateErrorLog:   log,
		client:                client,
		config:                config,
		buffer:                buffer,
		jobCredentials:        jobCredentials,
		id:                    jobCredentials.ID,
		maxTracePatchSize:     common.DefaultTracePatchLimit,
		updateInterval:        common.DefaultUpdateInterval,
		forceSendInterval:     common.MinTraceForceSendInterval,
		finalUpdateBackoffMax: common.DefaultfinalUpdateBackoffMax,
		finalUpdateRetryLimit: config.GetJobStatusFinalUpdateRetryLimit(),
	}, nil
}
