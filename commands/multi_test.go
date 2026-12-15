//go:build !integration

package commands

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/commands/internal/configfile"
	"gitlab.com/gitlab-org/gitlab-runner/commands/internal/process_state"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	helper_test "gitlab.com/gitlab-org/gitlab-runner/helpers/test"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/usage_log"
	"gitlab.com/gitlab-org/gitlab-runner/log/test"
)

func TestProcessRunner_ReleasesExecutorOnceBeforeFinalUpdate(t *testing.T) {
	logrus.SetOutput(io.Discard)

	expected := []string{"cleanup", "release", "final update"}

	for name, releasePanics := range map[string]bool{"release succeeds": false, "release panics": true} {
		t.Run(name, func(t *testing.T) {
			cfg := common.RunnerConfig{
				RunnerSettings: common.RunnerSettings{Executor: "release-before-final-update"},
			}

			var sequence []string
			record := func(event string) func(mock.Arguments) {
				return func(mock.Arguments) { sequence = append(sequence, event) }
			}

			trace := common.NewMockLightJobTrace(t)
			trace.On("SetFailuresCollector", mock.Anything)
			trace.On("IsStdout").Return(false)
			trace.On("SetCancelFunc", mock.Anything)
			trace.On("SetAbortFunc", mock.Anything)
			trace.On("SetDebugModeEnabled", mock.Anything)
			trace.On("SetSupportedFailureReasonMapper", mock.Anything).Maybe()

			// Build.Run sends the final update first; traceOutcome repeats a terminal call afterwards.
			finalUpdate := sync.OnceFunc(func() { sequence = append(sequence, "final update") })
			recordFinalUpdate := func(mock.Arguments) { finalUpdate() }
			trace.On("Success").Run(recordFinalUpdate).Return(nil).Maybe()
			trace.On("Fail", mock.Anything, mock.Anything).Run(recordFinalUpdate).Return(nil).Maybe()

			network := common.NewMockNetwork(t)
			network.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).Return(func(context.Context, common.RunnerConfig, *common.SessionInfo) (*spec.Job, bool) {
				return &spec.Job{ID: 1, Steps: []spec.Step{{Name: "script", Script: spec.StepScript{"true"}}}}, true
			}).Once()
			network.On("UpdateJob", mock.Anything, mock.Anything, mock.Anything).Return(common.UpdateJobResult{State: common.UpdateSucceeded})
			network.On("ProcessJob", mock.Anything, mock.Anything).Return(trace, nil).Once()

			executor := common.NewMockExecutor(t)
			executor.On("Prepare", mock.Anything, mock.Anything, mock.Anything).Return(nil)
			executor.On("Shell").Return(&common.ShellScriptInfo{Shell: "script-shell"})
			executor.On("Run", mock.Anything).Return(nil)
			executor.On("Finish", mock.Anything).Once()
			executor.On("Cleanup").Run(record("cleanup")).Once()

			data := new(struct{ id int })
			provider := common.NewMockExecutorProvider(t)
			provider.On("Acquire", mock.Anything).Return(data, nil).Once()
			provider.On("Release", &cfg, data).Run(func(mock.Arguments) {
				sequence = append(sequence, "release")
				if releasePanics {
					panic("release failed")
				}
			}).Once()
			provider.On("GetFeatures", mock.Anything).Return(nil)
			provider.On("Create").Return(executor)

			cmd := RunCommand{
				network:           network,
				executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{cfg.Executor: provider}),
				buildsHelper:      newBuildsHelper(),
				configfile: configfile.New("", configfile.WithExistingConfig(
					&common.Config{User: "git"},
				), configfile.WithSystemID(common.UnknownSystemID)),
			}
			cmd.buildsHelper.getRunnerCounter(&cfg).adaptiveConcurrencyLimit = 100

			hook, cleanup := test.NewHook()
			defer cleanup()

			var err error
			require.NotPanics(t, func() {
				err = cmd.processRunner(0, &cfg, make(chan *common.RunnerConfig, 1))
			})

			// A panicking release is logged and leaves the job result alone.
			require.NoError(t, err)
			trace.AssertNotCalled(t, "Fail", mock.Anything, mock.Anything)
			assert.Equal(t, expected, sequence)

			panicLogged := slices.ContainsFunc(hook.AllEntries(), func(entry *logrus.Entry) bool {
				return entry.Level == logrus.ErrorLevel && strings.Contains(entry.Message, "release failed")
			})
			assert.Equal(t, releasePanics, panicLogged)
		})
	}
}

func TestProcessRunner_BuildLimit(t *testing.T) {
	hook, cleanup := test.NewHook()
	defer cleanup()

	logrus.SetLevel(logrus.DebugLevel)
	logrus.SetOutput(io.Discard)

	cfg := common.RunnerConfig{
		Limit:              2,
		RequestConcurrency: 10,
		RunnerSettings: common.RunnerSettings{
			Executor: "multi-runner-build-limit",
		},
	}

	mJobTrace := common.NewMockLightJobTrace(t)
	mJobTrace.On("SetFailuresCollector", mock.Anything)
	mJobTrace.On("IsStdout").Return(false)
	mJobTrace.On("SetCancelFunc", mock.Anything)
	mJobTrace.On("SetAbortFunc", mock.Anything)
	mJobTrace.On("SetDebugModeEnabled", mock.Anything)
	mJobTrace.On("Success").Return(nil)

	mNetwork := common.NewMockNetwork(t)
	mNetwork.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).Return(func(ctx context.Context, config common.RunnerConfig, sessionInfo *common.SessionInfo) (*spec.Job, bool) {
		return &spec.Job{
			ID: 1,
			Steps: []spec.Step{
				{
					Name:         "sleep",
					Script:       spec.StepScript{"sleep 10"},
					Timeout:      15,
					When:         "",
					AllowFailure: false,
				},
			},
		}, true
	})
	mNetwork.On("UpdateJob", mock.Anything, mock.Anything, mock.Anything).Return(common.UpdateJobResult{State: common.UpdateSucceeded})
	mNetwork.On("ProcessJob", mock.Anything, mock.Anything).Return(mJobTrace, nil)

	var runningBuilds uint32
	e := common.NewMockExecutor(t)
	e.On("Prepare", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	e.On("Cleanup").Maybe()
	e.On("Shell").Return(&common.ShellScriptInfo{Shell: "script-shell"})
	e.On("Finish", mock.Anything).Maybe()
	e.On("Run", mock.Anything).Run(func(args mock.Arguments) {
		atomic.AddUint32(&runningBuilds, 1)

		// Simulate work to fill up build queue.
		time.Sleep(100 * time.Millisecond)
	}).Return(nil)

	p := common.NewMockExecutorProvider(t)
	p.On("Acquire", mock.Anything).Return(nil, nil)
	p.On("Release", mock.Anything, mock.Anything).Return(nil).Maybe()
	p.On("GetFeatures", mock.Anything).Return(nil)
	p.On("Create").Return(e)

	cmd := RunCommand{
		network:           mNetwork,
		executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{"multi-runner-build-limit": p}),
		buildsHelper:      newBuildsHelper(),
		configfile: configfile.New("", configfile.WithExistingConfig(
			&common.Config{User: "git"},
		), configfile.WithSystemID(common.UnknownSystemID)),
	}

	runners := make(chan *common.RunnerConfig)

	cmd.buildsHelper.getRunnerCounter(&cfg).adaptiveConcurrencyLimit = 100

	// Start concurrent jobs
	wg := sync.WaitGroup{}
	wg.Add(3)
	for i := range 3 {
		go func(i int) {
			defer wg.Done()

			err := cmd.processRunner(i, &cfg, runners)
			assert.NoError(t, err)
		}(i)
	}

	// Wait until at least two builds have started.
	for atomic.LoadUint32(&runningBuilds) < 2 {
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for all builds to finish.
	wg.Wait()

	limitMetCount := 0
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "runner limit met") {
			limitMetCount++
		}
	}

	assert.Equal(t, 1, limitMetCount)
}

