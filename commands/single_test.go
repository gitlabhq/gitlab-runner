//go:build !integration

package commands

import (
	"context"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	clihelpers "gitlab.com/gitlab-org/golang-cli-helpers"

	"gitlab.com/gitlab-org/gitlab-runner/commands/internal/configfile"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
)

func init() {
	s := common.MockShell{}
	s.On("GetName").Return("script-shell")
	s.On("IsDefault").Return(false).Maybe()
	s.On("GenerateScript", mock.Anything, mock.Anything, mock.Anything).Return("script", nil)
	common.RegisterShell(&s)
}

type jobSimulation func(mock.Arguments)

func TestSingleRunnerSigquit(t *testing.T) {
	var sendQuitSignal func()

	job := func(_ mock.Arguments) {
		sendQuitSignal()
		// simulate some real work while while sigquit get handled
		time.Sleep(time.Second)
	}

	single := mockingExecutionStack(t, "test-sigquit", 1, job)

	sendQuitSignal = func() {
		single.interruptSignals <- syscall.SIGQUIT
	}

	single.Execute(nil)
}

func TestSingleRunnerMaxBuilds(t *testing.T) {
	maxBuilds := 7

	single := mockingExecutionStack(t, "test-max-build", maxBuilds, nil)

	single.Execute(nil)
}

// run-single waits for the final job updates while its signal handler still
// runs, so the shutdown timeout ends a wait that takes too long.
func TestSingleRunnerShutdownTimeoutCoversFinalUpdates(t *testing.T) {
	exited := make(chan struct{})
	logger := logrus.StandardLogger()
	exitFunc := logger.ExitFunc
	logger.ExitFunc = func(int) { close(exited) }
	t.Cleanup(func() { logger.ExitFunc = exitFunc })

	single := mockingExecutionStack(t, "test-final-update-timeout", 1, nil)
	single.ShutdownTimeout = 1

	for _, call := range single.network.(*common.MockNetwork).ExpectedCalls {
		if call.Method != "WaitForFinalUpdates" {
			continue
		}
		call.Run(func(mock.Arguments) {
			single.interruptSignals <- syscall.SIGTERM
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Error("shutdown timeout did not end the wait for final job updates")
			}
		})
	}

	single.Execute(nil)
}

func TestRunSingleCommand_ShutdownTimeoutFlag(t *testing.T) {
	tests := map[string]struct {
		args     []string
		expected time.Duration
	}{
		"not set":  {expected: common.DefaultShutdownTimeout},
		"zero":     {args: []string{"--shutdown-timeout", "0"}, expected: common.DefaultShutdownTimeout},
		"positive": {args: []string{"--shutdown-timeout", "10"}, expected: 10 * time.Second},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := &RunSingleCommand{}
			app := cli.NewApp()
			app.Flags = clihelpers.GetFlagsFromStruct(cmd)
			app.Action = func(*cli.Context) {}

			require.NoError(t, app.Run(append([]string{"run-single"}, tc.args...)))
			assert.Equal(t, tc.expected, cmd.getShutdownTimeout())
		})
	}
}

func TestConfigFile(t *testing.T) {
	// create config file
	config_file, err := os.CreateTemp("", "gitlab-runner-test")
	require.NoError(t, err)
	filename := config_file.Name()
	defer os.Remove(filename)
	// fill config file with multiple runners
	_, err = config_file.WriteString(`[[runners]]
	name = "runner"
	token= "t1"
	url = "https://example.com/"
	executor = "shell"
	[[runners]]
	name = "runner2"
	token = "t2"
	url = "https://example.com/"
	executor = "shell"`)
	require.NoError(t, err)
	err = config_file.Close()
	require.NoError(t, err)
	// create command config for runner2
	config := RunSingleCommand{ConfigFile: filename, RunnerName: "runner2"}

	config.HandleArgs()

	assert.Equal(t, "t2", config.Token)
}

func newRunSingleCommand(executorName string, network common.Network) *RunSingleCommand {
	systemID, _ := configfile.GenerateUniqueSystemID()

	return &RunSingleCommand{
		network: network,
		RunnerConfig: common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: executorName,
			},
			RunnerCredentials: common.RunnerCredentials{
				URL:   "http://example.com",
				Token: "_test_token_",
			},
			SystemID: systemID,
		},
		interruptSignals: make(chan os.Signal),
	}
}

