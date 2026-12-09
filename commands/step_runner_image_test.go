//go:build !integration

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
)

func TestStepRunnerImageDeprecationCLI(t *testing.T) {
	const image = "example.invalid/step-runner:custom"

	for _, command := range []string{"register", "run-single"} {
		t.Run(command, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				args []string
				env  string
				want int
			}{
				{name: "unset"},
				{name: "flag", args: []string{"--step-runner-image", image}, want: 1},
				{name: "environment", env: image, want: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("STEP_RUNNER_IMAGE", tc.env)
					runStepRunnerImageCommand(t, command, tc.args, tc.want)
				})
			}
		})
	}

	t.Run("register with a configuration template", func(t *testing.T) {
		t.Setenv("STEP_RUNNER_IMAGE", "")
		path := filepath.Join(t.TempDir(), "template.toml")
		template := "[[runners]]\nstep_runner_image = \"" + image + "\"\n"
		require.NoError(t, os.WriteFile(path, []byte(template), 0o600))

		runStepRunnerImageCommand(t, "register", []string{"--template-config", path}, 1)
	})

	t.Run("run-single with a configured runner", func(t *testing.T) {
		t.Setenv("STEP_RUNNER_IMAGE", "")
		path := filepath.Join(t.TempDir(), "config.toml")
		config := `[[runners]]
name = "configured-runner"
url = "https://example.invalid"
token = "test-token"
executor = "shell"
step_runner_image = "` + image + `"
`
		require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
		runStepRunnerImageCommand(t, "run-single", []string{"--config", path, "--runner", "configured-runner"}, 1)
	})
}

func runStepRunnerImageCommand(t *testing.T, command string, args []string, wantWarnings int) {
	t.Helper()

	logger := logrus.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(previousHooks) })
	hook := logrustest.NewGlobal()

	app := cli.NewApp()
	commandArgs := []string{"gitlab-runner", command, "--url", "https://example.invalid", "--executor", "shell"}
	var configFile string
	switch command {
	case "register":
		configFile = filepath.Join(t.TempDir(), "config.toml")
		const existing = `[[runners]]
name = "existing-runner"
step_runner_image = "example.invalid/step-runner:existing"
`
		require.NoError(t, os.WriteFile(configFile, []byte(existing), 0o600))
		wantWarnings++ // Loading the existing runner still issues its own warning.

		network := common.NewMockNetwork(t)
		network.On("VerifyRunner", mock.Anything, mock.Anything, mock.Anything).
			Return(&common.VerifyRunnerResponse{ID: 1}, nil).Once()
		providers := executors.NewProviderRegistry(map[string]common.ExecutorProvider{"shell": common.NewMockExecutorProvider(t)})
		app.Commands = []cli.Command{NewRegisterCommand(network, providers)}
		commandArgs = append(commandArgs, "--token", "glrt-test-token", "--non-interactive", "--leave-runner",
			"--name", "test-runner", "--config", configFile)
	case "run-single":
		cmd := mockingExecutionStack(t, "shell", 1, nil)
		app.Commands = []cli.Command{common.NewCommand(command, "start single runner", cmd)}
		commandArgs = append(commandArgs, "--token", "test-token", "--max-builds", "1")
	}

	require.NoError(t, app.Run(append(commandArgs, args...)))

	var warnings int
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.WarnLevel && strings.Contains(entry.Message, "step_runner_image setting is deprecated") {
			warnings++
		}
	}
	assert.Equal(t, wantWarnings, warnings, "step_runner_image deprecation warnings")
	if configFile != "" {
		assertSavedStepRunnerImages(t, configFile)
	}
}

func assertSavedStepRunnerImages(t *testing.T, configFile string) {
	t.Helper()

	var saved struct {
		Runners []struct {
			Name            string
			StepRunnerImage *string `toml:"step_runner_image"`
		}
	}
	_, err := toml.DecodeFile(configFile, &saved)
	require.NoError(t, err)
	require.Len(t, saved.Runners, 2)
	assert.Equal(t, "existing-runner", saved.Runners[0].Name)
	require.NotNil(t, saved.Runners[0].StepRunnerImage)
	assert.Equal(t, "example.invalid/step-runner:existing", *saved.Runners[0].StepRunnerImage)
	assert.Equal(t, "test-runner", saved.Runners[1].Name)
	assert.Nil(t, saved.Runners[1].StepRunnerImage)
}