func TestProcessRunner_RequestConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := common.RunnerConfig{
			Limit:              2,
			RequestConcurrency: 1,
			RunnerSettings:     common.RunnerSettings{Executor: "request-concurrency-test"},
		}

		allowResponse := make(chan struct{})
		finishJob := make(chan struct{})
		respond := sync.OnceFunc(func() { close(allowResponse) })
		finish := sync.OnceFunc(func() { close(finishJob) })
		jobStarted := make(chan struct{})

		trace := common.NewMockLightJobTrace(t)
		trace.On("SetFailuresCollector", mock.Anything)
		trace.On("IsStdout").Return(false)
		trace.On("SetCancelFunc", mock.Anything)
		trace.On("SetAbortFunc", mock.Anything)
		trace.On("SetDebugModeEnabled", mock.Anything)
		trace.On("Success").Return(nil)

		network := common.NewMockNetwork(t)
		network.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).
			Run(func(mock.Arguments) { <-allowResponse }).
			Return(&spec.Job{
				ID: 1,
				Steps: []spec.Step{
					{Name: "script", Script: spec.StepScript{"echo hello"}, Timeout: 15},
				},
			}, true).Once()
		network.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).
			Return(nil, true).Maybe()
		network.On("ProcessJob", mock.Anything, mock.Anything).Return(trace, nil)
		network.On("UpdateJob", mock.Anything, mock.Anything, mock.Anything).
			Return(common.UpdateJobResult{State: common.UpdateSucceeded})

		executor := common.NewMockExecutor(t)
		executor.On("Prepare", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		executor.On("Shell").Return(&common.ShellScriptInfo{Shell: "script-shell"})
		executor.On("Finish", mock.Anything).Maybe()
		executor.On("Cleanup").Maybe()
		blockJob := sync.OnceFunc(func() {
			close(jobStarted)
			<-finishJob
		})
		executor.On("Run", mock.Anything).Run(func(mock.Arguments) { blockJob() }).Return(nil)

		provider := common.NewMockExecutorProvider(t)
		provider.On("Acquire", mock.Anything).Return(nil, nil)
		provider.On("Release", mock.Anything, mock.Anything).Return(nil).Maybe()
		provider.On("GetFeatures", mock.Anything).Return(nil)
		provider.On("Create").Return(executor)

		cmd := RunCommand{
			network:           network,
			executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{cfg.Executor: provider}),
			buildsHelper:      newBuildsHelper(),
			configfile: configfile.New("", configfile.WithExistingConfig(
				&common.Config{User: "git"},
			), configfile.WithSystemID(common.UnknownSystemID)),
		}
		runners := make(chan *common.RunnerConfig)
		defer respond()
		defer finish()
		firstWorker := make(chan error, 1)
		go func() { firstWorker <- cmd.processRunner(0, &cfg, runners) }()

		synctest.Wait()
		require.True(t, network.AssertNumberOfCalls(t, "RequestJob", 1))
		require.NoError(t, cmd.processRunner(1, &cfg, runners))
		require.True(t, network.AssertNumberOfCalls(t, "RequestJob", 1),
			"the second worker must wait for the first job request to finish")

		respond()
		synctest.Wait()
		select {
		case <-jobStarted:
		default:
			t.Fatal("the first worker did not reach the executor")
		}

		require.NoError(t, cmd.processRunner(1, &cfg, runners))
		network.AssertNumberOfCalls(t, "RequestJob", 2)
		finish()
		require.NoError(t, <-firstWorker)
	})
}

func TestFeedRunner_EmptyToken(t *testing.T) {
	tests := map[string]struct {
		token string
	}{
		"empty string":     {token: ""},
		"single space":     {token: " "},
		"multiple spaces":  {token: "   "},
		"tab character":    {token: "\t"},
		"newline":          {token: "\n"},
		"mixed whitespace": {token: " \t\n "},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hook, cleanup := test.NewHook()
			defer cleanup()

			origLevel := logrus.GetLevel()
			origOut := logrus.StandardLogger().Out
			logrus.SetLevel(logrus.WarnLevel)
			logrus.SetOutput(io.Discard)
			t.Cleanup(func() {
				logrus.SetLevel(origLevel)
				logrus.SetOutput(origOut)
			})

			cfg := common.RunnerConfig{
				Name: "empty-token-runner",
				RunnerCredentials: common.RunnerCredentials{
					URL:   "https://gitlab.example.com/",
					Token: tc.token,
				},
				RunnerSettings: common.RunnerSettings{
					Executor: "shell",
				},
			}

			cmd := RunCommand{
				healthHelper: newHealthHelper(),
				buildsHelper: newBuildsHelper(),
				configfile: configfile.New("", configfile.WithExistingConfig(
					&common.Config{},
				)),
			}
			cmd.setupInternalMetrics()

			// Use a buffered channel; feedRunner must not send to it when the token is invalid.
			runners := make(chan *common.RunnerConfig, 1)

			cmd.feedRunner(&cfg, runners)

			// The runner must not have been sent to the channel.
			assert.Empty(t, runners)

			// feedRunner must be silent — the warning is emitted once per config load,
			// not on every feed cycle.
			assert.Empty(t, hook.AllEntries(), "feedRunner must not log anything for an empty-token runner")

			// The runner must be counted as a feed failure.
			assert.EqualValues(t, 1, testutil.ToFloat64(
				cmd.runnerWorkersFeedFailures.WithLabelValues(cfg.ShortDescription(), cfg.Name, cfg.GetSystemID())),
				"feedRunner must increment runnerWorkersFeedFailures for an empty-token runner")
		})
	}
}

func TestReloadConfig_MissingRunnerIDWarning(t *testing.T) {
	tests := map[string]struct {
		toml  string // config.toml content
		wantN int    // expected number of missing-runner-id warnings
	}{
		"no runners": {
			toml:  `concurrent = 1` + "\n",
			wantN: 0,
		},
		"FF enabled via feature_flags table, id set": {
			toml: `concurrent = 1
[[runners]]
  name = "good"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
  id = 59
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
`,
			wantN: 0,
		},
		"FF enabled via feature_flags table, id unset": {
			toml: `concurrent = 1
[[runners]]
  name = "bad"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
`,
			wantN: 1,
		},
		"FF enabled via feature_flags table, id explicitly zero": {
			toml: `concurrent = 1
[[runners]]
  name = "bad"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
  id = 0
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
`,
			wantN: 1,
		},
		"FF enabled on shell executor, id unset, still warns": {
			toml: `concurrent = 1
[[runners]]
  name = "shell-runner"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "shell"
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
`,
			wantN: 1,
		},
		"FF absent, id unset, no warning": {
			toml: `concurrent = 1
[[runners]]
  name = "no-ff"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
`,
			wantN: 0,
		},
		"mixed runners, one FF-enabled without id, one FF-enabled with id": {
			toml: `concurrent = 1
[[runners]]
  name = "good"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
  id = 59
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
[[runners]]
  name = "bad"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "kubernetes"
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
`,
			wantN: 1,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hook, cleanup := test.NewHook()
			defer cleanup()

			origLevel := logrus.GetLevel()
			origOut := logrus.StandardLogger().Out
			logrus.SetLevel(logrus.WarnLevel)
			logrus.SetOutput(io.Discard)
			t.Cleanup(func() {
				logrus.SetLevel(origLevel)
				logrus.SetOutput(origOut)
			})

			// Write the config to a temp file so configfile.Load() can read it.
			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

			cf := configfile.New(cfgPath, configfile.WithSystemID(common.UnknownSystemID))

			cmd := RunCommand{
				healthHelper:   newHealthHelper(),
				buildsHelper:   newBuildsHelper(),
				configfile:     cf,
				configReloaded: make(chan int, 1),
			}

			err := cmd.reloadConfig()
			require.NoError(t, err)

			var warnCount int
			for _, entry := range hook.AllEntries() {
				if strings.Contains(entry.Message, "no id set (or id = 0)") {
					warnCount++
				}
			}
			assert.Equal(t, tc.wantN, warnCount,
				"expected exactly %d missing-runner-id warning(s), got %d", tc.wantN, warnCount)
		})
	}
}

func TestReloadConfig_EmptyTokenWarning(t *testing.T) {
	tests := map[string]struct {
		toml  string // config.toml content
		wantN int    // expected number of empty-token warnings
	}{
		"no runners": {
			toml:  `concurrent = 1` + "\n",
			wantN: 0,
		},
		"one valid runner": {
			toml: `concurrent = 1
[[runners]]
  name = "valid"
  url = "https://gitlab.example.com/"
  token = "abc123"
  executor = "shell"
`,
			wantN: 0,
		},
		"one empty-token runner": {
			toml: `concurrent = 1
[[runners]]
  name = "bad"
  url = "https://gitlab.example.com/"
  token = ""
  executor = "shell"
`,
			wantN: 1,
		},
		"two empty-token runners": {
			toml: `concurrent = 1
[[runners]]
  name = "bad1"
  url = "https://gitlab.example.com/"
  token = ""
  executor = "shell"
[[runners]]
  name = "bad2"
  url = "https://gitlab.example.com/"
  token = "   "
  executor = "shell"
`,
			wantN: 2,
		},
		"mixed valid and invalid runners": {
			toml: `concurrent = 1
[[runners]]
  name = "good"
  url = "https://gitlab.example.com/"
  token = "tok"
  executor = "shell"
[[runners]]
  name = "bad"
  url = "https://gitlab.example.com/"
  token = ""
  executor = "shell"
`,
			wantN: 1,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hook, cleanup := test.NewHook()
			defer cleanup()

			origLevel := logrus.GetLevel()
			origOut := logrus.StandardLogger().Out
			logrus.SetLevel(logrus.WarnLevel)
			logrus.SetOutput(io.Discard)
			t.Cleanup(func() {
				logrus.SetLevel(origLevel)
				logrus.SetOutput(origOut)
			})

			// Write the config to a temp file so configfile.Load() can read it.
			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

			cf := configfile.New(cfgPath, configfile.WithSystemID(common.UnknownSystemID))

			cmd := RunCommand{
				healthHelper:   newHealthHelper(),
				buildsHelper:   newBuildsHelper(),
				configfile:     cf,
				configReloaded: make(chan int, 1),
			}

			err := cmd.reloadConfig()
			require.NoError(t, err)

			var warnCount int
			for _, entry := range hook.AllEntries() {
				if strings.Contains(entry.Message, "token is empty or whitespace") {
					warnCount++
				}
			}
			assert.Equal(t, tc.wantN, warnCount,
				"expected exactly %d empty-token warning(s), got %d", tc.wantN, warnCount)
		})
	}
}