func mockingExecutionStack(
	t *testing.T,
	executorName string,
	maxBuilds int,
	job jobSimulation,
) *RunSingleCommand {
	// mocking the whole stack
	e := common.NewMockExecutor(t)
	p := common.NewMockExecutorProvider(t)
	mockNetwork := common.NewMockNetwork(t)

	// Network
	jobData := spec.Job{}
	_, cancel := context.WithCancel(t.Context())
	jobTrace := common.Trace{Writer: io.Discard}
	jobTrace.SetCancelFunc(cancel)
	jobTrace.SetAbortFunc(cancel)
	mockNetwork.On("RequestJob", mock.Anything, mock.Anything, mock.Anything).Return(&jobData, true).Times(maxBuilds)
	// Mock UpdateJob to return success for existing tests
	mockNetwork.On("UpdateJob", mock.Anything, mock.Anything, mock.Anything).Return(common.UpdateJobResult{State: common.UpdateSucceeded}).Times(maxBuilds)
	processJob := mockNetwork.On("ProcessJob", mock.Anything, mock.Anything).Return(&jobTrace, nil).Times(maxBuilds)
	mockNetwork.On("WaitForFinalUpdates").Once()
	if job != nil {
		processJob.Run(job)
	}

	// ExecutorProvider
	p.On("GetFeatures", mock.Anything).Return(nil).Times(maxBuilds)

	p.On("Create").Return(e).Times(maxBuilds)
	p.On("Acquire", mock.Anything).Return(common.NewMockExecutorData(t), nil).Times(maxBuilds)
	p.On("Release", mock.Anything, mock.Anything).Return(nil).Times(maxBuilds)

	// Executor
	e.On("Prepare", mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(maxBuilds)
	e.On("Finish", nil).Times(maxBuilds)
	e.On("Cleanup").Times(maxBuilds)

	// Run script successfully
	e.On("Shell").Return(&common.ShellScriptInfo{Shell: "script-shell"})
	e.On("Run", mock.Anything).Return(nil)

	single := newRunSingleCommand(executorName, mockNetwork)
	single.executorProviders = executors.NewProviderRegistry(map[string]common.ExecutorProvider{executorName: p})
	single.MaxBuilds = maxBuilds

	t.Cleanup(cancel)

	return single
}

func TestRunSingleCommand_processBuild_HandlesUpdateAbort(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	p := common.NewMockExecutorProvider(t)
	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetDebugModeEnabled", false).Return()
	mockTrace.On("Finish").Return()

	// Mock RequestJob to return a job
	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	// Mock ProcessJob to return a trace
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	// Mock UpdateJob to return UpdateAbort
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	cmd := &RunSingleCommand{
		RunnerConfig: *runner,
		network:      network,
	}

	err := cmd.processBuild(common.NewMockExecutorData(t), make(chan os.Signal), p)

	// When UpdateJob returns UpdateAbort, processBuild should return nil (no error)
	assert.Nil(t, err, "Should return no error when update is aborted")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunSingleCommand_processBuild_HandlesCancelRequested(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	p := common.NewMockExecutorProvider(t)
	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetDebugModeEnabled", false).Return()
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

	cmd := &RunSingleCommand{
		RunnerConfig: *runner,
		network:      network,
	}

	err := cmd.processBuild(common.NewMockExecutorData(t), make(chan os.Signal), p)

	// When UpdateJob has CancelRequested=true, processBuild should return nil (no error)
	assert.Nil(t, err, "Should return no error when job is being canceled")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunSingleCommand_processBuild_CancelRequestedReportsFinalState(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	p := common.NewMockExecutorProvider(t)
	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetDebugModeEnabled", false).Return()

	// The crucial expectation: Fail must be called with JobCanceled, NOT Finish.
	mockTrace.On("Fail",
		common.ErrJobCanceled,
		common.JobFailureData{Reason: common.JobCanceled},
	).Return(nil).Once()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateSucceeded, CancelRequested: true})

	cmd := &RunSingleCommand{
		RunnerConfig: *runner,
		network:      network,
	}

	err := cmd.processBuild(common.NewMockExecutorData(t), make(chan os.Signal), p)

	assert.Nil(t, err, "Should return no error when cancel was requested")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunSingleCommand_processBuild_UpdateAbortStillFinishesWithoutFinalState(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:    123,
		Token: "job-token",
	}

	p := common.NewMockExecutorProvider(t)
	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetDebugModeEnabled", false).Return()
	// The crucial expectation: Finish is called, NOT Fail.
	mockTrace.On("Finish").Return().Once()

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, mock.AnythingOfType("*common.JobCredentials")).Return(mockTrace, nil)
	network.On("UpdateJob", *runner, mock.AnythingOfType("*common.JobCredentials"), mock.AnythingOfType("common.UpdateJobInfo")).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	cmd := &RunSingleCommand{
		RunnerConfig: *runner,
		network:      network,
	}

	err := cmd.processBuild(common.NewMockExecutorData(t), make(chan os.Signal), p)

	assert.Nil(t, err, "Should return no error when update is aborted")

	network.AssertExpectations(t)
	mockTrace.AssertExpectations(t)
}

func TestRunSingleCommand_processBuild_PassesJobCredentialsToProcessJob(t *testing.T) {
	runner := &common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			Token: "test-token",
		},
	}

	jobData := &spec.Job{
		ID:                   123,
		Token:                "job-token",
		JobScopedRunnerToken: "gljsrt-test",
		GitInfo:              spec.GitInfo{RepoURL: "https://user:pass@gitlab.example.com/group/project.git"},
	}

	p := common.NewMockExecutorProvider(t)
	network := common.NewMockNetwork(t)
	mockTrace := common.NewMockJobTrace(t)
	mockTrace.On("SetDebugModeEnabled", false).Return()
	mockTrace.On("Finish").Return()

	jobCredentials := mock.MatchedBy(func(c *common.JobCredentials) bool {
		return c.ID == 123 && c.JobURL == "https://gitlab.example.com/group/project/-/jobs/123" &&
			c.Token == "job-token" && c.JobScopedRunnerToken == "gljsrt-test"
	})

	network.On("RequestJob", mock.Anything, *runner, mock.Anything).Return(jobData, true)
	network.On("ProcessJob", *runner, jobCredentials).Return(mockTrace, nil)
	network.On("UpdateJob", *runner, jobCredentials, mock.Anything).
		Return(common.UpdateJobResult{State: common.UpdateAbort})

	cmd := &RunSingleCommand{
		RunnerConfig: *runner,
		network:      network,
	}

	err := cmd.processBuild(common.NewMockExecutorData(t), make(chan os.Signal), p)
	assert.NoError(t, err)

	network.AssertExpectations(t)
}