func TestRunCommand_doJobRequest(t *testing.T) {
	returnedJob := new(spec.Job)

	waitForContext := func(ctx context.Context) {
		<-ctx.Done()
	}

	tests := map[string]struct {
		requestJob             func(ctx context.Context)
		passSignal             func(c *RunCommand)
		timeout                time.Duration
		expectedContextTimeout bool
	}{
		"requestJob returns immediately": {
			requestJob:             func(_ context.Context) {},
			passSignal:             func(_ *RunCommand) {},
			expectedContextTimeout: false,
		},
		"requestJob hangs indefinitely": {
			requestJob:             waitForContext,
			passSignal:             func(_ *RunCommand) {},
			expectedContextTimeout: true,
		},
		"requestJob kept open through graceful shutdown": {
			requestJob: waitForContext,
			passSignal: func(c *RunCommand) {
				c.runInterruptSignal <- syscall.SIGQUIT
			},
			expectedContextTimeout: true,
		},
		"requestJob cancelled when graceful shutdown wait expires": {
			requestJob: waitForContext,
			passSignal: func(c *RunCommand) {
				c.runInterruptSignal <- syscall.SIGQUIT
			},
			timeout:                2 * gracefulJobRequestWait,
			expectedContextTimeout: false,
		},
		"requestJob cancelled by forceful shutdown": {
			requestJob: waitForContext,
			passSignal: func(c *RunCommand) {
				close(c.forcefulShutdown)
			},
			expectedContextTimeout: false,
		},
		"runFinished signal is passed": {
			requestJob: waitForContext,
			passSignal: func(c *RunCommand) {
				close(c.runFinished)
			},
			expectedContextTimeout: false,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runner := new(common.RunnerConfig)

				network := common.NewMockNetwork(t)
				network.On("RequestJob", mock.Anything, *runner, mock.Anything).
					Run(func(args mock.Arguments) {
						ctx, ok := args.Get(0).(context.Context)
						require.True(t, ok)

						tt.requestJob(ctx)
					}).
					Return(returnedJob, true).
					Once()

				c := &RunCommand{
					network:            network,
					runInterruptSignal: make(chan os.Signal, 1),
					runFinished:        make(chan bool),
					forcefulShutdown:   make(chan struct{}),
				}

				timeout := tt.timeout
				if timeout == 0 {
					timeout = 1 * time.Second
				}
				ctx, cancelFn := context.WithTimeout(t.Context(), timeout)
				defer cancelFn()

				go tt.passSignal(c)

				job, _ := c.doJobRequest(ctx, runner, nil)

				assert.Equal(t, returnedJob, job)

				if tt.expectedContextTimeout {
					assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					return
				}
				assert.NoError(t, ctx.Err())
			})
		})
	}
}

func TestRunCommand_handleForcefulShutdown_CancelsOpenJobRequest(t *testing.T) {
	runner := new(common.RunnerConfig)

	requestOpen := make(chan struct{})
	network := common.NewMockNetwork(t)
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).
		Run(func(args mock.Arguments) {
			ctx, ok := args.Get(0).(context.Context)
			require.True(t, ok)

			close(requestOpen)
			<-ctx.Done()
		}).
		Return(nil, false).
		Once()

	c := &RunCommand{
		network:             network,
		buildsHelper:        newBuildsHelper(),
		processStateTracker: process_state.NewTracker(),
		configfile: configfile.New("", configfile.WithExistingConfig(
			&common.Config{},
		), configfile.WithSystemID(common.UnknownSystemID)),
		runInterruptSignal: make(chan os.Signal, 1),
		runFinished:        make(chan bool),
		forcefulShutdown:   make(chan struct{}),
		stopSignals:        make(chan os.Signal),
		abortBuilds:        make(chan os.Signal),
	}

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		_, _ = c.doJobRequest(t.Context(), runner, nil)
	}()
	<-requestOpen

	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- c.handleForcefulShutdown() }()

	select {
	case <-requestDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handleForcefulShutdown did not cancel the open job request")
	}

	// End the shutdown with runFinished: a stop signal would make it write
	// mr.stopSignal while abortAllBuilds reads it.
	close(c.runFinished)
	assert.NoError(t, <-shutdownErr)
}

func TestRunCommand_requeueRunner(t *testing.T) {
	tests := map[string]struct {
		stopSignal       os.Signal
		expectedRequeued bool
	}{
		"requeued while running": {
			stopSignal:       nil,
			expectedRequeued: true,
		},
		"not requeued after stop signal": {
			stopSignal:       syscall.SIGQUIT,
			expectedRequeued: false,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			c := &RunCommand{
				buildsHelper: newBuildsHelper(),
				configfile: configfile.New("", configfile.WithExistingConfig(
					&common.Config{},
				), configfile.WithSystemID(common.UnknownSystemID)),
				stopSignal: tt.stopSignal,
			}
			runners := make(chan *common.RunnerConfig, 1)

			c.requeueRunner(new(common.RunnerConfig), runners)

			assert.Equal(t, tt.expectedRequeued, len(runners) == 1)
		})
	}
}

func TestRunCommand_nextRunnerToReset(t *testing.T) {
	testCases := map[string]struct {
		runners           []common.RunnerCredentials
		expectedIndex     int
		expectedResetTime time.Time
	}{
		"no runners": {
			runners:           []common.RunnerCredentials{},
			expectedIndex:     -1,
			expectedResetTime: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		"no expiration time": {
			runners: []common.RunnerCredentials{
				{
					ID:             1,
					TokenExpiresAt: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
				},
			},
			expectedIndex:     -1,
			expectedResetTime: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		"same expiration time": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 5, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:              2,
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 5, 0, 0, 0, 0, time.UTC),
				},
			},
			expectedIndex:     0,
			expectedResetTime: time.Date(2022, 1, 4, 0, 0, 0, 0, time.UTC),
		},
		"different expiration time": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:              2,
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 5, 0, 0, 0, 0, time.UTC),
				},
			},
			expectedIndex:     1,
			expectedResetTime: time.Date(2022, 1, 4, 0, 0, 0, 0, time.UTC),
		},
		"different obtained time": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					TokenObtainedAt: time.Date(2022, 1, 5, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:              2,
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			expectedIndex:     1,
			expectedResetTime: time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC),
		},
		"old configuration": {
			runners: []common.RunnerCredentials{
				{
					URL: "https://gitlab1.example.com/",
					// No ID nor time values - replicates entry from before the change was added
				},
				{
					URL: "https://gitlab2.example.com/",
					// No ID nor time values - replicates entry from before the change was added
				},
			},
			expectedIndex:     -1,
			expectedResetTime: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}

	for tn, tc := range testCases {
		t.Run(tn, func(t *testing.T) {
			config := common.NewConfig()

			for _, r := range tc.runners {
				config.Runners = append(config.Runners, &common.RunnerConfig{
					RunnerCredentials: r,
				})
			}

			runnerToReset, resetTime := nextRunnerToReset(config)
			if tc.expectedIndex < 0 {
				assert.Nil(t, runnerToReset)
				assert.True(t, resetTime.IsZero())
				return
			}

			assert.Equal(t, tc.runners[tc.expectedIndex], runnerToReset.RunnerCredentials)
			assert.Equal(t, tc.expectedResetTime, resetTime)
		})
	}
}

type runAtCall struct {
	time     time.Time
	callback func()
	task     *runAtTaskMock
}

type resetTokenRequest struct {
	runner   common.RunnerConfig
	systemID string
}

type resetRunnerTokenTestController struct {
	runCommand RunCommand
	eventChan  chan any
	waitGroup  sync.WaitGroup

	networkMock     *common.MockNetwork
	configSaverMock *common.MockConfigSaver
}

type runAtTaskMock struct {
	finished  bool
	cancelled bool
}

func (t *runAtTaskMock) cancel() {
	t.cancelled = true
}

func newResetRunnerTokenTestController(t *testing.T) *resetRunnerTokenTestController {
	networkMock := common.NewMockNetwork(t)
	configSaverMock := common.NewMockConfigSaver(t)

	configPath := filepath.Join(t.TempDir(), "config.toml")

	data := &resetRunnerTokenTestController{
		runCommand: RunCommand{
			configfile: configfile.New(configPath, configfile.WithExistingConfig(
				common.NewConfigWithSaver(configSaverMock),
			), configfile.WithSystemID(common.UnknownSystemID)),
			runAt:          runAt,
			runFinished:    make(chan bool),
			configReloaded: make(chan int),
			network:        networkMock,
		},
		eventChan:       make(chan any),
		networkMock:     networkMock,
		configSaverMock: configSaverMock,
	}
	data.runCommand.runAt = data.runAt

	return data
}

// runAt implements the RunCommand.runAt interface and allows to integrate the call
// done in context of token resetting with the test implementation
func (c *resetRunnerTokenTestController) runAt(time time.Time, callback func()) runAtTask {
	task := runAtTaskMock{
		finished: false,
	}
	c.eventChan <- runAtCall{
		time:     time,
		callback: callback,
		task:     &task,
	}

	return &task
}

// mockResetToken should be run before the tested method call to ensure
// that API call is properly mocked, required and feeds data needed for
// further assertions
//
// Use only when this API call is expected. Otherwise - check assertResetTokenNotCalled
func (c *resetRunnerTokenTestController) mockResetToken(runnerID int64, response *common.ResetTokenResponse) {
	c.networkMock.
		On(
			"ResetToken",
			mock.MatchedBy(func(runner common.RunnerConfig) bool {
				return runnerID == runner.ID
			}),
			common.UnknownSystemID,
		).
		Return(func(runner common.RunnerConfig, systemID string) *common.ResetTokenResponse {
			// Sending is a blocking operation, so this blocks until the other thread receives it.
			c.eventChan <- resetTokenRequest{
				runner:   runner,
				systemID: systemID,
			}

			return response
		}).
		Once()
}

// mockConfigSave should be run before the tested method call to ensure
// that configuration file save call is required
//
// Use only when save is expected. Otherwise - check assertConfigSaveNotCalled
func (c *resetRunnerTokenTestController) mockConfigSave() {
	c.configSaverMock.On("Save", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		_ = os.WriteFile(args.Get(0).(string), args.Get(1).([]byte), 0o600)
	}).Return(nil).Once()
}

// awaitRunAtCall blocks on waiting for the RunCommand.runAt call (in context of token
// resetting) to happen
//
// Returns details about the call for further assertions
func (c *resetRunnerTokenTestController) awaitRunAtCall(t *testing.T) runAtCall {
	event := <-c.eventChan
	e := event.(runAtCall)
	require.NotNil(t, e)

	return e
}

// awaitResetTokenRequest blocks on waiting for the mocked API call for the token reset
// to happen
//
// Returns reset token request details for further assertions
func (c *resetRunnerTokenTestController) awaitResetTokenRequest(t *testing.T) resetTokenRequest {
	event := <-c.eventChan
	e := event.(resetTokenRequest)
	require.NotNil(t, e)

	return e
}

// handleRunAtCall asserts whether the call is the expected one and if yes - executed
// the callback registered for it (so in this case - the call that schedules another
// request for the token reset API)
func (c *resetRunnerTokenTestController) handleRunAtCall(t *testing.T, time time.Time) {
	event := c.awaitRunAtCall(t)
	assert.Equal(t, time, event.time)
	event.callback()
	event.task.finished = true
}

// handleResetTokenRequest asserts whether the request to the API is the one expected
// (basing on the ID and systemID of the Runner)
//
//nolint:unparam
func (c *resetRunnerTokenTestController) handleResetTokenRequest(t *testing.T, runnerID int64, systemID string) {
	event := c.awaitResetTokenRequest(t)
	assert.Equal(t, runnerID, event.runner.ID)
	assert.Equal(t, systemID, event.systemID)
}

// pushToWaitGroup ensures that the callback function is executed in context
// of a WaitGroup. This allows use to organise the test case flow to be executed
// in the expected order
func (c *resetRunnerTokenTestController) pushToWaitGroup(callback func()) {
	c.waitGroup.Go(func() {
		callback()
	})
}

// stop simulates RunCommand interruption - the moment when run() is finished
func (c *resetRunnerTokenTestController) stop() {
	c.runCommand.stopSignal = os.Interrupt
	close(c.runCommand.runFinished)
}

// reloadConfig simulates that configuration file update was discovered and that
// it was reloaded (which normally is done by RunCommand in background)
func (c *resetRunnerTokenTestController) reloadConfig() {
	c.runCommand.configReloaded <- 1
}

// setRunners updates the test configuration with given runner credentials.
//
// It should be used as the test case initialisation and may be used to simulate
// config change after reloading
func (c *resetRunnerTokenTestController) setRunners(runners []common.RunnerCredentials) {
	_ = c.runCommand.configfile.Load(configfile.WithMutateOnLoad(func(cfg *common.Config) error {
		var set []*common.RunnerConfig

		for _, runner := range runners {
			set = append(set, &common.RunnerConfig{
				RunnerCredentials: runner,
			})
		}

		cfg.Runners = set

		return nil
	}))

	// silently save changes to disk without going via mock
	saver := c.runCommand.configfile.Config().ConfigSaver
	c.runCommand.configfile.Config().ConfigSaver = nil
	defer func() {
		c.runCommand.configfile.Config().ConfigSaver = saver
	}()
	_ = c.runCommand.configfile.Save()
}

// wait stops execution until callbacks added currently to the WaitGroup
// are done
func (c *resetRunnerTokenTestController) wait() {
	c.waitGroup.Wait()
}

// finish ensures that channels used by the controller are closed
func (c *resetRunnerTokenTestController) finish() {
	close(c.eventChan)
}

// assertConfigSaveNotCalled should be run after the tested method call to ensure
// that configuration saving event was not executed
//
// Use only when configuration save is not expected. Otherwise - check mockConfigSave
func (c *resetRunnerTokenTestController) assertConfigSaveNotCalled(t *testing.T) {
	c.configSaverMock.AssertNotCalled(t, "Save", mock.Anything, mock.Anything)
}

// assertResetTokenNotCalled should be run after the tested method call to ensure
// that the network call to token reset API was not executed
//
// Use only when API call for token reset is not expected. Otherwise - check mockResetToken
func (c *resetRunnerTokenTestController) assertResetTokenNotCalled(t *testing.T) {
	c.networkMock.AssertNotCalled(t, "ResetToken", mock.Anything, mock.Anything)
}

type resetRunnerTokenTestCase struct {
	runners       []common.RunnerCredentials
	testProcedure func(t *testing.T, d *resetRunnerTokenTestController)
}

func TestRunCommand_resetOneRunnerToken(t *testing.T) {
	testCases := map[string]resetRunnerTokenTestCase{
		"no runners stop": {
			runners: []common.RunnerCredentials{},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.False(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})
				d.stop()
				d.wait()
			},
		},
		"no runners reload config": {
			runners: []common.RunnerCredentials{},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.True(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})
				d.reloadConfig()
				d.wait()
			},
		},
		"one expiring runner": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(1, &common.ResetTokenResponse{
						Token:           "token2",
						TokenObtainedAt: time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 11, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					assert.True(t, d.runCommand.resetOneRunnerToken())
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)
				d.wait()

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 11, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one non-expiring runner": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					// 0001-01-01T00:00:00.0 is the "zero" value of time.Time and is used
					// by resetting mechanism to recognize runners that don't have expiration time assigned
					TokenExpiresAt: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.False(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})
				d.stop()
				d.wait()
			},
		},
		"two expiring runners": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1_1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:              2,
					Token:           "token2_1",
					TokenObtainedAt: time.Date(2022, 1, 2, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 10, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(1, &common.ResetTokenResponse{
						Token:           "token1_2",
						TokenObtainedAt: time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 11, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					assert.True(t, d.runCommand.resetOneRunnerToken())
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)
				d.wait()

				d.pushToWaitGroup(func() {
					d.mockResetToken(2, &common.ResetTokenResponse{
						Token:           "token2_2",
						TokenObtainedAt: time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 12, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					assert.True(t, d.runCommand.resetOneRunnerToken())
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 2, common.UnknownSystemID)
				d.wait()

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1_2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 11, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)

				runner = d.runCommand.configfile.Config().Runners[1]
				assert.Equal(t, "token2_2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 12, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring, one non-expiring runner": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1_1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					// 0001-01-01T00:00:00.0 is the "zero" value of time.Time and is used
					// by resetting mechanism to recognize runners that don't have expiration time assigned
					TokenExpiresAt: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
				},
				{
					ID:              2,
					Token:           "token2_1",
					TokenObtainedAt: time.Date(2022, 1, 2, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 10, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(2, &common.ResetTokenResponse{
						Token:           "token2_2",
						TokenObtainedAt: time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 12, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					assert.True(t, d.runCommand.resetOneRunnerToken())
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 2, common.UnknownSystemID)
				d.wait()

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1_1", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)

				runner = d.runCommand.configfile.Config().Runners[1]
				assert.Equal(t, "token2_2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 12, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner stop": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.False(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				event := d.awaitRunAtCall(t)

				assert.Equal(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC), event.time)

				d.stop()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner reload config": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.True(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				event := d.awaitRunAtCall(t)

				assert.Equal(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC), event.time)

				d.reloadConfig()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner rewrite and reload config": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.True(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				event := d.awaitRunAtCall(t)

				assert.Equal(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC), event.time)

				d.setRunners([]common.RunnerCredentials{
					{
						ID:              1,
						Token:           "token2",
						TokenObtainedAt: time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 16, 0, 0, 0, 0, time.UTC),
					},
				})
				d.reloadConfig()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 16, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)

				d.pushToWaitGroup(func() {
					d.mockResetToken(1, &common.ResetTokenResponse{
						Token:           "token3",
						TokenObtainedAt: time.Date(2022, 1, 14, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 22, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					assert.True(t, d.runCommand.resetOneRunnerToken())
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 14, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)
				d.wait()

				runner = d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token3", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 14, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 22, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner rewrite and reload config race condition": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					assert.True(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				d.setRunners([]common.RunnerCredentials{
					{
						ID:              1,
						Token:           "token2",
						TokenObtainedAt: time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 16, 0, 0, 0, 0, time.UTC),
					},
				})

				event := d.awaitRunAtCall(t)

				d.reloadConfig()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 8, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 16, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner error": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(1, nil)
					assert.True(t, d.runCommand.resetOneRunnerToken())
					d.assertConfigSaveNotCalled(t)
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)
				d.wait()

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner with automatic rotation disabled": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 9, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				runner := d.runCommand.configfile.Config().Runners[0]
				runner.FeatureFlags = map[string]bool{featureflags.DisableAutomaticTokenRotation: true}

				hook, cleanup := test.NewHook()
				defer cleanup()

				d.pushToWaitGroup(func() {
					assert.False(t, d.runCommand.resetOneRunnerToken())
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})
				d.handleRunAtCall(t, time.Date(2022, 1, 7, 0, 0, 0, 0, time.UTC))
				d.wait()

				var warning *logrus.Entry
				for _, entry := range hook.AllEntries() {
					if entry.Level == logrus.WarnLevel {
						warning = entry
					}
				}
				require.NotNil(t, warning, "expected a warning about the expiring token")
				assert.Equal(t, "Automatic token rotation is disabled; the runner token is about to expire", warning.Message)
				assert.Equal(t, runner.ShortDescription(), warning.Data["runner"])
				assert.Equal(t, runner.GetSystemID(), warning.Data["system_id"])
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			d := newResetRunnerTokenTestController(t)

			d.setRunners(tc.runners)
			tc.testProcedure(t, d)
			d.finish()
		})
	}
}

func TestRunCommand_resetRunnerTokens(t *testing.T) {
	testCases := map[string]resetRunnerTokenTestCase{
		"one non-expiring runner": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					// 0001-01-01T00:00:00.0 is the "zero" value of time.Time and is used
					// by resetting mechanism to recognize runners that don't have expiration time assigned
					TokenExpiresAt: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.runCommand.resetRunnerTokens()
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				d.stop()
				d.wait()
			},
		},
		"one expiring runner stop": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.runCommand.resetRunnerTokens()
					d.assertResetTokenNotCalled(t)
					d.assertConfigSaveNotCalled(t)
				})

				event := d.awaitRunAtCall(t)

				d.stop()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token1", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner with non-expiring response": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(1, &common.ResetTokenResponse{
						Token:           "token2",
						TokenObtainedAt: time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					d.runCommand.resetRunnerTokens()
				})

				d.handleRunAtCall(t, time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC))
				d.stop()
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)
				d.wait()

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
		"one expiring runner with expiring response": {
			runners: []common.RunnerCredentials{
				{
					ID:              1,
					Token:           "token1",
					TokenObtainedAt: time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
					TokenExpiresAt:  time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC),
				},
			},
			testProcedure: func(t *testing.T, d *resetRunnerTokenTestController) {
				d.pushToWaitGroup(func() {
					d.mockResetToken(1, &common.ResetTokenResponse{
						Token:           "token2",
						TokenObtainedAt: time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC),
						TokenExpiresAt:  time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC),
					})
					d.mockConfigSave()
					d.runCommand.resetRunnerTokens()
				})

				d.handleRunAtCall(t, time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC))
				d.handleResetTokenRequest(t, 1, common.UnknownSystemID)

				event := d.awaitRunAtCall(t)

				d.stop()
				d.wait()

				assert.True(t, event.task.cancelled)
				assert.False(t, event.task.finished)

				runner := d.runCommand.configfile.Config().Runners[0]
				assert.Equal(t, "token2", runner.Token)
				assert.Equal(t, time.Date(2022, 1, 13, 0, 0, 0, 0, time.UTC), runner.TokenObtainedAt)
				assert.Equal(t, time.Date(2022, 1, 17, 0, 0, 0, 0, time.UTC), runner.TokenExpiresAt)
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			d := newResetRunnerTokenTestController(t)

			d.setRunners(tc.runners)

			tc.testProcedure(t, d)
			d.finish()
		})
	}
}

func TestRunCommand_configReloadingRegression(t *testing.T) {
	// fake config
	configName := filepath.Join(t.TempDir(), "config-reload-test")
	require.NoError(t, os.WriteFile(configName, nil, 0o777))

	c := &RunCommand{
		ConfigFile:           configName,
		configfile:           configfile.New(configName),
		runInterruptSignal:   make(chan os.Signal, 1),
		reloadSignal:         make(chan os.Signal, 1),
		configReloaded:       make(chan int, 1),
		reloadConfigInterval: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Counting discovered configuration reloads
	var configReloadedCount atomic.Int64
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				close(done)
				return
			case <-c.configReloaded:
				configReloadedCount.Add(1)
			default:
				c.updateConfig()
			}
		}
	}()

	// force reload twice
	require.NoError(t, c.reloadConfig())
	require.NoError(t, c.reloadConfig())

	// the counting goroutine also runs the automatic reload, so it must
	// drain both forced reloads before the mtime changes
	require.Eventually(t, func() bool {
		return configReloadedCount.Load() >= 2
	}, 3*time.Second, 10*time.Millisecond)

	// trigger automatic reload (by changing time of config file) and wait
	update := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(configName, update, update))

	// wait for automatic reload to land
	require.Eventually(t, func() bool {
		return configReloadedCount.Load() >= 3
	}, 3*time.Second, 10*time.Millisecond)

	// sleep for 5 times the reload config interval to make sure we don't reload
	// more than we should
	time.Sleep(c.reloadConfigInterval * 5)

	cancel()
	for len(c.configReloaded) > 0 {
		<-c.configReloaded
		configReloadedCount.Add(1)
	}
	<-done

	assert.Equal(t, int64(3), configReloadedCount.Load())
}

func TestRunCommand_configReloading(t *testing.T) {
	// This test is flaky on Win21H2 platform
	// Skipping until https://gitlab.com/gitlab-org/gitlab-runner/-/issues/37920 is resolved.
	helper_test.SkipIfGitLabCIOn(t, helper_test.OSWindows)

	_, cleanup := test.NewHook()
	defer cleanup()

	config := `concurrent = 1
check_interval = 1
log_level = "debug"
shutdown_timeout = 0`

	configChanged := `concurrent = 1
check_interval = 1
shutdown_timeout = 0`

	configName := filepath.Join(t.TempDir(), "config-reload-test")
	require.NoError(t, os.WriteFile(configName, []byte(config), 0o777))

	c := &RunCommand{
		ConfigFile:           configName,
		configfile:           configfile.New(configName),
		runInterruptSignal:   make(chan os.Signal, 1),
		reloadSignal:         make(chan os.Signal, 1),
		configReloaded:       make(chan int, 1),
		reloadConfigInterval: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Counting discovered configuration reloads
	var configReloadedCount atomic.Int64
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				wg.Done()
				return
			case <-c.configReloaded:
				configReloadedCount.Add(1)
			default:
				c.updateConfig()
			}
		}
	}()

	// force reload twice
	require.NoError(t, c.reloadConfig())
	require.NoError(t, c.reloadConfig())

	// trigger automatic reload (by changing time of config file) and wait
	file, err := os.OpenFile(configName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o777)
	require.NoError(t, err)
	_, err = file.WriteString(configChanged)
	require.NoError(t, err)
	file.Close()

	// sleep for 15 times the reload config interval to make sure we don't reload
	// more than we should
	time.Sleep(c.reloadConfigInterval * 15)

	cancel()
	for len(c.configReloaded) > 0 {
		<-c.configReloaded
		configReloadedCount.Add(1)
	}

	wg.Wait()

	assert.Equal(t, "info", logrus.GetLevel().String())
	assert.Equal(t, int64(3), configReloadedCount.Load())
}

func TestListenAddress(t *testing.T) {
	type source string

	const (
		configurationFromCli    source = "from-cli"
		configurationFromConfig source = "from-config"
	)

	examples := map[string]struct {
		address         string
		setAddress      bool
		expectedAddress string
		errorIsExpected bool
	}{
		"address-set-without-port": {"localhost", true, "localhost:9252", false},
		"port-set-without-address": {":1234", true, ":1234", false},
		"address-set-with-port":    {"localhost:1234", true, "localhost:1234", false},
		"address-is-empty":         {"", true, "", false},
		"address-is-invalid":       {"localhost::1234", true, "", true},
		"address-not-set":          {"", false, "", false},
	}

	for exampleName, example := range examples {
		for _, testType := range []source{configurationFromCli, configurationFromConfig} {
			t.Run(fmt.Sprintf("%s-%s", exampleName, testType), func(t *testing.T) {
				cfg := &common.Config{}
				var address string

				if example.setAddress {
					if testType == configurationFromCli {
						address = example.address
					} else {
						cfg.ListenAddress = example.address
					}
				}

				address, err := listenAddress(cfg, address)
				assert.Equal(t, example.expectedAddress, address)
				if example.errorIsExpected {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			})
		}
	}
}

func TestRequestBottleneckWarning(t *testing.T) {
	// The full sentence, not just the flag name: the assertions pin the reworded advice,
	// which is the user-visible change this MR makes.
	const adaptiveNote = "Raise 'request_concurrency' above 1 first; " +
		"'FF_USE_ADAPTIVE_REQUEST_CONCURRENCY' can then tune concurrency within that headroom. " +
		"Turn it back on to use it."

	tests := []struct {
		name                   string
		config                 *common.Config
		expectWarning          bool
		expectedWarnings       []string // Specific warning messages that must appear
		expectedAbsentWarnings []string // Warning messages that must NOT appear
		expectNote             bool     // Whether the adaptive-concurrency advisory note should appear
		description            string
	}{
		{
			name: "worker_starvation",
			config: &common.Config{
				Concurrent: 2,
				Runners: []*common.RunnerConfig{
					{RunnerCredentials: common.RunnerCredentials{Token: "runner1"}},
					{RunnerCredentials: common.RunnerCredentials{Token: "runner2"}},
					{RunnerCredentials: common.RunnerCredentials{Token: "runner3"}},
				},
			},
			expectWarning: true,
			// All three runners leave request_concurrency unset, so GetRequestConcurrency()
			// returns 1 and the request bottleneck fires too. Limit is 0, so build limit does not.
			expectedWarnings:       []string{"Worker starvation bottleneck", "Request bottleneck"},
			expectedAbsentWarnings: []string{"Build limit bottleneck"},
			description:            "Should warn when concurrent < runners",
		},
		{
			name: "request_bottleneck",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
					{
						RequestConcurrency: 1,
						Limit:              8,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck", "Build limit bottleneck"},
			expectNote:             true,
			description:            "Should warn about request bottleneck when adaptive concurrency is disabled",
		},
		{
			name: "build_limit_saturation",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						Limit:              2,
						RequestConcurrency: 1,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
					{
						Limit:              1,
						RequestConcurrency: 1,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Build limit bottleneck", "Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck"},
			expectNote:             true,
			description:            "Should warn about build limit saturation when adaptive concurrency is disabled",
		},
		{
			name: "multiple_scenarios",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              2,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
					{
						RequestConcurrency: 1,
						Limit:              1,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
					{
						RequestConcurrency: 2,
						Limit:              5,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner3"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.UseAdaptiveRequestConcurrency: false},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck", "Build limit bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck"},
			expectNote:             true,
			description:            "Should warn about multiple issues when adaptive concurrency is disabled",
		},
		{
			// request_concurrency=1 pins effective concurrency to 1 even with the flag on,
			// because acquireRequest clamps to min(adaptiveLimit, GetRequestConcurrency()).
			// The bottleneck warning must still fire; only the advisory note is suppressed.
			name: "warning_without_note_when_adaptive_concurrency_enabled_request_concurrency_1",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: true,
							},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck", "Build limit bottleneck"},
			expectNote:             false,
			description:            "Should warn about request bottleneck even when adaptive concurrency is enabled",
		},
		{
			// Default config: no FeatureFlags set means FF_USE_ADAPTIVE_REQUEST_CONCURRENCY
			// defaults to true, but request_concurrency=1 is still a genuine bottleneck.
			name: "warning_without_note_for_default_config_no_feature_flags_set",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						// No FeatureFlags set - simulates the actual default config
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck", "Build limit bottleneck"},
			expectNote:             false,
			description:            "Should warn for default config because request_concurrency=1 is a bottleneck",
		},
		{
			// Same clamping argument applies to the build-limit bottleneck path.
			name: "warning_without_note_when_adaptive_concurrency_enabled_build_limit_bottleneck",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              2,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: true,
							},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Build limit bottleneck", "Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck"},
			expectNote:             false,
			description:            "Should warn about build limit bottleneck even when adaptive concurrency is enabled",
		},
		{
			name: "warning_when_adaptive_concurrency_explicitly_disabled",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: false,
							},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck", "Build limit bottleneck"},
			expectNote:             true,
			description:            "Should warn about request bottleneck when adaptive concurrency is explicitly disabled",
		},
		{
			name: "healthy_configuration",
			config: &common.Config{
				Concurrent: 6,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 3,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
					},
					{
						RequestConcurrency: 2,
						Limit:              5,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
					},
				},
			},
			expectWarning:    false,
			expectedWarnings: nil,
			description:      "Should not warn for healthy configuration",
		},
		{
			name: "adequate_concurrent",
			config: &common.Config{
				Concurrent: 3,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 2,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
					},
					{
						RequestConcurrency: 2,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
					},
					{
						RequestConcurrency: 2,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner3"},
					},
				},
			},
			expectWarning:    false,
			expectedWarnings: nil,
			description:      "Should not warn when concurrent >= runners",
		},
		{
			// Worker starvation only, no request-concurrency bottleneck.
			// Both runners have request_concurrency=4 and the flag off — neither is a
			// bottleneck, so the advisory note must NOT fire even though the flag is off.
			name: "no_note_when_flag_off_but_no_request_concurrency_bottleneck",
			config: &common.Config{
				Concurrent: 1,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 4,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: false,
							},
						},
					},
					{
						RequestConcurrency: 4,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: false,
							},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Worker starvation bottleneck"},
			expectedAbsentWarnings: []string{"Request bottleneck", "Build limit bottleneck"},
			expectNote:             false,
			description:            "Note must not fire when flag is off but request_concurrency is already >1 (not a bottleneck)",
		},
		{
			// Mixed fleet.
			// runner1 has request_concurrency=1 with the flag ON (the actual bottleneck).
			// runner2 has request_concurrency=8 with the flag OFF (not a bottleneck).
			// The note must NOT fire: runner2 is not bottlenecked, and runner1 already has the flag on.
			name: "no_note_for_non_bottlenecked_runner_with_flag_off_in_mixed_fleet",
			config: &common.Config{
				Concurrent: 4,
				Runners: []*common.RunnerConfig{
					{
						RequestConcurrency: 1,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner1"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: true,
							},
						},
					},
					{
						RequestConcurrency: 8,
						Limit:              10,
						RunnerCredentials:  common.RunnerCredentials{Token: "runner2"},
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.UseAdaptiveRequestConcurrency: false,
							},
						},
					},
				},
			},
			expectWarning:          true,
			expectedWarnings:       []string{"Request bottleneck"},
			expectedAbsentWarnings: []string{"Worker starvation bottleneck", "Build limit bottleneck"},
			expectNote:             false,
			description:            "Note must not fire when the only runner with flag off is not a request-concurrency bottleneck",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook, cleanup := test.NewHook()
			defer cleanup()

			logrus.SetLevel(logrus.WarnLevel)
			logrus.SetOutput(io.Discard)

			cmd := RunCommand{
				configfile: configfile.New("", configfile.WithExistingConfig(tt.config),
					configfile.WithSystemID(common.UnknownSystemID)),
			}

			cmd.checkConfigConcurrency(tt.config)

			entries := hook.AllEntries()
			messages := make([]string, 0, len(entries))
			for _, entry := range entries {
				messages = append(messages, entry.Message)
			}
			logged := strings.Join(messages, "\n")

			if !tt.expectWarning {
				assert.NotContains(t, logged, "Long polling issues detected", tt.description)
				return
			}

			assert.Contains(t, logged, "CONFIGURATION: Long polling issues detected", tt.description)

			for _, expectedWarning := range tt.expectedWarnings {
				assert.Contains(t, logged, expectedWarning)
			}

			for _, absentWarning := range tt.expectedAbsentWarnings {
				assert.NotContains(t, logged, absentWarning)
			}

			if tt.expectNote {
				assert.Contains(t, logged, adaptiveNote)
			} else {
				assert.NotContains(t, logged, adaptiveNote)
			}
		})
	}
}

func TestRunCommand_prepareJob_HandlesUpdateAbort(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	mockTrace.On("Finish").Return()

	// Mock RequestJob to return a job
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	// Mock ProcessJob to return a trace
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	// Mock UpdateJob to return UpdateAbort
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	cmd := &RunCommand{
		network: network,
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	// When UpdateJob returns UpdateAbort, prepareJob should return nil
	assert.Nil(t, trace, "Should return nil trace when update is aborted")
	assert.Nil(t, err, "Should return nil error when update is aborted")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_prepareJob_PassesJobCredentialsToProcessJob(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:                   123,
		Token:                "job-token",
		JobScopedRunnerToken: "gljsrt-test",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	mockTrace.On("Finish").Return()

	jobCredentials := mock.MatchedBy(func(c *common.JobCredentials) bool {
		return c.ID == 123 && c.Token == "job-token" && c.JobScopedRunnerToken == "gljsrt-test"
	})

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, jobCredentials).Return(mockTrace, nil)
	// UpdateAbort ends prepareJob once the credentials have been passed on
	network.On("UpdateJob", *runner, jobCredentials, mock.Anything).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	cmd := &RunCommand{
		network: network,
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	assert.Nil(t, trace)
	assert.NoError(t, err)
}

func TestRunCommand_prepareJob_HandlesCancelRequested(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	mockTrace.On("Fail",
		common.ErrJobCanceled,
		common.JobFailureData{Reason: common.JobCanceled},
	).Return(nil)

	// Mock RequestJob to return a job
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	// Mock ProcessJob to return a trace
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	// Mock UpdateJob to return success but with CancelRequested=true
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateSucceeded, CancelRequested: true})

	configName := filepath.Join(t.TempDir(), "config-cancel")
	cmd := &RunCommand{
		network:    network,
		ConfigFile: configName,
		configfile: configfile.New(configName),
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	// When UpdateJob has CancelRequested=true, prepareJob should return nil
	assert.Nil(t, trace, "Should return nil trace when job is being canceled")
	assert.Nil(t, err, "Should return nil error when job is being canceled")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_prepareJob_ContinuesWhenUpdateSucceeds(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	mockTrace := &common.MockJobTrace{}
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()

	network := common.NewMockNetwork(t)
	// Mock RequestJob to return a job
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	// Mock UpdateJob to return success
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateSucceeded})
	// Mock ProcessJob to return a trace
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)

	cmd := &RunCommand{
		network: network,
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	// When UpdateJob succeeds, prepareJob should continue and return the trace
	assert.Equal(t, mockTrace, trace, "Should return the job trace when update succeeds")
	assert.Nil(t, err, "Should return no error when update succeeds")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_fetchJob_ReturnsNilWhenNoJob(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	network := common.NewMockNetwork(t)
	// Mock RequestJob to return no job
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(nil, true)

	cmd := &RunCommand{
		network: network,
	}

	response, _ := cmd.fetchJob(runner, nil)

	// When no job is available, fetchJob should return nil without calling UpdateJob
	assert.Nil(t, response, "Should return nil response when no job available")

	network.AssertExpectations(t)
}

func TestResolveSkipOIDCIfUnsupportedCloud(t *testing.T) {
	trueVal, falseVal := true, false

	tests := map[string]struct {
		cfg      *bool
		expected bool
	}{
		"unset defaults to skip":     {cfg: nil, expected: true},
		"explicit true keeps skip":   {cfg: &trueVal, expected: true},
		"explicit false is honoured": {cfg: &falseVal, expected: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveSkipOIDCIfUnsupportedCloud(tt.cfg))
		})
	}
}

type mockUsageStorage struct{ storeCalls int }

func (m *mockUsageStorage) Store(_ usage_log.Record) error { m.storeCalls++; return nil }
func (m *mockUsageStorage) Close() error                   { return nil }

func TestFinishBuildSkipsSyntheticBuilds(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{Token: "tok"},
	}

	newCmd := func() (*RunCommand, *mockUsageStorage) {
		mr := &RunCommand{
			buildsHelper: newBuildsHelper(),
			configfile: configfile.New("", configfile.WithExistingConfig(
				&common.Config{},
			), configfile.WithSystemID(common.UnknownSystemID)),
		}
		store := &mockUsageStorage{}
		mr.storeUsageLogger(store)
		return mr, store
	}

	newBuild := func(t *testing.T, synthetic bool) *common.Build {
		b, err := common.NewBuild(spec.Job{ID: 1}, runner, nil, nil, nil)
		require.NoError(t, err)
		b.Synthetic = synthetic
		return b
	}

	t.Run("synthetic build is not billed", func(t *testing.T) {
		mr, store := newCmd()
		b := newBuild(t, true)
		mr.buildsHelper.addBuild(b)

		mr.finishBuild(runner, b, logrus.Fields{})

		assert.Zero(t, store.storeCalls)
	})

	t.Run("real build is billed", func(t *testing.T) {
		mr, store := newCmd()
		b := newBuild(t, false)
		mr.buildsHelper.addBuild(b)

		mr.finishBuild(runner, b, logrus.Fields{})

		assert.Equal(t, 1, store.storeCalls)
	})
}

func TestUsageLoggerStoreLoadNil(t *testing.T) {
	mr := &RunCommand{}

	// Load from empty value should return nil without panic.
	assert.Nil(t, mr.loadUsageLogger())

	// Store nil should not panic.
	assert.NotPanics(t, func() {
		mr.storeUsageLogger(nil)
	})

	// Load after storing nil should return nil.
	assert.Nil(t, mr.loadUsageLogger())

	// Store a real writer, then nil again (simulates reload/close).
	mock := &mockUsageStorage{}
	mr.storeUsageLogger(mock)
	assert.Equal(t, mock, mr.loadUsageLogger())

	assert.NotPanics(t, func() {
		mr.storeUsageLogger(nil)
	})
	assert.Nil(t, mr.loadUsageLogger())
}

func TestRunCommand_prepareJob_CancelRequestedReportsFinalState(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()

	// The crucial expectation: Fail must be called with JobCanceled, NOT Finish.
	mockTrace.On("Fail",
		common.ErrJobCanceled,
		common.JobFailureData{Reason: common.JobCanceled},
	).Return(nil).Once()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateSucceeded, CancelRequested: true})

	configName := filepath.Join(t.TempDir(), "config-cancel-final-state")
	cmd := &RunCommand{
		network:    network,
		ConfigFile: configName,
		configfile: configfile.New(configName),
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	assert.Nil(t, trace, "Should return nil trace when cancel was requested")
	assert.Nil(t, err, "Should return nil error when cancel was requested")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_prepareJob_UpdateAbortStillFinishesWithoutFinalState(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	// The crucial expectation: Finish is called, NOT Fail.
	mockTrace.On("Finish").Return().Once()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	configName := filepath.Join(t.TempDir(), "config-update-abort")
	cmd := &RunCommand{
		network:    network,
		ConfigFile: configName,
		configfile: configfile.New(configName),
	}

	response, _ := cmd.fetchJob(runner, nil)
	require.Equal(t, jobData, response)
	trace, err := cmd.prepareJob(runner, response)

	assert.Nil(t, trace, "Should return nil trace when update is aborted")
	assert.Nil(t, err, "Should return nil error when update is aborted")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_processBuildOnRunner_ReleasesRequestSlotBeforeUpdateJob(t *testing.T) {
	runner := &common.RunnerConfig{
		RequestConcurrency: 1,
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	updateStarted := make(chan struct{})
	releaseUpdate := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseUpdate:
		default:
			close(releaseUpdate)
		}
	})

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	mockTrace.On("Finish").Return().Once()

	provider := common.NewMockExecutorProvider(t)
	provider.On("GetFeatures", mock.Anything).Return(nil).Once()
	provider.On("Acquire", runner).Return(nil, nil).Maybe()
	provider.On("Release", runner, mock.Anything).Return().Maybe()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true).Once()
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil).Once()
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Run(func(mock.Arguments) {
			close(updateStarted)
			<-releaseUpdate
		}).
		Return(common.UpdateJobResult{State: common.UpdateAbort}).Once()

	configName := filepath.Join(t.TempDir(), "config-release-request")
	cmd := &RunCommand{
		network:      network,
		ConfigFile:   configName,
		configfile:   configfile.New(configName),
		buildsHelper: newBuildsHelper(),
	}

	require.True(t, cmd.buildsHelper.acquireRequest(runner))

	done := make(chan error, 1)
	go func() {
		done <- cmd.processBuildOnRunner(runner, nil, provider, nil, func() {})
	}()

	select {
	case <-updateStarted:
	case err := <-done:
		require.FailNow(t, "processBuildOnRunner returned before UpdateJob", "err: %v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for UpdateJob")
	}
	assert.True(t, cmd.buildsHelper.acquireRequest(runner), "request slot should be released before UpdateJob runs")
	close(releaseUpdate)

	require.NoError(t, <-done)
	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunCommand_processBuildOnRunner_AdaptiveConcurrencyUsesFetchJobOutcome(t *testing.T) {
	runner := &common.RunnerConfig{
		RequestConcurrency: 4,
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
		RunnerSettings: common.RunnerSettings{
			FeatureFlags: map[string]bool{
				featureflags.UseAdaptiveRequestConcurrency: true,
			},
		},
	}

	jobData := &spec.Job{
		ID:    124,
		Token: "job-token",
	}

	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetFailuresCollector", mock.Anything).Return()
	mockTrace.On("Finish").Return().Once()

	provider := common.NewMockExecutorProvider(t)
	provider.On("GetFeatures", mock.Anything).Return(nil).Once()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true).Once()
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil).Once()
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateAbort}).Once()

	configName := filepath.Join(t.TempDir(), "config-adaptive-signal")
	cmd := &RunCommand{
		network:      network,
		ConfigFile:   configName,
		configfile:   configfile.New(configName),
		buildsHelper: newBuildsHelper(),
	}

	require.True(t, cmd.buildsHelper.acquireRequest(runner))
	counter := cmd.buildsHelper.getRunnerCounter(runner)
	counter.adaptiveConcurrencyLimit = 2

	require.NoError(t, cmd.processBuildOnRunner(runner, nil, provider, nil, func() {}))
	assert.InDelta(t, 2.2, counter.adaptiveConcurrencyLimit, 0.001)

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

type warmupTestProvider struct {
	*common.MockExecutorProvider
	ready   bool
	pending string
	served  []*common.RunnerConfig
}

func (p *warmupTestProvider) WarmupReady(runners []*common.RunnerConfig) (bool, string) {
	p.served = runners
	return p.ready, p.pending
}

func TestServeHealthReady(t *testing.T) {
	machineRunner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{Token: "machine-token"},
		RunnerSettings:    common.RunnerSettings{Executor: "docker+machine"},
	}
	shellRunner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{Token: "shell-token"},
		RunnerSettings:    common.RunnerSettings{Executor: "shell"},
	}

	newCmd := func(t *testing.T, provider common.ExecutorProvider) *RunCommand {
		return &RunCommand{
			executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{
				"docker+machine": provider,
				"shell":          common.NewMockExecutorProvider(t),
			}),
			configfile: configfile.New("", configfile.WithExistingConfig(
				&common.Config{Runners: []*common.RunnerConfig{machineRunner, shellRunner}},
			), configfile.WithSystemID(common.UnknownSystemID)),
		}
	}

	probe := func(mr *RunCommand) (int, string) {
		rec := httptest.NewRecorder()
		mr.serveHealthReady(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
		return rec.Code, rec.Body.String()
	}

	t.Run("503 while boot-verify is pending", func(t *testing.T) {
		provider := &warmupTestProvider{MockExecutorProvider: common.NewMockExecutorProvider(t), ready: true}
		mr := newCmd(t, provider)

		code, body := probe(mr)
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, "boot-verify pending\n", body)
		assert.Nil(t, provider.served)
	})

	t.Run("200 when the provider has no warm-up", func(t *testing.T) {
		mr := newCmd(t, common.NewMockExecutorProvider(t))
		mr.bootVerifyReady.Store(true)

		code, body := probe(mr)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "ready\n", body)
	})

	t.Run("503 with the warm-up body while the pool is short", func(t *testing.T) {
		provider := &warmupTestProvider{
			MockExecutorProvider: common.NewMockExecutorProvider(t),
			pending:              "warm-up: booted 61/120 (machine-t)",
		}
		mr := newCmd(t, provider)
		mr.bootVerifyReady.Store(true)

		code, body := probe(mr)
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, "warm-up: booted 61/120 (machine-t)\n", body)
		assert.Equal(t, []*common.RunnerConfig{machineRunner}, provider.served)
	})

	t.Run("200 once warm-up reports ready and after it stops reporting ready", func(t *testing.T) {
		provider := &warmupTestProvider{MockExecutorProvider: common.NewMockExecutorProvider(t), pending: "warm-up: booted 0/120 (machine-t)"}
		mr := newCmd(t, provider)
		mr.bootVerifyReady.Store(true)

		code, _ := probe(mr)
		assert.Equal(t, http.StatusServiceUnavailable, code)

		provider.ready = true
		code, body := probe(mr)
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, "ready\n", body)

		provider.ready = false
		provider.served = nil
		code, _ = probe(mr)
		assert.Equal(t, http.StatusOK, code)
		assert.Nil(t, provider.served)
	})
}

func TestRunCommand_beginShutdownOfExecutorProviders(t *testing.T) {
	config := &common.Config{User: "git"}

	aware := common.NewMockShutdownAwareExecutorProvider(t)
	aware.EXPECT().BeginShutdown(config).Once()

	// Managed and plain providers are not asked; an unexpected call fails the mock.
	managed := common.NewMockManagedExecutorProvider(t)
	plain := common.NewMockExecutorProvider(t)

	type awareProvider struct {
		common.ExecutorProvider
		*common.MockShutdownAwareExecutorProvider
	}
	type managedProvider struct {
		common.ExecutorProvider
		*common.MockManagedExecutorProvider
	}

	cmd := RunCommand{
		executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{
			"aware":   awareProvider{plain, aware},
			"managed": managedProvider{plain, managed},
			"plain":   plain,
		}),
		configfile: configfile.New("", configfile.WithExistingConfig(config), configfile.WithSystemID(common.UnknownSystemID)),
	}

	cmd.beginShutdownOfExecutorProviders()
}

// TestRunCommand_updateWorkers_ZeroConcurrent covers the fatal line emitted when `concurrent` is
// below 1. The message must be the explanation, not the return values of fmt.Printf.
func TestRunCommand_updateWorkers_ZeroConcurrent(t *testing.T) {
	hook, cleanup := test.NewHook()
	defer cleanup()

	origOut := logrus.StandardLogger().Out
	origExit := logrus.StandardLogger().ExitFunc
	logrus.SetOutput(io.Discard)
	exitCode := -1
	logrus.StandardLogger().ExitFunc = func(code int) { exitCode = code }
	t.Cleanup(func() {
		logrus.SetOutput(origOut)
		logrus.StandardLogger().ExitFunc = origExit
	})

	cmd := RunCommand{
		buildsHelper:      newBuildsHelper(),
		configfile:        configfile.New("", configfile.WithExistingConfig(&common.Config{Concurrent: 0})),
		runnerWorkerSlots: prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_worker_slots"}),
	}

	workerIndex := 0
	assert.Nil(t, cmd.updateWorkers(&workerIndex, make(chan int), make(chan bool)))
	assert.Equal(t, 1, exitCode)

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	assert.Equal(t, logrus.FatalLevel, entry.Level)
	assert.Contains(t, entry.Message, "'concurrent = 0' means that no jobs will be processed")
	assert.EqualValues(t, 0, entry.Data["max_builds"])
}

// TestRunCommand_checkConfig_LogsLoadError covers a config file that changed on disk but cannot
// be loaded. The failure must be logged with the error as a field, not appended to the message.
func TestRunCommand_checkConfig_LogsLoadError(t *testing.T) {
	hook, cleanup := test.NewHook()
	defer cleanup()

	origOut := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() { logrus.SetOutput(origOut) })

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("concurrent = [not toml"), 0o600))

	cmd := RunCommand{
		ConfigFile:   cfgPath,
		healthHelper: newHealthHelper(),
		buildsHelper: newBuildsHelper(),
		configfile:   configfile.New(cfgPath, configfile.WithExistingConfig(&common.Config{})),
	}

	require.Error(t, cmd.checkConfig())

	entry := hook.LastEntry()
	require.NotNil(t, entry)
	assert.Equal(t, logrus.ErrorLevel, entry.Level)
	assert.Equal(t, "Failed to load config", entry.Message)
	loggedErr, ok := entry.Data[logrus.ErrorKey].(error)
	require.True(t, ok, "load error must be an error field, not message text: %v", entry.Data)
	assert.Error(t, loggedErr)
}

func TestRunCommand_processRunner_LogsJobURL(t *testing.T) {
	hook, cleanup := test.NewHook()
	defer cleanup()

	origLevel := logrus.GetLevel()
	origOut := logrus.StandardLogger().Out
	logrus.SetLevel(logrus.DebugLevel)
	logrus.SetOutput(io.Discard)
	t.Cleanup(func() {
		logrus.SetLevel(origLevel)
		logrus.SetOutput(origOut)
	})

	const (
		expectedJobURL  = "https://gitlab.example.com/group/project/-/jobs/42"
		expectedRepoURL = "https://gitlab.example.com/group/project.git"
	)

	cfg := common.RunnerConfig{
		RequestConcurrency: 1,
		RunnerSettings: common.RunnerSettings{
			Executor: "multi-runner-job-url",
		},
	}

	mJobTrace := common.NewMockLightJobTrace(t)
	mJobTrace.On("SetFailuresCollector", mock.Anything)
	mJobTrace.On("IsStdout").Return(false)
	mJobTrace.On("SetCancelFunc", mock.Anything)
	mJobTrace.On("SetAbortFunc", mock.Anything)
	mJobTrace.On("SetDebugModeEnabled", mock.Anything)
	mJobTrace.On("Success").Return(nil)

	mNetwork := common.NewMockNetwork(t)
	mNetwork.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).Return(&spec.Job{
		ID:      42,
		JobInfo: spec.JobInfo{Name: "test-job"},
		GitInfo: spec.GitInfo{RepoURL: "https://user:pass@gitlab.example.com/group/project.git"},
		Steps: []spec.Step{
			{Name: "script", Script: spec.StepScript{"echo"}, Timeout: 15},
		},
	}, true)
	mNetwork.On("UpdateJob", mock.Anything, mock.Anything, mock.Anything).
		Return(common.UpdateJobResult{State: common.UpdateSucceeded})
	mNetwork.On("ProcessJob", mock.Anything, mock.MatchedBy(func(c *common.JobCredentials) bool {
		return c.ID == 42 && c.JobURL == expectedJobURL
	})).Return(mJobTrace, nil)

	e := common.NewMockExecutor(t)
	e.On("Prepare", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	e.On("Cleanup").Maybe()
	e.On("Shell").Return(&common.ShellScriptInfo{Shell: "script-shell"})
	e.On("Finish", mock.Anything).Maybe()
	e.On("Run", mock.Anything).Return(nil)

	p := common.NewMockExecutorProvider(t)
	p.On("Acquire", mock.Anything).Return(nil, nil)
	p.On("Release", mock.Anything, mock.Anything).Return(nil).Maybe()
	p.On("GetFeatures", mock.Anything).Return(nil)
	p.On("Create").Return(e)

	cmd := RunCommand{
		network:           mNetwork,
		executorProviders: executors.NewProviderRegistry(map[string]common.ExecutorProvider{"multi-runner-job-url": p}),
		buildsHelper:      newBuildsHelper(),
		configfile: configfile.New("", configfile.WithExistingConfig(
			&common.Config{User: "git"},
		), configfile.WithSystemID(common.UnknownSystemID)),
	}
	cmd.buildsHelper.getRunnerCounter(&cfg).adaptiveConcurrencyLimit = 100

	require.NoError(t, cmd.processRunner(0, &cfg, make(chan *common.RunnerConfig)))

	for _, message := range []string{"Added job to processing list", "Removed job from processing list"} {
		var found *logrus.Entry
		for _, entry := range hook.AllEntries() {
			if entry.Message == message {
				found = entry
				break
			}
		}

		require.NotNil(t, found, "missing log entry %q", message)
		assert.EqualValues(t, 42, found.Data["job"], message)
		assert.Equal(t, expectedJobURL, found.Data["job_url"], message)
		assert.Equal(t, "test-job", found.Data["job_name"], message)
		assert.Equal(t, expectedRepoURL, found.Data["repo_url"], message)
	}
}

func TestRunCommand_Collect_concurrentCarriesSystemID(t *testing.T) {
	cmd := RunCommand{
		healthHelper: newHealthHelper(),
		buildsHelper: newBuildsHelper(),
		configfile: configfile.New("", configfile.WithExistingConfig(
			&common.Config{Concurrent: 5},
		), configfile.WithSystemID("test-system-id")),
	}
	cmd.setupInternalMetrics()

	expected := `
# HELP gitlab_runner_concurrent The current value of concurrent setting
# TYPE gitlab_runner_concurrent gauge
gitlab_runner_concurrent{system_id="test-system-id"} 5
`

	require.NoError(t, testutil.CollectAndCompare(&cmd, strings.NewReader(expected), "gitlab_runner_concurrent"))
}
