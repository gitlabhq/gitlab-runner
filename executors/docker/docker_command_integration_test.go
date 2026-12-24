//go:build integration

package docker_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"fmt"
	"io"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/strslice"
	"github.com/moby/moby/api/types/volume"
	mobyclient "github.com/moby/moby/client"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/cache/cacheconfig"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/buildtest"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	docker_executor "gitlab.com/gitlab-org/gitlab-runner/executors/docker"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/prebuilt"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/container/services"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/container/windows"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/test"
	"gitlab.com/gitlab-org/gitlab-runner/shells"
	"gitlab.com/gitlab-org/gitlab-runner/shells/shellstest"
)

// Specifying container image platform requires API version >= 1.41
const minDockerDaemonVersion = "1.41"

var (
	getDefaultWindowsImageOnce sync.Once
	defaultWindowsImage        string
)

var windowsDockerImageTagMappings = map[string]string{
	windows.V1809: "ltsc2019",
	windows.V21H2: "ltsc2022",
}

func TestMain(m *testing.M) {
	prebuilt.PrebuiltImagesPaths = []string{"../../out/helper-images/"}

	os.Exit(m.Run())
}

// safeBuffer is used for tests that are writing build logs to a buffer and
// reading the build logs waiting for a log line.
type safeBuffer struct {
	buf *bytes.Buffer
	mu  sync.RWMutex
}

func newSafeBuffer() *safeBuffer {
	return &safeBuffer{
		buf: &bytes.Buffer{},
		mu:  sync.RWMutex{},
	}
}

func (s *safeBuffer) Read(p []byte) (n int, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buf.Read(p)
}

func (s *safeBuffer) Write(p []byte) (n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buf.String()
}

func TestDockerCommandMultistepBuild(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		buildGetter    func() (spec.Job, error)
		expectedOutput []string
		unwantedOutput []string
		errExpected    bool
	}{
		"Successful build with release and after_script step": {
			buildGetter: common.GetRemoteSuccessfulMultistepBuild,
			expectedOutput: []string{
				"echo Hello World",
				"echo Release",
				"echo After Script",
			},
			errExpected: false,
		},
		"Failure on script step. Release is skipped. After script runs.": {
			buildGetter: func() (spec.Job, error) {
				return common.GetRemoteFailingMultistepBuild(spec.StepNameScript)
			},
			expectedOutput: []string{
				"echo Hello World",
				"echo After Script",
			},
			unwantedOutput: []string{
				"echo Release",
			},
			errExpected: true,
		},
		"Failure on release step. After script runs.": {
			buildGetter: func() (spec.Job, error) {
				return common.GetRemoteFailingMultistepBuild("release")
			},
			expectedOutput: []string{
				"echo Hello World",
				"echo Release",
				"echo After Script",
			},
			errExpected: true,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			build := getBuildForOS(t, tt.buildGetter)

			var buf bytes.Buffer
			err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buf})

			out := buf.String()
			for _, output := range tt.expectedOutput {
				assert.Contains(t, out, output)
			}

			for _, output := range tt.unwantedOutput {
				assert.NotContains(t, out, output)
			}

			if tt.errExpected {
				var buildErr *common.BuildError
				assert.ErrorAs(t, err, &buildErr)
				assert.Equal(t, 1, buildErr.ExitCode)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func getBuildForOS(t *testing.T, getJobResp func() (spec.Job, error)) common.Build {
	jobResp, err := getJobResp()
	require.NoError(t, err)

	build := common.Build{
		Job:              jobResp,
		Runner:           getRunnerConfigForOS(t),
		ExecutorProvider: docker_executor.NewProvider(),
	}

	return build
}

func getRunnerConfigForOS(t *testing.T) *common.RunnerConfig {
	executor := "docker"
	image := common.TestAlpineImage
	shell := "bash"

	if runtime.GOOS == "windows" {
		shell = shells.SNPowershell
		image = getDefaultWindowsImage(t)
	}

	return &common.RunnerConfig{
		RunnerSettings: common.RunnerSettings{
			Executor: executor,
			Shell:    shell,
			Docker: &common.DockerConfig{
				Image:      image,
				PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
			},
			Cache: &cacheconfig.Config{},
		},
		RunnerCredentials: common.RunnerCredentials{
			Token: fmt.Sprintf("%x", md5.Sum([]byte(t.Name()))),
		},
	}
}

// windowsDockerImageTag checks the specified kernel version to see if it's one of the
// supported Windows version. If true, it maps a compatible mcr.microsoft.com Docker image tag.
// UnsupportedWindowsVersionError is returned when no supported Windows version
// is found in the string.
func windowsDockerImageTag(version string, tagMap map[string]string) (string, error) {
	res, err := windows.Resolve(version)
	if err != nil {
		return "", err
	}
	version = res.Version

	dockerTag, ok := tagMap[version]
	if !ok {
		dockerTag = version
	}

	return dockerTag, nil
}

func getDefaultWindowsImage(t *testing.T) string {
	getDefaultWindowsImageOnce.Do(func() {
		defaultWindowsImage = getWindowsImage(t, common.TestWindowsImage, windowsDockerImageTagMappings)
	})

	return defaultWindowsImage
}

// serviceProbeCommand returns a job script line that fails unless an HTTP
// server answers at host:port, using what the default build image for the
// host OS provides: wget on Alpine, Windows PowerShell on servercore.
func serviceProbeCommand(host string, port int) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("Invoke-WebRequest -UseBasicParsing -Uri http://%s:%d | Out-Null", host, port)
	}
	return fmt.Sprintf("wget -q --spider http://%s:%d", host, port)
}

// livenessImage returns the liveness test service image for the host OS; on
// Windows the tag has to match the host's kernel version, as for the other
// Windows images.
func livenessImage(t *testing.T) string {
	if runtime.GOOS == "windows" {
		return getWindowsImage(t, common.TestLivenessWindowsImage, windowsDockerImageTagMappings)
	}
	return common.TestLivenessImage
}

func getWindowsImage(t *testing.T, imageRef string, tagMap map[string]string) string {
	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err, "creating docker client")
	defer client.Close()

	info, err := client.Info(context.Background())
	require.NoError(t, err, "docker info")

	dockerImageTag, err := windowsDockerImageTag(info.KernelVersion, tagMap)
	require.NoError(t, err)

	return fmt.Sprintf(imageRef, dockerImageTag)
}

func TestBuildPassingEnvsMultistep(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	shellstest.OnEachShell(t, func(t *testing.T, shell string) {
		if shell == "pwsh" {
			t.Skipf("%s not supported", shell)
		}

		runnerConfig := getRunnerConfigForOS(t)
		runnerConfig.RunnerSettings.Shell = shell

		buildtest.RunBuildWithPassingEnvsMultistep(t, runnerConfig, setupExecutor)
	})
}

func TestDockerCommandSuccessRunRawVariable(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, func() (spec.Job, error) {
		return common.GetRemoteBuildResponse("echo $TEST")
	})

	value := "$VARIABLE$WITH$DOLLARS$$"
	build.Variables = append(build.Variables, spec.Variable{
		Key:   "TEST",
		Value: value,
		Raw:   true,
	})

	out, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
	assert.Contains(t, out, value)
}

func TestDockerCommandSuccessRunFileVariableContent(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, func() (spec.Job, error) {
		if runtime.GOOS == "windows" {
			return common.GetRemoteBuildResponse(`Get-Filehash -Algorithm SHA1 -Path $TEST`)
		}
		return common.GetRemoteBuildResponse(`sha1sum $TEST | tr "[a-z]" "[A-Z]"`)
	})

	value := "this is the content"
	build.Variables = append(build.Variables, spec.Variable{
		Key:   "TEST",
		Value: value,
		File:  true,
		Raw:   true,
	})

	out, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
	assert.Contains(t, out, fmt.Sprintf("%X", sha1.Sum([]byte(value))))
}

func TestBuildScriptSections(t *testing.T) {
	shellstest.OnEachShell(t, func(t *testing.T, shell string) {
		if shell == "pwsh" || shell == "powershell" {
			// support for pwsh and powershell tracked in https://gitlab.com/gitlab-org/gitlab-runner/-/issues/28119
			t.Skip("pwsh, powershell not supported")
		}

		build := getBuildForOS(t, func() (spec.Job, error) {
			return common.GetRemoteBuildResponse(`echo "Hello
World"`)
		})

		build.Runner.RunnerSettings.Shell = shell

		buildtest.RunBuildWithSections(t, &build)
	})
}

func TestDockerCommandUsingCustomClonePath(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	remoteBuild := func() (spec.Job, error) {
		cmd := "ls -al $CI_BUILDS_DIR/go/src/gitlab.com/gitlab-org/repo"
		if runtime.GOOS == "windows" {
			cmd = "Get-Item -Path $CI_BUILDS_DIR/go/src/gitlab.com/gitlab-org/repo"
		}

		return common.GetRemoteBuildResponse(cmd)
	}

	tests := map[string]struct {
		clonePath   string
		expectedErr bool
	}{
		"uses custom clone path": {
			clonePath:   "$CI_BUILDS_DIR/go/src/gitlab.com/gitlab-org/repo",
			expectedErr: false,
		},
		"path has to be within CI_BUILDS_DIR": {
			clonePath:   "/unknown/go/src/gitlab.com/gitlab-org/repo",
			expectedErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			build := getBuildForOS(t, remoteBuild)
			build.Runner.Environment = []string{
				"GIT_CLONE_PATH=" + test.clonePath,
			}

			err := buildtest.RunBuild(t, &build)
			if test.expectedErr {
				var buildErr *common.BuildError
				assert.ErrorAs(t, err, &buildErr)
				return
			}

			assert.NoError(t, err)
		})
	}
}

func TestDockerCommandNoRootImage(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuildWithDumpedVariables()

	assert.NoError(t, err)
	successfulBuild.Image.Name = common.TestAlpineNoRootImage
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)
}

func TestDockerCommandEntrypointWithStderrOutput(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	resp, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	resp.Image.Name = common.TestAlpineEntrypointStderrImage
	build := &common.Build{
		Job: resp,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
				FeatureFlags: map[string]bool{
					featureflags.DisableUmaskForDockerExecutor: true,
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)
}

func TestDockerCommandOwnershipOverflow(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	resp, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	resp.Image.Name = common.TestAlpineIDOverflowImage
	build := &common.Build{
		Job: resp,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
				FeatureFlags: map[string]bool{
					featureflags.DisableUmaskForDockerExecutor: true,
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	trace := &common.Trace{Writer: os.Stdout}
	timeoutTimer := time.AfterFunc(2*time.Minute, func() {
		trace.Abort()
	})
	defer timeoutTimer.Stop()

	err = build.Run(context.Background(), &common.Config{}, trace)
	assert.Error(t, err)

	// error is only canceled if it timed out, something that will only happen
	// if data from the overflow isn't safely limited.
	assert.NotErrorIs(t, err, &common.BuildError{FailureReason: common.JobCanceled})
}

func TestDockerCommandWithAllowedImagesRun(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	successfulBuild.Image = spec.Image{Name: "$IMAGE_NAME"}
	successfulBuild.Variables = append(successfulBuild.Variables, spec.Variable{
		Key:      "IMAGE_NAME",
		Value:    common.TestAlpineImage,
		Public:   true,
		Internal: false,
		File:     false,
	})
	successfulBuild.Services = append(successfulBuild.Services, spec.Image{Name: common.TestDockerDindImage})
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					AllowedImages:   []string{common.TestAlpineImage},
					AllowedServices: []string{common.TestDockerDindImage},
					Privileged:      true,
					PullPolicy:      common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)
}

func TestDockerCommandDisableEntrypointOverwrite(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := []struct {
		name     string
		services bool
		disabled bool
	}{
		{
			name:     "Disabled - no services",
			disabled: true,
		},
		{
			name:     "Disabled - services",
			disabled: true,
			services: true,
		},
		{
			name: "Enabled - no services",
		},
		{
			name:     "Enabled - services",
			services: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			successfulBuild, err := common.GetRemoteSuccessfulBuild()
			require.NoError(t, err)

			successfulBuild.Image.Entrypoint = []string{"/bin/sh", "-c", "echo 'image overwritten'"}

			if test.services {
				successfulBuild.Services = spec.Services{
					spec.Image{
						Name:       common.TestDockerDindImage,
						Entrypoint: []string{"/bin/sh", "-c", "echo 'service overwritten'"},
					},
				}
			}

			build := &common.Build{
				Job: successfulBuild,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Privileged:                 true,
							Image:                      common.TestAlpineImage,
							PullPolicy:                 common.StringOrArray{common.PullPolicyIfNotPresent},
							DisableEntrypointOverwrite: test.disabled,
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			var buffer bytes.Buffer
			err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
			assert.NoError(t, err)
			out := buffer.String()
			if test.disabled {
				assert.NotContains(t, out, "image overwritten")
				assert.NotContains(t, out, "service overwritten")
				assert.Contains(t, out, "Entrypoint override disabled")
			} else {
				assert.Contains(t, out, "image overwritten")
				if test.services {
					assert.Contains(t, out, "service overwritten")
				}
			}
		})
	}
}

func TestDockerCommandMissingImage(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetSuccessfulBuild)
	build.Runner.Docker.Image = "some/non-existing/image"

	err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	require.Error(t, err)
	assert.ErrorIs(t, err, &common.BuildError{FailureReason: common.ConfigurationError})
	assert.Regexp(t, regexp.MustCompile("not found|repository does not exist|invalid repository name"), err.Error())
}

func TestDockerCommandMissingTag(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetSuccessfulBuild)
	build.Runner.Docker.Image = "docker:missing-tag"

	err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	require.Error(t, err)
	assert.ErrorIs(t, err, &common.BuildError{FailureReason: common.ConfigurationError})
	assert.Contains(t, err.Error(), "not found")
}

func TestDockerCommandMissingServiceImage(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	const serviceImage = "some/non-existing/image:latest"
	runBuild := func() error {
		build := getBuildForOS(t, common.GetSuccessfulBuild)
		build.Services = spec.Services{{Name: serviceImage}}
		return build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	}

	err := runBuild()
	require.Error(t, err)
	if common.ClassifyImagePullFailure(err.Error()) == common.RunnerExternalDependencyFailure {
		t.Log("Transient image pull failure; retrying the build once")
		err = runBuild()
	}

	require.Error(t, err)
	assert.ErrorIs(t, err, &common.BuildError{FailureReason: common.ConfigurationError})
	assert.Regexp(t, regexp.MustCompile("not found|repository does not exist|invalid repository name"), err.Error())
}

// TestDockerCommandPullingImageNoHost tests if the DNS resolution failure for the registry host
// is categorized as a runner external dependency failure.
func TestDockerCommandPullingImageNoHost(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetSuccessfulBuild)
	build.Runner.RunnerSettings.Docker.Image = "docker.repo.example.com/docker:23-dind"

	var buildError *common.BuildError
	err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	require.ErrorAs(t, err, &buildError)

	assert.Equal(t, common.RunnerExternalDependencyFailure, buildError.FailureReason, "expected runner external dependency failure")
}

func TestDockerCommandBuildCancel(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	buildtest.RunBuildWithCancel(t, getRunnerConfigForOS(t), setupExecutor)
}

func TestDockerCommandNoScriptBodyLeakOnCancel(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	// Pin an affected bash version so the test has teeth: on bash >= 5.3 the
	// unfixed pipeline form dumps the eval body to the log on the cancellation
	// SIGTERM. With the fix it stays silent. See issue #39005 / !6784.
	config := getRunnerConfigForOS(t)
	config.Docker.Image = "bash:5.3"
	buildtest.RunBuildWithScriptBodyLeakOnCancel(t, config, setupExecutor)
}

func TestDockerCommandFailingScriptExitCodeOnOldBash(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	// Pin a bash older than 4.0 so the test has teeth: there `set -o errexit`
	// does not fire on a failed `( ... )` subshell, so a trailing `exit 0`
	// after the trapped eval subshell turns a failing script into a passing
	// job. With the fix the eval's status is propagated.
	config := getRunnerConfigForOS(t)
	config.Docker.Image = "bash:3.2"
	buildtest.RunBuildWithFailingScriptExitCode(t, config, setupExecutor)
}

func TestBuildMasking(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	buildtest.RunBuildWithMasking(t, getRunnerConfigForOS(t), setupExecutor)
}

func TestBuildMaskingProxyExec(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	buildtest.RunBuildWithMaskingProxyExec(t, getRunnerConfigForOS(t), setupExecutor)
}

// An `sh -c` style image entrypoint consumes Cmd[0] (the bootstrapped helper)
// as its command string and drops the rest as positional parameters. Without
// argv recovery the helper prints its usage and exits 0, so the job passes
// having run nothing and the masking assertions below fail.
// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39452
func TestBuildMaskingProxyExecShellEntrypoint(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	buildtest.RunBuildWithMaskingProxyExec(t, getRunnerConfigForOS(t), func(t *testing.T, build *common.Build) {
		setupExecutor(t, build)
		build.Image.Entrypoint = []string{"/bin/sh", "-c"}
	})
}

func TestBuildExpandedFileVariable(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	shellstest.OnEachShell(t, func(t *testing.T, shell string) {
		build := getBuildForOS(t, common.GetSuccessfulBuild)
		buildtest.RunBuildWithExpandedFileVariable(t, build.Runner, setupExecutor)
	})
}

func TestDockerCommandTwoServicesFromOneImage(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		variables spec.Variables
	}{
		"bridge network": {
			variables: spec.Variables{},
		},
		"network per build": {
			variables: spec.Variables{
				{
					Key:   featureflags.NetworkPerBuild,
					Value: "true",
				},
			},
		},
	}

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	successfulBuild.Services = spec.Services{
		{Name: common.TestAlpineImage, Alias: "service-1"},
		{Name: common.TestAlpineImage, Alias: "service-2"},
	}
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buffer bytes.Buffer

			build.Variables = slices.Concat(successfulBuild.Variables, tt.variables)
			err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
			assert.NoError(t, err)
			str := buffer.String()

			re, err := regexp.Compile("(?m)Conflict. The container name [^ ]+ is already in use by container")
			require.NoError(t, err)
			assert.NotRegexp(t, re, str, "Both service containers should be started and use different name")

			assert.NotContains(t, str, "is already created. Ignoring.",
				"old misleading warning should no longer appear")
			assert.Contains(t, str,
				fmt.Sprintf(`Skipping alias "alpine" for service %q (services[1]): alias is already in use by another service.`, common.TestAlpineImage),
				"new alias-scoped warning should identify the colliding derived alias")
		})
	}
}

func TestDockerCommandServiceNameEmpty(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		variables spec.Variables
	}{
		"bridge network": {
			variables: spec.Variables{},
		},
		"network per build": {
			variables: spec.Variables{
				{
					Key:   featureflags.NetworkPerBuild,
					Value: "true",
				},
			},
		},
	}

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	successfulBuild.Services = spec.Services{
		{Name: "", Alias: "service-1"}, // Name can be empty if for example env variable expands to empty string.
	}
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buffer bytes.Buffer

			build.Variables = slices.Concat(successfulBuild.Variables, tt.variables)
			err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})

			str := buffer.String()

			// Shouldn't be considered a system failure
			var buildErr *common.BuildError
			assert.ErrorAs(t, err, &buildErr)
			assert.NotContains(t, str, "system failure")
		})
	}
}

func TestDockerCommandOutput(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	var buffer bytes.Buffer

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
	assert.NoError(t, err)

	pattern := regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\S+\s+Initialized empty Git repository in /builds/gitlab-org/ci-cd/gitlab-runner-pipeline-tests/gitlab-test/.git/`)
	assert.Regexp(t, pattern, buffer.String())
}

func TestDockerPrivilegedServiceAccessingBuildsFolder(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	job, err := common.GetRemoteBuildResponse(
		"docker info",
		"docker run -v $(pwd):$(pwd) -w $(pwd) busybox touch test",
		"cat test",
	)
	assert.NoError(t, err)

	strategies := []string{
		"fetch",
		"clone",
	}

	for _, strategy := range strategies {
		t.Log("Testing", strategy, "strategy...")

		build := getTestDockerJob(t, job)
		build.Image.Name = common.TestDockerGitImage
		build.Services = spec.Services{
			spec.Image{
				Name: common.TestDockerDindImage,
				// set bip manually to prevent DinD-ception networking problems
				// and avoid collision with:
				// - docker daemon on the host
				// - dind as a service to the CI job running this test
				// - dind as a service to this test
				Command: []string{"--bip", "172.30.0.1/16"},
			},
		}

		build.Variables = append(build.Variables, spec.Variable{
			Key: "GIT_STRATEGY", Value: strategy,
		})

		err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
		assert.NoError(t, err)
	}
}

func getTestDockerJob(t *testing.T, job spec.Job) *common.Build {
	job.Variables = append(job.Variables,
		spec.Variable{Key: "DOCKER_TLS_VERIFY", Value: "1"},
		spec.Variable{Key: "DOCKER_TLS_CERTDIR", Value: "/certs"},
		spec.Variable{Key: "DOCKER_CERT_PATH", Value: "/certs/client"},
	)

	build := &common.Build{
		Job: job,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
					Privileged: true,
					Volumes:    []string{"/certs"},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	return build
}

func TestDockerExtendedConfigurationFromJob(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	examples := []struct {
		image     spec.Image
		services  spec.Services
		variables spec.Variables
	}{
		{
			image: spec.Image{
				Name:       "$IMAGE_NAME",
				Entrypoint: []string{"sh", "-c"},
			},
			services: spec.Services{
				spec.Image{
					Name:       "$SERVICE_NAME",
					Entrypoint: []string{"sh", "-c"},
					Command:    []string{"dockerd-entrypoint.sh"},
					Alias:      "my-docker-service",
				},
			},
			variables: spec.Variables{
				{Key: "DOCKER_HOST", Value: "tcp://docker:2376"},
				{Key: "IMAGE_NAME", Value: common.TestDockerGitImage},
				{Key: "SERVICE_NAME", Value: common.TestDockerDindImage},
			},
		},
		{
			image: spec.Image{
				Name: "$IMAGE_NAME",
			},
			services: spec.Services{
				spec.Image{
					Name: "$SERVICE_NAME",
				},
			},
			variables: spec.Variables{
				{Key: "DOCKER_HOST", Value: "tcp://docker:2376"},
				{Key: "IMAGE_NAME", Value: common.TestDockerGitImage},
				{Key: "SERVICE_NAME", Value: common.TestDockerDindImage},
			},
		},
	}

	for exampleID, example := range examples {
		t.Run(fmt.Sprintf("example-%d", exampleID), func(t *testing.T) {
			job, err := common.GetRemoteBuildResponse("docker info")
			assert.NoError(t, err)

			build := getTestDockerJob(t, job)
			build.Image = example.image
			build.Services = example.services
			build.Variables = append(build.Variables, example.variables...)

			err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
			assert.NoError(t, err)
		})
	}
}

func TestCacheInContainer(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	successfulBuild.JobInfo.ProjectID = time.Now().Unix()
	successfulBuild.Steps[0].Script = spec.StepScript{
		"(test -d cached/ && ls -lh cached/) || echo \"no cached directory\"",
		"(test -f cached/date && cat cached/date) || echo \"no cached date\"",
		"mkdir -p cached",
		"date > cached/date",
	}
	successfulBuild.Cache = spec.Caches{
		spec.Cache{
			Key:    "key",
			Paths:  spec.ArtifactPaths{"cached/*"},
			Policy: spec.CachePolicyPullPush,
			When:   spec.CacheWhenOnSuccess,
		},
	}

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
					Volumes:    []string{"/cache"},
				},
				Cache: &cacheconfig.Config{},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	cacheNotPresentRE := regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\w+\s+no cached directory`)
	skipCacheDownload := "Not downloading cache key due to policy"
	skipCacheUpload := "Not uploading cache key due to policy"

	// The first job lacks any cache to pull, but tries to both pull and push
	output, err := buildtest.RunBuildReturningOutput(t, build)
	require.NoError(t, err)
	assert.Regexp(t, cacheNotPresentRE, output, "First job execution should not have cached data")
	assert.NotContains(
		t,
		output,
		skipCacheDownload,
		"Cache download should be performed with policy: %s",
		spec.CachePolicyPullPush,
	)
	assert.NotContains(
		t,
		output,
		skipCacheUpload,
		"Cache upload should be performed with policy: %s",
		spec.CachePolicyPullPush,
	)

	// pull-only jobs should skip the push step
	build.Job.Cache[0].Policy = spec.CachePolicyPull
	output, err = buildtest.RunBuildReturningOutput(t, build)
	require.NoError(t, err)
	assert.NotRegexp(t, cacheNotPresentRE, output, "Second job execution should have cached data")
	assert.NotContains(
		t,
		output,
		skipCacheDownload,
		"Cache download should be performed with policy: %s",
		spec.CachePolicyPull,
	)
	assert.Contains(
		t,
		output,
		skipCacheUpload,
		"Cache upload should be skipped with policy: %s",
		spec.CachePolicyPull,
	)

	// push-only jobs should skip the pull step
	build.Job.Cache[0].Policy = spec.CachePolicyPush
	output, err = buildtest.RunBuildReturningOutput(t, build)
	require.NoError(t, err)
	assert.Regexp(t, cacheNotPresentRE, output, "Third job execution should not have cached data")
	assert.Contains(t, output, skipCacheDownload, "Cache download be skipped with policy: push")
	assert.NotContains(t, output, skipCacheUpload, "Cache upload should be performed with policy: push")

	// For failed job it should push cache as well.
	build.Job.Cache[0].Policy = spec.CachePolicyPullPush
	build.Job.Cache[0].When = spec.CacheWhenAlways
	build.Job.Steps[0].Script = append(build.Job.Steps[0].Script, "exit 1")
	output, err = buildtest.RunBuildReturningOutput(t, build)
	require.Error(t, err)
	assert.NotRegexp(t, cacheNotPresentRE, output, "Second job execution should have cached data")
	assert.Contains(t, output, "Saving cache for failed job")
	assert.Contains(t, output, "Created cache")
}

func TestDockerImageNameFromVariable(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	successfulBuild.Variables = append(successfulBuild.Variables, spec.Variable{
		Key:   "CI_REGISTRY_IMAGE",
		Value: common.TestAlpineImage,
	})
	successfulBuild.Image = spec.Image{
		Name: "$CI_REGISTRY_IMAGE",
	}
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:           common.TestAlpineImage,
					PullPolicy:      common.StringOrArray{common.PullPolicyIfNotPresent},
					AllowedServices: []string{common.TestAlpineImage},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	re := regexp.MustCompile("(?m)^ERROR: The [^ ]+ is not present on list of allowed images")

	output, err := buildtest.RunBuildReturningOutput(t, build)
	require.NoError(t, err)
	assert.NotRegexp(t, re, output, "Image's name should be expanded from variable")
}

func TestDockerServiceNameFromVariable(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	successfulBuild.Variables = append(successfulBuild.Variables, spec.Variable{
		Key:   "CI_REGISTRY_IMAGE",
		Value: common.TestAlpineImage,
	})
	successfulBuild.Services = append(successfulBuild.Services, spec.Image{
		Name: "$CI_REGISTRY_IMAGE",
	})
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:           common.TestAlpineImage,
					PullPolicy:      common.StringOrArray{common.PullPolicyIfNotPresent},
					AllowedServices: []string{common.TestAlpineImage},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	re := regexp.MustCompile("(?m)^ERROR: The [^ ]+ is not present on list of allowed services")

	output, err := buildtest.RunBuildReturningOutput(t, build)
	require.NoError(t, err)
	assert.NotRegexp(t, re, output, "Service's name should be expanded from variable")
}

func TestDockerServiceHealthcheck(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		command         []string
		serviceStarted  bool
		networkPerBuild string
		skip            bool
		port            int
		variables       spec.Variables
	}{
		"successful service (FF_NETWORK_PER_BUILD=false)": {
			command:         []string{"server"},
			serviceStarted:  true,
			networkPerBuild: "false",
			skip:            runtime.GOOS == "windows",
		},
		"successful service (FF_NETWORK_PER_BUILD=true)": {
			command:         []string{"server"},
			serviceStarted:  true,
			networkPerBuild: "true",
			skip:            false,
		},
		"successful service explicit port (FF_NETWORK_PER_BUILD=false)": {
			command:         []string{"server", "--addr", ":8888"},
			serviceStarted:  true,
			networkPerBuild: "false",
			skip:            runtime.GOOS == "windows",
			port:            8888,
			variables:       []spec.Variable{{Key: "HEALTHCHECK_TCP_PORT", Value: "8888"}},
		},
		"successful service explicit port (FF_NETWORK_PER_BUILD=true)": {
			command:         []string{"server", "--addr", ":8888"},
			serviceStarted:  true,
			networkPerBuild: "true",
			skip:            false,
			port:            8888,
			variables:       []spec.Variable{{Key: "HEALTHCHECK_TCP_PORT", Value: "8888"}},
		},
		"failed service (FF_NETWORK_PER_BUILD=false)": {
			command:         []string{"server", "--addr", ":8888"},
			serviceStarted:  false,
			networkPerBuild: "false",
			skip:            runtime.GOOS == "windows",
		},
		"failed service (FF_NETWORK_PER_BUILD=true)": {
			command:         []string{"server", "--addr", ":8888"},
			serviceStarted:  false,
			networkPerBuild: "true",
			skip:            false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.skip {
				t.Skipf("OS %q does not support 'link' networking", runtime.GOOS)
			}

			if tc.port == 0 {
				tc.port = 80
			}

			// The service is reachable by its explicit alias and by the
			// aliases the runner derives from the image name. The job probes
			// each with the HTTP client its build image already has.
			image := livenessImage(t)
			aliases := append([]string{"db"}, services.SplitNameAndVersion(image).Aliases...)
			var commands []string
			for _, alias := range aliases {
				commands = append(commands, serviceProbeCommand(alias, tc.port))
			}

			resp, err := common.GetRemoteBuildResponse(commands...)
			require.NoError(t, err)

			build := common.Build{
				Job: resp,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							WaitForServicesTimeout: 15,
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			build.Image = spec.Image{Name: common.TestAlpineImage}

			if runtime.GOOS == "windows" {
				build.Image = spec.Image{Name: getDefaultWindowsImage(t)}
				build.Runner.Docker.WaitForServicesTimeout = 60
				build.Runner.RunnerSettings.Shell = shells.SNPowershell
			}

			build.Services = append(build.Services, spec.Image{
				Name:      image,
				Alias:     "db",
				Command:   tc.command,
				Variables: tc.variables,
			})

			build.Variables = append(build.Variables, spec.Variable{
				Key:    "FF_NETWORK_PER_BUILD",
				Value:  tc.networkPerBuild,
				Public: true,
			})

			out, err := buildtest.RunBuildReturningOutput(t, &build)
			if !tc.serviceStarted {
				assert.Error(t, err)
				assert.Contains(t, out, "probably didn't start properly")
				return
			}

			assert.NoError(t, err)
			assert.NotContains(t, out, "probably didn't start properly")
		})
	}
}

func TestDockerServiceAliases(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	// script that works in alpine image:
	// - resolve 'my_service' to an IP
	// - gather all the other aliases that resolve that IP
	// - fetch from them all to test they resolve correctly
	resp, err := common.GetRemoteBuildResponse(
		`ip=$(awk '/my_service/{print $1;exit}' /etc/hosts) && ` +
			`awk -v ip="$ip" '$1==ip{for(i=2;i<=NF;i++)print $i}' /etc/hosts | xargs -I{} sh -c 'echo "Testing: {}"; wget -q --spider "{}"'`,
	)
	require.NoError(t, err)

	image := livenessImage(t)
	resp.Image = spec.Image{Name: common.TestAlpineImage}
	resp.Services = []spec.Image{
		{
			Name:    image,
			Alias:   "my_service",
			Command: []string{"server", "--addr", ":80"},
		},
	}

	build := common.Build{
		Job: resp,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					WaitForServicesTimeout: 15,
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	out, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
	// The aliases the runner derives from the image name, plus the explicit one.
	for _, alias := range services.SplitNameAndVersion(image).Aliases {
		assert.Contains(t, out, "Testing: "+alias)
	}
	assert.Contains(t, out, "Testing: my_service")
	assert.Regexp(t, `Testing: [0-9a-f]{12}`, out) // service container ID
}

func TestDockerServiceHealthcheckOverflow(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	resp, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	build := &common.Build{
		Job: resp,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker:   &common.DockerConfig{},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	build.Image = spec.Image{
		Name: common.TestAlpineImage,
	}

	build.Services = append(build.Services, spec.Image{
		Name:    "alpine:3.22",
		Command: []string{"sh", "-c", "printf 'datastart: %" + strconv.Itoa(docker_executor.ServiceLogOutputLimit) + "s' ':dataend'"},
	})

	build.Variables = append(build.Variables, spec.Variable{
		Key:    "FF_NETWORK_PER_BUILD",
		Value:  "true",
		Public: true,
	})

	out, err := buildtest.RunBuildReturningOutput(t, build)
	assert.NoError(t, err)
	assert.Contains(t, out, "datastart:")
	assert.NotContains(t, out, ":dataend")
}

func TestDockerHandlesAliasDuplicates(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	resp, err := common.GetRemoteBuildResponse("ping -c 1 alpine && ping -c 1 svc-1")
	assert.NoError(t, err)

	build := &common.Build{
		Job: resp,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker:   &common.DockerConfig{WaitForServicesTimeout: 5},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	build.Image = spec.Image{
		Name: common.TestAlpineImage,
	}

	build.Services = append(build.Services, spec.Image{
		Name:    common.TestAlpineImage,
		Command: []string{"sleep", "15"},
		Alias:   "alpine alpine svc-1 svc-1",
	})

	build.Variables = append(build.Variables, spec.Variable{
		Key:    "FF_NETWORK_PER_BUILD",
		Value:  "true",
		Public: true,
	})

	out, err := buildtest.RunBuildReturningOutput(t, build)
	assert.NoError(t, err)
	assert.Contains(t, out, "PING alpine")
	assert.Contains(t, out, "PING svc-1")
}

func runDockerInDocker(version string) (id string, err error) {
	cmd := exec.Command("docker", "run", "--detach", "--privileged", "-p", "2375", "docker:"+version+"-dind")
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return id, err
	}
	id = strings.TrimSpace(string(data))
	return id, err
}

func getDockerCredentials(id string) (credentials docker.Credentials, err error) {
	cmd := exec.Command("docker", "port", id, "2375")
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return credentials, err
	}

	hostPort := strings.Split(strings.TrimSpace(string(data)), ":")
	if dockerHost, err := url.Parse(os.Getenv("DOCKER_HOST")); err == nil {
		dockerHostPort := strings.Split(dockerHost.Host, ":")
		hostPort[0] = dockerHostPort[0]
	} else if hostPort[0] == "0.0.0.0" {
		hostPort[0] = "localhost"
	}
	credentials.Host = "tcp://" + hostPort[0] + ":" + hostPort[1]
	return credentials, err
}

func waitForDocker(credentials docker.Credentials) error {
	client, err := docker.New(credentials)
	if err != nil {
		return err
	}

	for i := 0; i < 20; i++ {
		_, err = client.Info(context.Background())
		if err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	return err
}

func testDockerVersion(t *testing.T, version string) {
	t.Log("Running docker", version, "...")
	id, err := runDockerInDocker(version)
	if err != nil {
		t.Error("Docker run:", err)
		return
	}

	defer func() {
		_ = exec.Command("docker", "rm", "-f", "-v", id).Run()
	}()

	t.Log("Getting address of", version, "...")
	credentials, err := getDockerCredentials(id)
	if err != nil {
		t.Error("Docker credentials:", err)
		return
	}

	t.Log("Connecting to", credentials.Host, "...")
	err = waitForDocker(credentials)
	if err != nil {
		t.Error("Wait for docker:", err)
		return
	}

	t.Log("Docker", version, "is running at", credentials.Host)

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:       common.TestAlpineImage,
					PullPolicy:  common.StringOrArray{common.PullPolicyIfNotPresent},
					Credentials: credentials,
					CPUS:        "0.1",
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)
}

func TestDocker1_8Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.8")
}

func TestDocker1_9Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.9")
}

func TestDocker1_10Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.10")
}

func TestDocker1_11Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.11")
}

func TestDocker1_12Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.12")
}

func TestDocker1_13Compatibility(t *testing.T) {
	test.SkipIfGitLabCIWithMessage(t, "This test doesn't work in nested dind")
	helpers.SkipIntegrationTests(t, "docker", "info")

	testDockerVersion(t, "1.13")
}

func TestDockerCommandWithGitSSLCAInfo(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteGitLabComTLSBuild()
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				URL: "https://gitlab.com",
			},
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	var buffer bytes.Buffer

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
	assert.NoError(t, err)
	out := buffer.String()
	assert.Contains(t, out, "Created fresh repository")
	assert.Contains(t, out, "Updating/initializing submodules")
}

func TestDockerCommandWithHelperImageConfig(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	helperImageConfig := "gitlab/gitlab-runner-helper:x86_64-v16.9.1"

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:       common.TestAlpineImage,
					HelperImage: helperImageConfig,
					PullPolicy:  common.StringOrArray{common.PullPolicyIfNotPresent},
				},
				// Ensure ProxyExec is disabled as the gitlab-runner-helper image above doesn't contain
				// the proxy_exec subcommand.
				ProxyExec: func() *bool { v := false; return &v }(),
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	var buffer bytes.Buffer
	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
	assert.NoError(t, err)
	out := buffer.String()
	// The exact image ID/digest for a mutable Docker Hub tag can change whenever the
	// upstream image is republished, so only assert on the structural shape rather than
	// pinning specific hashes.
	assert.Regexp(
		t,
		regexp.MustCompile(
			`Using docker image sha256:[0-9a-f]{64} for gitlab/gitlab-runner-helper:x86_64-v16\.9\.1 `+
				`with digest gitlab/gitlab-runner-helper@sha256:[0-9a-f]{64} \.\.\.`,
		),
		out,
	)
}

func TestDockerCommand_Pwsh(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Image.Name = common.TestPwshImage
	build.Runner.Shell = shells.SNPwsh
	build.Job.Steps = spec.Steps{
		spec.Step{
			Name: spec.StepNameScript,
			Script: []string{
				"Write-Output $PSVersionTable",
			},
			Timeout:      120,
			When:         spec.StepWhenAlways,
			AllowFailure: false,
		},
	}

	out, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
	assert.Regexp(t, `PSVersion\s+7.1.1`, out)
	assert.Regexp(t, `PSEdition\s+Core`, out)
}

func TestDockerCommandWithDoingPruneAndAfterScript(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuildWithAfterScript()

	dockerSocket := "/var/run/docker.sock"
	successfulBuild.Variables = append(successfulBuild.Variables, spec.Variable{
		Key:   "DOCKER_HOST",
		Value: "unix://" + dockerSocket,
	})

	// In CI, it's possible that DOCKER_HOST has been overridden to a different unix
	// path to usual, so we cater for that.
	//
	// This is not something we can typically do outside of CI, because overriding
	// won't always work (DOCKER_HOST pointing to a file that's on the host, and not VM
	// in a Docker/Rancher Desktop scenario). In that case, leaving the default is
	// more likely to work.
	if _, ok := os.LookupEnv("CI"); ok {
		if sock := os.Getenv("DOCKER_HOST"); strings.HasPrefix(sock, "unix://") {
			dockerSocket = strings.TrimPrefix(sock, "unix://")
		}
	}

	// This scripts removes self-created containers that do exit
	// It will fail if: cannot be removed, or no containers is found
	// It is assuming that name of each runner created container starts
	// with `runner-doprune-`
	//
	// The container's transition to the "exited" state isn't necessarily visible
	// via the shared docker socket the instant the earlier build stage's container
	// stops, so poll for it for a few seconds instead of checking once, to avoid
	// failing on that race.
	successfulBuild.Steps[0].Script = spec.StepScript{
		"found=0",
		"i=1",
		"while [ \"$i\" -le 10 ]; do docker ps -a -f status=exited | grep runner-doprune- && found=1 && break; sleep 1; i=$((i + 1)); done",
		"[ \"$found\" -eq 1 ]",
		"docker rm $(docker ps -a -f status=exited | grep runner-doprune- | awk '{print $1}')",
	}

	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				Token: "doprune",
			},
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestDockerGitImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
					Volumes: []string{
						dockerSocket + ":/var/run/docker.sock",
					},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)
}

func TestDockerCommandRunAttempts(t *testing.T) {
	t.Skip("Skipping until https://gitlab.com/gitlab-org/gitlab-runner/-/issues/25385 is resolved.")

	helpers.SkipIntegrationTests(t, "docker", "info")

	sleepCMD := "sleep 60"
	executorStageAttempts := 2

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Runner.RunnerCredentials.Token = "misscont"
	build.Job.Steps = spec.Steps{
		spec.Step{
			Name: spec.StepNameScript,
			Script: []string{
				sleepCMD,
			},
			Timeout:      120,
			When:         spec.StepWhenAlways,
			AllowFailure: false,
		},
	}
	build.Job.Variables = append(build.Job.Variables, spec.Variable{
		Key:    common.ExecutorJobSectionAttempts,
		Value:  strconv.Itoa(executorStageAttempts),
		Public: true,
	})

	trace := newSafeBuffer()

	runFinished := make(chan struct{})
	go func() {
		err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: io.MultiWriter(trace, os.Stdout)})
		// Only make sure that the build failed. Docker can return different
		// kind of errors when a container is removed for example exit code 137,
		// there is no guarantee on what failure is returned.
		assert.Error(t, err)
		close(runFinished)
	}()

	// Waiting until we reach the first sleep command in the build.
	for {
		if !strings.Contains(trace.String(), sleepCMD) {
			time.Sleep(time.Second)
			continue
		}

		break
	}

	attempts := 0
	for i := 0; i < executorStageAttempts; i++ {
		assertFailedToInspectContainer(t, trace, &attempts)
	}

	assert.Equal(
		t,
		executorStageAttempts,
		attempts,
		"The %s stage should be retried at least once",
		"step_script",
	)
	<-runFinished
}

func assertFailedToInspectContainer(t *testing.T, trace *safeBuffer, attempts *int) {
	// If there is already an exit code, return early since a new container will
	// never be scheduled.
	if strings.Contains(trace.String(), "exit code") {
		return
	}

	containerID := <-removeBuildContainer(t)
	for {
		if !strings.Contains(trace.String(), fmt.Sprintf("Container %q not found or removed", containerID)) {
			time.Sleep(time.Second)

			continue
		}

		*attempts++
		break
	}
}

func removeBuildContainer(t *testing.T) <-chan string {
	removedContainer := make(chan string, 1)
	defer close(removedContainer)

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err, "creating docker client")
	defer client.Close()

	var list []container.Summary
	// Keep checking containers until we get the container that we want.
	for len(list) == 0 {
		time.Sleep(time.Second)
		nameFilter := mobyclient.Filters{}.Add("name", "misscont")
		containerList := mobyclient.ContainerListOptions{
			Filters: nameFilter,
		}
		list, err = client.ContainerList(context.Background(), containerList)
		require.NoError(t, err)
	}

	for _, ctr := range list {
		err := client.ContainerRemove(context.Background(), ctr.ID, mobyclient.ContainerRemoveOptions{Force: true})
		require.NoError(t, err)
	}

	removedContainer <- list[0].ID

	return removedContainer
}

func TestDockerCommandRunAttempts_InvalidAttempts(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Job.Variables = append(build.Job.Variables, spec.Variable{
		Key:    common.ExecutorJobSectionAttempts,
		Value:  strconv.Itoa(999),
		Public: true,
	})

	buf := new(bytes.Buffer)
	err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: buf})
	require.NoError(t, err)
	require.Contains(t, buf.String(), "WARNING: EXECUTOR_JOB_SECTION_ATTEMPTS: number of attempts out of the range [1, 10], clamping to: 10")
}

func TestDockerCommand_WriteToVolumeNonRootImage(t *testing.T) {
	// non root images on Windows work differently, and `cache-init` doesn't
	// work on Windows
	// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/25480.
	if runtime.GOOS == "windows" {
		t.Skip("Skipping unix test on windows")
	}

	helpers.SkipIntegrationTests(t, "docker", "info")

	const volumeBind = "/test"
	const helperImage = "gitlab/gitlab-runner-helper:x86_64-v16.9.1"

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err, "creating docker client")

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Runner.Docker.Volumes = append(build.Runner.Docker.Volumes, volumeBind)
	build.Runner.Docker.HelperImage = helperImage
	// Ensure ProxyExec is disabled as the gitlab-runner-helper image above doesn't contain
	// the proxy_exec subcommand.
	build.Runner.RunnerSettings.ProxyExec = func() *bool { v := false; return &v }()
	build.Job.Steps = spec.Steps{
		spec.Step{
			Name: spec.StepNameScript,
			Script: []string{
				"echo test > /test/test.txt",
			},
			Timeout:      120,
			When:         spec.StepWhenAlways,
			AllowFailure: false,
		},
	}
	build.Image.Name = common.TestAlpineNoRootImage

	defer func() {
		volumeName := fmt.Sprintf("%s-cache-%x", build.ProjectUniqueName(), md5.Sum([]byte(volumeBind)))

		err = client.VolumeRemove(context.Background(), volumeName, true)
		require.NoError(t, err)
	}()

	defer client.Close()

	err = buildtest.RunBuild(t, &build)
	assert.NoError(t, err)
}

func TestChownAndUmaskUsage(t *testing.T) {
	// On Windows we don't have the chown/umask problem so no need
	// for doing the tests. Especially that the test is specific for
	// Unix like platform
	if runtime.GOOS == "windows" {
		t.Skip("Skipping unix test on windows")
	}

	helpers.SkipIntegrationTests(t, "docker", "info")

	// nolint:lll
	umaskUsedUserNotChanged := func(t *testing.T, output string) {
		assert.NotContains(t, output, "Changing ownership of files")
		assert.Regexp(t, `drwxrwxrwx\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+director`, output, "directory permissions changed by umask, user root")
		assert.Regexp(t, `-rwxrwxrwx\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+executable-file`, output, "executable-file permissions changed by umask, user root")
		assert.Regexp(t, `-rw-rw-rw-\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+regular-file`, output, "regular-file permissions changed by umask, user root")
	}
	// nolint:lll
	umaskNotUsedUserNotChanged := func(t *testing.T, output string) {
		assert.NotContains(t, output, "Changing ownership of files")
		assert.Regexp(t, `drwxr-xr-x\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+director`, output, "directory permissions not changed by umask, user root")
		assert.Regexp(t, `-rwxr-xr-x\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+executable-file`, output, "executable-file permissions not changed by umask, user root")
		assert.Regexp(t, `-rw-r--r--\s+[0-9]+\s+root\s+root\s+[0-9a-zA-Z: ]+\s+regular-file`, output, "regular-file permissions not changed by umask, user root")
	}
	// nolint:lll
	umaskNotUsedUserChanged := func(t *testing.T, output string) {
		assert.Contains(t, output, "Changing ownership of files")
		assert.Regexp(t, `drwxr-xr-x\s+[0-9]+\s+alpine\s+alpine\s+[0-9a-zA-Z: ]+\s+director`, output, "directory permissions not changed by umask, user alpine")
		assert.Regexp(t, `-rwxr-xr-x\s+[0-9]+\s+alpine\s+alpine\s+[0-9a-zA-Z: ]+\s+executable-file`, output, "executable-file permissions not changed by umask, user alpine")
		assert.Regexp(t, `-rw-r--r--\s+[0-9]+\s+alpine\s+alpine\s+[0-9a-zA-Z: ]+\s+regular-file`, output, "regular-file permissions not changed by umask, user alpine")
	}
	umaskNotUsedUserChangedOnBuildsDir := func(t *testing.T, output string) {
		umaskNotUsedUserChanged(t, output)
		assert.Contains(t, output, `Changing ownership of files at "/builds" to`, "ownership change covers the whole builds directory")
	}
	umaskNotUsedUserChangedOnProjectDirOnly := func(t *testing.T, output string) {
		umaskNotUsedUserChanged(t, output)
		assert.NotContains(t, output, `Changing ownership of files at "/builds" to`, "ownership change must not cover a shared builds directory")
	}

	gitInfo := spec.GitInfo{
		RepoURL:   "https://gitlab.com/gitlab-org/ci-cd/tests/file-permissions.git",
		Sha:       "050d238e16c5962fc16e49ab1b6be1be39778b6c",
		BeforeSha: "0000000000000000000000000000000000000000",
		Ref:       "main",
		RefType:   spec.RefTypeBranch,
		Refspecs:  []string{"+refs/heads/*:refs/origin/heads/*", "+refs/tags/*:refs/tags/*"},
	}

	tests := map[string]struct {
		ffValue          string
		testImage        string
		buildsVolume     string
		extraCommands    []string
		entrypoint       []string
		imageUser        string
		expectBuildError bool
		assertOutput     func(t *testing.T, output string)
	}{
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR not set on root image": {
			ffValue:      "",
			testImage:    common.TestAlpineImage,
			assertOutput: umaskUsedUserNotChanged,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR set explicitly to false on root image": {
			ffValue:      "false",
			testImage:    common.TestAlpineImage,
			assertOutput: umaskUsedUserNotChanged,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR set to true on root image": {
			ffValue:      "true",
			testImage:    common.TestAlpineImage,
			assertOutput: umaskNotUsedUserNotChanged,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR not set on non-root image": {
			ffValue:      "",
			testImage:    common.TestAlpineNoRootImage,
			assertOutput: umaskUsedUserNotChanged,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR set explicitly to false on non-root image": {
			ffValue:      "false",
			testImage:    common.TestAlpineNoRootImage,
			assertOutput: umaskUsedUserNotChanged,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR set to true on non-root image": {
			ffValue:   "true",
			testImage: common.TestAlpineNoRootImage,
			extraCommands: []string{
				`test -w "$CI_BUILDS_DIR"`,
				"touch ../file-in-workspace",
			},
			assertOutput: umaskNotUsedUserChangedOnBuildsDir,
		},
		"non-root image with custom failing entrypoint": {
			ffValue:          "true",
			testImage:        "alpine:3.22",
			entrypoint:       []string{"/bin/false"},
			imageUser:        "65534:65534",
			expectBuildError: true,
		},
		"FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR set to true on non-root image with shared builds directory": {
			ffValue:      "true",
			testImage:    common.TestAlpineNoRootImage,
			buildsVolume: "/tmp/gitlab-runner-test-shared-builds:/builds",
			assertOutput: umaskNotUsedUserChangedOnProjectDirOnly,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			jobResponse, err := common.GetRemoteBuildResponse(append([]string{"ls -l"}, tt.extraCommands...)...)
			require.NoError(t, err)

			jobResponse.GitInfo = gitInfo
			jobResponse.Image.Entrypoint = tt.entrypoint
			jobResponse.Image.ExecutorOptions.Docker.User = spec.StringOrInt64(tt.imageUser)
			jobResponse.Variables = append(jobResponse.Variables, spec.Variable{
				Key:   featureflags.DisableUmaskForDockerExecutor,
				Value: tt.ffValue,
			})

			var volumes []string
			if tt.buildsVolume != "" {
				volumes = []string{tt.buildsVolume}
			}

			build := &common.Build{
				Job: jobResponse,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Image:      tt.testImage,
							PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
							Volumes:    volumes,
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			output, err := buildtest.RunBuildReturningOutput(t, build)

			if tt.expectBuildError {
				require.Error(t, err, "the custom /bin/false entrypoint should fail the build")
				assert.Contains(t, output, "Changing ownership of files",
					"the user probe must detect the non-root user before the build entrypoint runs")
				return
			}

			require.NoError(t, err)
			tt.assertOutput(t, output)
		})
	}
}

func TestBuildLogLimitExceeded(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	buildtest.RunRemoteBuildWithJobOutputLimitExceeded(t, getRunnerConfigForOS(t), setupExecutor)
}

func TestCleanupProjectGitClone(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	buildtest.RunBuildWithCleanupGitClone(t, &build)
}

func TestCleanupProjectGitFetch(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	untrackedFilename := "untracked"

	build := getBuildForOS(t, func() (spec.Job, error) {
		return common.GetRemoteBuildResponse(
			buildtest.GetNewUntrackedFileIntoSubmodulesCommands(untrackedFilename, "", "")...,
		)
	})

	buildtest.RunBuildWithCleanupGitFetch(t, &build, untrackedFilename)
}

func TestCleanupProjectGitSubmoduleNormal(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	untrackedFile := "untracked"
	untrackedSubmoduleFile := "untracked_submodule"

	build := getBuildForOS(t, func() (spec.Job, error) {
		return common.GetRemoteBuildResponse(
			buildtest.GetNewUntrackedFileIntoSubmodulesCommands(untrackedFile, untrackedSubmoduleFile, "")...,
		)
	})

	buildtest.RunBuildWithCleanupNormalSubmoduleStrategy(t, &build, untrackedFile, untrackedSubmoduleFile)
}

func TestCleanupProjectGitSubmoduleRecursive(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	untrackedFile := "untracked"
	untrackedSubmoduleFile := "untracked_submodule"
	untrackedSubSubmoduleFile := "untracked_submodule_submodule"

	build := getBuildForOS(t, func() (spec.Job, error) {
		return common.GetRemoteBuildResponse(
			buildtest.GetNewUntrackedFileIntoSubmodulesCommands(
				untrackedFile,
				untrackedSubmoduleFile,
				untrackedSubSubmoduleFile)...,
		)
	})

	buildtest.RunBuildWithCleanupRecursiveSubmoduleStrategy(
		t,
		&build,
		untrackedFile,
		untrackedSubmoduleFile,
		untrackedSubSubmoduleFile,
	)
}

func TestDockerCommandServiceVariables(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Variables = append(build.Job.Variables,
		spec.Variable{
			Key:    "FF_NETWORK_PER_BUILD",
			Value:  "true",
			Public: true,
		},
		spec.Variable{
			Key:    "BUILD_VAR",
			Value:  "BUILD_VAR_VALUE",
			Public: true,
		},
		// GitLab reports variables sourced from dotenv artifacts as non-public. They are
		// not exposed to the service container, but must still be usable as an expansion
		// source for the service's own variables.
		spec.Variable{
			Key:   "DOTENV_VAR",
			Value: "DOTENV_VAR_VALUE",
		},
	)

	shell := "sh"
	if runtime.GOOS == "windows" {
		shell = shells.SNPowershell
	}

	// immediately timeout as triggering an error is the  only way to get a
	// service to send its output to the log
	build.Runner.Docker.WaitForServicesTimeout = 1

	build.Services = spec.Services{
		spec.Image{
			Name: livenessImage(t),
			Variables: []spec.Variable{
				{
					Key:   "SERVICE_VAR",
					Value: "SERVICE_VAR_VALUE",
				},
				{
					Key:   "SERVICE_VAR_REF_BUILD_VAR",
					Value: "$BUILD_VAR",
				},
				{
					Key:   "SERVICE_VAR_REF_PRIVATE",
					Value: "$DOTENV_VAR",
				},
			},
			// DOTENV_VAR is echoed as well, so that the assertion below would catch it
			// being injected into the service container.
			Entrypoint: append([]string{shell, "-c"}, "echo SERVICE_VAR=$SERVICE_VAR"+
				" SERVICE_VAR_REF_BUILD_VAR=$SERVICE_VAR_REF_BUILD_VAR"+
				" SERVICE_VAR_REF_PRIVATE=$SERVICE_VAR_REF_PRIVATE"+
				" DOTENV_VAR=$DOTENV_VAR"),
		},
	}

	var buffer bytes.Buffer
	err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer})
	assert.NoError(t, err)
	out := buffer.String()
	assert.Contains(t, out, "SERVICE_VAR=SERVICE_VAR_VALUE")
	assert.Contains(t, out, "SERVICE_VAR_REF_BUILD_VAR=BUILD_VAR_VALUE")
	assert.Contains(t, out, "SERVICE_VAR_REF_PRIVATE=DOTENV_VAR_VALUE")
	// the non-public variable itself is still not exposed to the service container
	assert.NotContains(t, out, "DOTENV_VAR=DOTENV_VAR_VALUE")
}

func TestDockerCommandConflictingPullPolicies(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	require.NoError(t, err)

	successfulBuild.Image = spec.Image{Name: common.TestAlpineImage}
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image: common.TestAlpineImage,
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	tests := map[string]struct {
		imagePullPolicies   []common.DockerPullPolicy
		pullPolicy          common.StringOrArray
		allowedPullPolicies []common.DockerPullPolicy
		wantErrRegex        string
	}{
		"allowed_pull_policies configured, default pull_policy": {
			imagePullPolicies:   nil,
			pullPolicy:          nil,
			allowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			wantErrRegex:        `always.* Runner config \(default\) .*if-not-present`,
		},
		"allowed_pull_policies and pull_policy configured": {
			imagePullPolicies:   nil,
			pullPolicy:          common.StringOrArray{common.PullPolicyNever},
			allowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			wantErrRegex:        `never.* Runner config .*if-not-present`,
		},
		"allowed_pull_policies and image pull_policy configured": {
			imagePullPolicies:   []common.DockerPullPolicy{common.PullPolicyAlways},
			pullPolicy:          nil,
			allowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			wantErrRegex:        `always.* GitLab pipeline config .*if-not-present`,
		},
		"all configured": {
			imagePullPolicies:   []common.DockerPullPolicy{common.PullPolicyAlways},
			pullPolicy:          common.StringOrArray{common.PullPolicyNever},
			allowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			wantErrRegex:        `always.* GitLab pipeline config .*if-not-present`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			build.Job.Image.PullPolicies = test.imagePullPolicies
			build.Runner.RunnerSettings.Docker.PullPolicy = test.pullPolicy
			build.Runner.RunnerSettings.Docker.AllowedPullPolicies = test.allowedPullPolicies

			gotErr := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})

			require.Error(t, gotErr)
			assert.Regexp(t, regexp.MustCompile(test.wantErrRegex), gotErr.Error())
			assert.Contains(t, gotErr.Error(), `invalid pull policy for image "`+common.TestAlpineImage)
		})
	}
}

func Test_CaptureServiceLogs(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		buildVars []spec.Variable
		assert    func(*testing.T, string, error)
	}{
		"enabled": {
			buildVars: []spec.Variable{
				{
					Key:    "CI_DEBUG_SERVICES",
					Value:  "true",
					Public: true,
				}, {
					Key:    "POSTGRES_PASSWORD",
					Value:  "password",
					Public: true,
				},
			},
			assert: func(t *testing.T, out string, err error) {
				assert.NoError(t, err)
				assert.NotContains(t, out, "WARNING: CI_DEBUG_SERVICES: expected bool got \"blammo\", using default value: false")

				// Check for service prefixes and messages separately to handle interleaved output
				assert.Regexp(t, `\[service:(postgres-db|db-postgres)\]`, out)
				assert.Regexp(t, `The files belonging to this database system will be owned by user "postgres"`, out)
				assert.Regexp(t, `database system is ready to accept connections`, out)

				assert.Regexp(t, `\[service:(redis-cache|cache-redis)\]`, out)
				assert.Regexp(t, `oO0OoO0OoO0Oo Redis is starting oO0OoO0OoO0O`, out)
				assert.Regexp(t, `Ready to accept connections`, out)
			},
		},
		"not enabled": {
			assert: func(t *testing.T, out string, err error) {
				assert.NoError(t, err)
				assert.NotRegexp(t, `\[service:(postgres-db|db-postgres)\]`, out)
				assert.NotRegexp(t, `\[service:(redis-cache|cache-redis)\]`, out)
				assert.NotRegexp(t, `oO0OoO0OoO0Oo Redis is starting oO0OoO0OoO0O`, out)
				assert.NotRegexp(t, `Ready to accept connections`, out)
			},
		},
		"bogus value": {
			buildVars: []spec.Variable{{
				Key:    "CI_DEBUG_SERVICES",
				Value:  "blammo",
				Public: true,
			}},
			assert: func(t *testing.T, out string, err error) {
				assert.NoError(t, err)
				assert.Contains(t, out, "WARNING: CI_DEBUG_SERVICES: expected bool got \"blammo\", using default value: false")
				assert.NotRegexp(t, `\[service:(postgres-db|db-postgres)\]`, out)
				assert.NotRegexp(t, `\[service:(redis-cache|cache-redis)\]`, out)
				assert.NotRegexp(t, `oO0OoO0OoO0Oo Redis is starting oO0OoO0OoO0O`, out)
				assert.NotRegexp(t, `Ready to accept connections`, out)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
			build.Services = append(build.Services, spec.Image{Name: "postgres:14.4", Alias: "db"})
			build.Services = append(build.Services, spec.Image{Name: "redis:7.0", Alias: "cache"})

			build.Variables = append(build.Variables, tt.buildVars...)
			out, err := buildtest.RunBuildReturningOutput(t, &build)
			tt.assert(t, out, err)
		})
	}
}

func Test_ExpandingVolumes(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	testScripts := map[string]map[string]string{
		"non-windows": {
			"prepare": `
				set -x
				testFile='%[1]s'
				test -e "$testFile" && {
					echo >&2 "Expected '$testFile' not to exist"
					exit 1
				}
				echo '%[2]s' > "$testFile"
			`,
			"check": `
				set -x
				testFile='%[1]s'
				test -e "$testFile" || {
					echo >&2 "Expected '$testFile' to exist"
					exit 1
				}
				test '%[2]s' == "$(cat "$testFile")"
			`,
		},
		"windows": {
			"prepare": `
				Set-PSDebug -Trace 2
				$testFile = '%[1]s'
				if ([System.IO.File]::Exists($testFile)) {
					$host.ui.WriteErrorLine("Expected '$testFile' not to exist")
					exit 1
				}
				echo '%[2]s' > $testFile
			`,
			"check": `
				Set-PSDebug -Trace 2
				$testFile = '%[1]s'
				if (-not [System.IO.File]::Exists($testFile)) {
					$host.ui.WriteErrorLine("Expected '$testFile' to exist")
					exit 1
				}
				if (-not (Get-Content $testFile).equals('%[2]s')) {
					exit 1
				}
			`,
		},
	}

	randString := strconv.Itoa(rand.Int())
	runnerEnv := []string{"FOO=theFoo"}
	jobVariables := spec.Variables{
		{Key: "SOME_VAR", Value: "${FOO}-${BAR}-theBlipp"},
		{Key: "BAR", Value: "theBar"},
		{Key: "RANDOM", Value: randString},
		{Key: "GIT_STRATEGY", Value: string(common.GitNone)},
	}
	volumes := []string{"/tmp/${SOME_VAR}/${RANDOM}"}
	testFile := filepath.Join("/tmp/theFoo-theBar-theBlipp", randString, "testFile")
	prepareScript := testScripts["non-windows"]["prepare"]
	checkScript := testScripts["non-windows"]["check"]

	if runtime.GOOS == test.OSWindows {
		volumes = []string{`c:\tmp\${SOME_VAR}\${RANDOM}`}
		testFile = filepath.Join(`c:\tmp\theFoo-theBar-theBlipp`, randString, "testFile")
		prepareScript = testScripts["windows"]["prepare"]
		checkScript = testScripts["windows"]["check"]
	}

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Job.Variables = jobVariables
	build.Runner.Docker.Volumes = volumes
	build.Runner.Environment = runnerEnv

	// ensures that the volume is mounted and can be written to.
	build.Job.Steps[0].Script[0] = fmt.Sprintf(prepareScript, testFile, randString)
	_, err := buildtest.RunBuildReturningOutput(t, &build)
	if !assert.NoError(t, err) {
		return
	}

	// ensures that the volume with same vars is cached/kept around, and the same volume is mounted again.
	build.Job.Steps[0].Script[0] = fmt.Sprintf(checkScript, testFile, randString)
	_, err = buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
}

func Test_ContainerOptionsExpansion(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuildWithDumpedVariables()
	assert.NoError(t, err)

	jobVars := spec.Variables{
		{Key: "CI_DEBUG_SERVICES", Value: "true", Public: true},
		{Key: "POSTGRES_PASSWORD", Value: "password", Public: true},
		{Key: "JOB_IMAGE", Value: "alpine:latest"},
		{Key: "HELPER_IMAGE_FLAVOR", Value: "alpine"},
		{Key: "SRVS_IMAGE", Value: "postgres:latest"},
		{Key: "SRVS_IMAGE_ALIAS", Value: "db"},
	}
	successfulBuild.Variables = append(successfulBuild.Variables, jobVars...)

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:             "$JOB_IMAGE",
					HelperImageFlavor: "$HELPER_IMAGE_FLAVOR",
					Services: []common.Service{
						{Name: "$SRVS_IMAGE", Alias: "$SRVS_IMAGE_ALIAS"},
					},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	out, err := buildtest.RunBuildReturningOutput(t, build)
	assert.NoError(t, err)
	assert.Contains(t, out, "Pulling docker image alpine:latest")
	assert.Contains(t, out, "Pulling docker image postgres:latest")
	assert.Regexp(t, `\[service:(postgres-db|db-postgres)\]`, out)
}

func TestDockerCommandWithRunnerServiceEnvironmentVariables(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	// Adding a gitlab-ci.yml variable to test the expansion of the service env variables
	successfulBuild.Variables = append(successfulBuild.Variables, spec.Variable{
		Key:    "MY_GLOBAL_VAR",
		Value:  "my_global_var_value",
		Public: true,
	})

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
					Services: []common.Service{
						{
							Name: common.TestAlpineImage,
							Environment: []string{
								// expanded service env var
								"EXPANDED=$MY_GLOBAL_VAR",
								"FOO=value from [[runners.docker.services]]",
							},
							Entrypoint: []string{"/bin/sh", "-c"},
							Command:    []string{"echo -e \"FOO = $FOO\nEXPANDED = $EXPANDED\""},
						},
					},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	out := bytes.NewBuffer(nil)
	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: out})
	assert.NoError(t, err)
	assert.Contains(t, out.String(), "FOO = value from [[runners.docker.services]]")
	assert.Contains(t, out.String(), "EXPANDED = my_global_var_value")
}

func TestDockerBuildContainerGracefulShutdownNoInit(t *testing.T) {
	testDockerBuildContainerGracefulShutdown(t, false)
}

func TestDockerBuildContainerGracefulShutdownWithInit(t *testing.T) {
	testDockerBuildContainerGracefulShutdown(t, true)
}

func testDockerBuildContainerGracefulShutdown(t *testing.T, useInit bool) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]func(*common.Build, *common.Trace) func(){
		// Comment this out for now. This test is flaky because the timeout includes docker image pull time, which will
		// always have outliers that exceed the entire job timeout.
		// "timeout exceeded": func(b *common.Build, _ *common.Trace) func() {
		// 	b.RunnerInfo.Timeout = 10
		// 	return func() {}
		// },
		"RUNNER_SCRIPT_TIMEOUT exceeded": func(b *common.Build, _ *common.Trace) func() {
			b.Variables = append(b.Variables, spec.Variable{
				Key:   "RUNNER_SCRIPT_TIMEOUT",
				Value: "2s",
			})
			return func() {}
		},
		"job cancelled": func(build *common.Build, tr *common.Trace) func() {
			return buildtest.OnStage(build, "step_", func() {
				time.Sleep(2 * time.Second)
				assert.True(t, tr.Cancel())
			})
		},
		"job aborted": func(build *common.Build, tr *common.Trace) func() {
			return buildtest.OnStage(build, "step_", func() {
				time.Sleep(2 * time.Second)
				assert.True(t, tr.Abort())
			})
		},
	}

	for name, testSetup := range tests {
		t.Run(name, func(t *testing.T) {
			successfulBuild, err := common.GetRemoteBuildResponse("./long-script-with-cleanup.sh")
			assert.NoError(t, err)

			successfulBuild.GitInfo.Sha = "6353879af977aed75f7f75b7f8084a5cb6f1177a"

			build := &common.Build{
				Job: successfulBuild,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Image:      "alpine:latest",
							PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			// GetRemoteBuildResponse clones from a real remote over the
			// network, which the default GET_SOURCES_ATTEMPTS=1 gives no
			// retry budget for. 3 matches defaultPullMaxAttempts in the
			// image-pull retry manager, the existing convention elsewhere
			// in this codebase for a transient external-dependency
			// failure.
			build.Variables = append(build.Variables, spec.Variable{
				Key:   "GET_SOURCES_ATTEMPTS",
				Value: "3",
			})

			if useInit {
				build.Variables = append(build.Variables, spec.Variable{
					Key:   "FF_USE_INIT_WITH_DOCKER_EXECUTOR",
					Value: "true",
				})
			}

			out := bytes.NewBuffer(nil)
			trace := common.Trace{Writer: out}

			defer testSetup(build, &trace)()

			err = build.Run(context.Background(), &common.Config{}, &trace)

			assert.Error(t, err)

			assert.EventuallyWithT(t, func(t *assert.CollectT) {
				assert.Regexp(t, `(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\d{2}O\s+Starting [0-9]{1,2}`, out.String())
				assert.Regexp(t, `(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\d{2}O\s+Caught SIGTERM`, out.String())
				assert.Regexp(t, `(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\d{2}O\s+Exiting [0-9]{1,2}`, out.String())
			}, 5*time.Second, 1*time.Second)
		})
	}
}

// Test_FF_USE_NATIVE_CONTAINER_STOP verifies that when FF_USE_NATIVE_CONTAINER_STOP
// is enabled, the runner does NOT exec the SIGTERM kill script into the build
// container. Instead, ContainerStop sends SIGTERM directly to PID 1, allowing
// PID 1 to orchestrate its own graceful shutdown.
//
// The script traps SIGTERM on the shell process and prints a marker before
// exiting. With --init (tini as PID 1), tini forwards SIGTERM to the shell.
// Without --init, the shell IS PID 1 and receives SIGTERM directly from
// ContainerStop.
//
// Tests cover: user cancellation, job abort, and script timeout paths,
// each with FF_USE_INIT_WITH_DOCKER_EXECUTOR enabled and disabled.
func Test_FF_USE_NATIVE_CONTAINER_STOP(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	initModes := map[string]bool{
		"with init":    true,
		"without init": false,
	}

	triggers := map[string]func(*testing.T, *common.Build, *common.Trace) func(){
		"job cancelled": func(t *testing.T, build *common.Build, tr *common.Trace) func() {
			return buildtest.OnStage(build, "step_", func() {
				time.Sleep(2 * time.Second)
				assert.True(t, tr.Cancel())
			})
		},
		"job aborted": func(t *testing.T, build *common.Build, tr *common.Trace) func() {
			return buildtest.OnStage(build, "step_", func() {
				time.Sleep(2 * time.Second)
				assert.True(t, tr.Abort())
			})
		},
		"RUNNER_SCRIPT_TIMEOUT exceeded": func(_ *testing.T, build *common.Build, _ *common.Trace) func() {
			build.Variables = append(build.Variables, spec.Variable{
				Key:   "RUNNER_SCRIPT_TIMEOUT",
				Value: "2s",
			})
			return func() {}
		},
	}

	for initName, useInit := range initModes {
		for triggerName, setupTrigger := range triggers {
			t.Run(initName+"/"+triggerName, func(t *testing.T) {
				// The script traps SIGTERM, prints a marker, and exits.
				// `sleep 30 & wait` keeps the shell alive and interruptible.
				successfulBuild, err := common.GetRemoteBuildResponse(
					`trap 'echo PID1_SIGTERM_RECEIVED; exit 0' TERM; sleep 30 & wait`,
				)
				require.NoError(t, err)

				build := &common.Build{
					Job: successfulBuild,
					Runner: &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							Executor: "docker",
							Docker: &common.DockerConfig{
								Image:      common.TestAlpineImage,
								PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
							},
						},
					},
					ExecutorProvider: docker_executor.NewProvider(),
				}

				build.Variables = append(build.Variables,
					spec.Variable{Key: featureflags.UseNativeContainerStop, Value: "true"},
				)
				if useInit {
					build.Variables = append(build.Variables,
						spec.Variable{Key: featureflags.UseInitWithDockerExecutor, Value: "true"},
					)
				}

				out := bytes.NewBuffer(nil)
				trace := common.Trace{Writer: out}

				defer setupTrigger(t, build, &trace)()

				err = build.Run(context.Background(), &common.Config{}, &trace)
				assert.Error(t, err)

				assert.EventuallyWithT(t, func(t *assert.CollectT) {
					assert.Contains(t, out.String(), "PID1_SIGTERM_RECEIVED")
				}, 5*time.Second, 500*time.Millisecond)
			})
		}
	}
}

func Test_FF_USE_INIT_WITH_DOCKER_EXECUTOR(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]bool{
		"use init":        true,
		"do not use init": false,
	}

	for name, useInit := range tests {
		t.Run(name, func(t *testing.T) {
			successfulBuild, err := common.GetRemoteBuildResponse("ps -A")
			assert.NoError(t, err)

			build := &common.Build{
				Job: successfulBuild,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Image:      "alpine:latest",
							PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			if useInit {
				build.Variables = append(build.Variables, spec.Variable{
					Key:   "FF_USE_INIT_WITH_DOCKER_EXECUTOR",
					Value: "true",
				})
			}

			out := bytes.NewBuffer(nil)
			assert.NoError(t, build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: out}))

			if useInit {
				assert.Regexp(t, "1 root      0:00 /sbin/docker-init --", out.String())
			} else {
				assert.NotRegexp(t, "1 root      0:00 /sbin/docker-init --", out.String())
			}
		})
	}
}

func TestPidMode(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	randID, err := helpers.GenerateRandomUUID(8)
	require.NoError(t, err)
	externalContainerName := "test_container_" + randID

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err, "creating docker client")
	defer client.Close()

	err = client.ImagePullBlocking(context.Background(), common.TestAlpineImage, mobyclient.ImagePullOptions{})
	require.NoError(t, err, "pulling alpine:latest")

	resp, err := client.ContainerCreate(
		context.Background(),
		&container.Config{
			Image: common.TestAlpineImage,
			Cmd:   strslice.StrSlice{"sh", "-c", "while true; do sleep 1; done;"},
		},
		&container.HostConfig{AutoRemove: true},
		nil,
		nil,
		externalContainerName,
	)
	require.NoError(t, err, "creating external container")
	defer func() {
		err := client.ContainerRemove(context.Background(), resp.ID, mobyclient.ContainerRemoveOptions{Force: true})
		if err != nil {
			t.Logf("failed to clear external container: %v", err)
		}
	}()
	err = client.ContainerStart(context.Background(), resp.ID, mobyclient.ContainerStartOptions{})
	require.NoError(t, err, "starting external container")

	tests := []struct {
		name                string
		useExternalPidSpace bool
		privileged          bool
	}{
		{"isolated and unprivileged", false, false},
		{"isolated and privileged", false, true},
		{"shared PID space and unprivileged", true, false},
		{"shared PID space and privileged", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			successfulBuild, err := common.GetRemoteBuildResponse("ps -A && renice -1 1")
			assert.NoError(t, err)

			pidMode := ""
			if tt.useExternalPidSpace {
				pidMode = "container:" + externalContainerName
			}

			build := &common.Build{
				Job: successfulBuild,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Image:      "alpine:latest",
							PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
							PidMode:    pidMode,
							Privileged: tt.privileged,
						},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			out := bytes.NewBuffer(nil)
			err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: out})

			if !tt.privileged {
				assert.Error(t, err)
				assert.Contains(t, out.String(), "renice: setpriority: Permission denied")
			} else {
				assert.NoError(t, err)
				assert.NotContains(t, out.String(), "renice: setpriority: Permission denied")
			}

			if tt.useExternalPidSpace {
				assert.Contains(t, out.String(), "1 root      0:00 sh -c while true; do sleep 1; done;")
			} else {
				assert.NotContains(t, out.String(), "1 root      0:00 sh -c while true; do sleep 1; done;")
			}
		})
	}
}

func Test_ServiceLabels(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err)
	defer client.Close()

	wg := sync.WaitGroup{}
	wg.Add(1)

	expectedLabels := map[string]string{
		// default labels
		"com.gitlab.gitlab-runner.job.before_sha":    "1ea27a9695f80d7816d9e8ce025d9b2df83d0dd7",
		"com.gitlab.gitlab-runner.job.id":            "0",
		"com.gitlab.gitlab-runner.job.ref":           "main",
		"com.gitlab.gitlab-runner.job.sha":           "69b18e5ed3610cf646119c3e38f462c64ec462b7",
		"com.gitlab.gitlab-runner.job.timeout":       "2h0m0s",
		"com.gitlab.gitlab-runner.job.url":           "https://gitlab.com/gitlab-org/ci-cd/gitlab-runner-pipeline-tests/gitlab-test/-/jobs/0",
		"com.gitlab.gitlab-runner.managed":           "true",
		"com.gitlab.gitlab-runner.pipeline.id":       "",
		"com.gitlab.gitlab-runner.project.id":        "0",
		"com.gitlab.gitlab-runner.project.runner_id": "0",
		"com.gitlab.gitlab-runner.runner.id":         "",
		"com.gitlab.gitlab-runner.runner.local_id":   "0",
		"com.gitlab.gitlab-runner.runner.system_id":  "",
		"com.gitlab.gitlab-runner.service":           "redis",
		"com.gitlab.gitlab-runner.service.version":   "7.0",
		"com.gitlab.gitlab-runner.type":              "service",
		// from user-defined config
		"FOO":                 "FOO",
		"my.custom.label.BAR": "BAR",
		// NOTE: these are only here for backwards-compatibility
		// see https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39048
		"com.gitlab.gitlab-runner.FOO":                 "FOO",
		"com.gitlab.gitlab-runner.my.custom.label.BAR": "BAR",
	}

	go func() {
		defer wg.Done()

		// wait for service container to appear and get its name
		nameFilter := mobyclient.Filters{}.Add("name", "redis-0")
		containerList := mobyclient.ContainerListOptions{Filters: nameFilter}
		var container string

		require.Eventually(t, func() bool {
			list, err := client.ContainerList(context.Background(), containerList)
			require.NoError(t, err)
			if len(list) != 1 {
				return false
			}
			container = list[0].ID
			return true
		}, time.Second*10, time.Millisecond*500)

		// inspect container and assert expected labels exist...
		info, err := client.ContainerInspect(context.Background(), container)
		require.NoError(t, err)

		assert.Equal(t, expectedLabels, info.Config.Labels)
	}()

	successfulBuild, err := common.GetRemoteBuildResponse("sleep 3")
	successfulBuild.Services = spec.Services{{Name: "redis:7.0", Alias: "service-1"}}

	assert.NoError(t, err)
	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image: "alpine:latest",
					ContainerLabels: map[string]string{
						"FOO":                 "FOO",
						"my.custom.label.BAR": "BAR",
					},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err)

	wg.Wait()
}

func Test_ServiceVolumeMounts(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		devices []string
		assert  func(string)
	}{
		"no device bindings": {
			assert: func(out string) {
				assert.Contains(t, out, "ls: /test: No such file or directory")
			},
		},
		"with device bindings": {
			devices: []string{"/dev/:/test/:ro"},
			assert: func(out string) {
				assert.NotContains(t, out, "ls: /test: No such file or directory")
				assert.Contains(t, out, "tty")
				assert.Contains(t, out, "cpu")
			},
		},
	}

	build := getBuildForOS(t, common.GetRemoteSuccessfulBuild)
	build.Services = append(build.Services, spec.Image{
		Name:       "alpine:latest",
		Entrypoint: []string{"ls", "/test"},
	})

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			build.Runner.Docker.ServicesDevices = nil
			if len(tt.devices) != 0 {
				build.Runner.Docker.ServicesDevices = map[string][]string{
					"alpine:*": tt.devices,
				}
			}

			out, err := buildtest.RunBuildReturningOutput(t, &build)
			assert.NoError(t, err)
			tt.assert(out)
		})
	}
}

func TestDockerCommandWithPlatform(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")
	test.SkipIfDockerDaemonAPIVersionNotAtLeast(t, minDockerDaemonVersion)

	successfulBuild, err := common.GetRemoteSuccessfulBuild()
	assert.NoError(t, err)

	// leave platform empty
	successfulBuild.Image.Name = common.TestAlpineImage

	successfulBuild.Services = spec.Services{
		{
			Name: "redis:7.0",
			ExecutorOptions: spec.ImageExecutorOptions{
				Docker: spec.ImageDockerOptions{Platform: "amd64"},
			},
		},
		{
			Name: "postgres:14.4",
			ExecutorOptions: spec.ImageExecutorOptions{
				Docker: spec.ImageDockerOptions{Platform: "arm64"}, // this image will download but fail to run, which is OK.
			},
		},
	}

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker:   &common.DockerConfig{},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &bytes.Buffer{}})
	require.NoError(t, err)

	images := map[string]string{
		"redis:7.0":     "amd64",
		"postgres:14.4": "arm64",
		// unspecified platform defaults to host arch
		common.TestAlpineImage: runtime.GOARCH,
	}

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err)
	defer client.Close()
	for img, arch := range images {
		// Both redis:7.0 and postgres:14.4 are pulled twice under the same tag,
		// once per requested platform, so the platform must be specified here to
		// disambiguate which variant's info to return.
		info, _, err := client.ImageInspectWithRaw(
			context.Background(), img, mobyclient.ImageInspectWithPlatform(&v1.Platform{OS: "linux", Architecture: arch}),
		)
		require.NoError(t, err)
		// Docker 29+ with the containerd image store may return an empty
		// Architecture field in the top-level inspect response and instead
		// populate it via the OCI Descriptor's Platform field.
		gotArch := info.Architecture
		if gotArch == "" && info.Descriptor != nil && info.Descriptor.Platform != nil {
			gotArch = info.Descriptor.Platform.Architecture
		}
		assert.Equal(t, arch, gotArch)
	}
}

func TestDockerCommandWithUser(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")
	test.SkipIfDockerDaemonAPIVersionNotAtLeast(t, minDockerDaemonVersion)

	successfulBuild, err := common.GetRemoteBuildResponse("whoami")
	require.NoError(t, err)

	successfulBuild.Steps[0].Name = "wait"

	successfulBuild.Image.Name = common.TestAlpineImage
	successfulBuild.Image.ExecutorOptions.Docker.User = "squid"

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker:   &common.DockerConfig{},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	var buffer bytes.Buffer
	require.NoError(t, build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &buffer}))

	assert.Regexp(t, "whoami.*\n.*squid", buffer.String())
}

// TestGitCredHelper assert that the git cred helper works with the docker executor, with the container images we ship
// with.
func TestGitCredHelper(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	const (
		repoURLWithSubmodules = "https://gitlab.com/gitlab-org/ci-cd/gitlab-runner-pipeline-tests/submodules/mixed-submodules-test"
		repoShaWithSubmodules = "0a1093ff08de939dbd1625689d86deef18126a74"
	)

	submodules := []string{"private-repo-relative", "public-repo-ssh"}

	build := getBuildForOS(t, func() (spec.Job, error) {
		jobResponse, err := common.GetRemoteSuccessfulBuild()

		jobResponse.GitInfo.RepoURL = repoURLWithSubmodules
		jobResponse.GitInfo.Sha = repoShaWithSubmodules
		jobResponse.Variables.Set(
			spec.Variable{Key: "GIT_SUBMODULE_PATHS", Value: strings.Join(submodules, " ")},
			spec.Variable{Key: "GIT_SUBMODULE_STRATEGY", Value: string(common.SubmoduleRecursive)},
			spec.Variable{Key: "GIT_SUBMODULE_FORCE_HTTPS", Value: "1"},
			spec.Variable{Key: "CI_SERVER_HOST", Value: "gitlab.com"},
		)

		buildtest.InjectJobTokenFromEnv(t, &jobResponse)
		return jobResponse, err
	})

	buildtest.SetBuildFeatureFlag(&build, featureflags.GitURLsWithoutTokens, true)
	build.Runner.RunnerCredentials.URL = "https://gitlab.com/"

	_, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
}

// TestPwshGitCredHelper ensures that the git credential helper, rendered by the shellwriter, works correctly across
// different versions of pwsh, specifically the ones we have special implementation for.
// We use the plain upstream powershell images. This has the side effect, that we have to install git as part of the
// build.
// The linux images are alpine based, because alpine keeps package repositories for EOL releases reachable. The debian
// based images stopped working when bullseye left LTS and its security repository was removed.
func TestPwshGitCredHelper(t *testing.T) {
	helpers.SkipIntegrationTests(t, "docker", "info")

	const (
		// run the "main" test script with debugging enabled
		debug = false
		// for windows: where to get MinGit
		minGitURL = "https://github.com/git-for-windows/git/releases/download/v2.49.0.windows.1/MinGit-2.49.0-64-bit.zip"
	)

	tests := map[string]struct {
		linuxImage           string
		windowsImage         string
		withNativeArgPassing bool
	}{
		"7.1": {
			linuxImage:   "mcr.microsoft.com/powershell:7.1.5-alpine-3.13-20211021",
			windowsImage: "mcr.microsoft.com/powershell:7.1.5-%s",
		},
		"7.2": {
			linuxImage:   "mcr.microsoft.com/powershell:7.2-alpine-3.14",
			windowsImage: "mcr.microsoft.com/powershell:7.2-%s",
		},
		"7.2-nativeArgPassing": {
			linuxImage:           "mcr.microsoft.com/powershell:7.2-alpine-3.14",
			windowsImage:         "mcr.microsoft.com/powershell:7.2-%s",
			withNativeArgPassing: true,
		},
		"7.3": {
			linuxImage:   "mcr.microsoft.com/powershell:7.3-alpine-3.17",
			windowsImage: "mcr.microsoft.com/powershell:7.3-%s",
		},
	}
	gitInstaller := "&{ apk add --no-cache git } | Out-Null"
	basePath := `/tmp/foo`
	imageMapper := func(linuxImage, _ string) string {
		return linuxImage
	}

	if runtime.GOOS == test.OSWindows {
		// The tests on windows take ages, because of the huge images, see:
		//	https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5525#note_2493164643
		// As a middle ground we only run the windows tests across those pwsh versions.
		// Code still left in, in case we want to enable those eventually.
		t.Skip("Windows tests disabled in favour of pipeline performance, see: https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5525#note_2493487328")

		gitInstaller = `&{` +
			`$dest = "C:\Program Files\Git"; $ProgressPreference = 'SilentlyContinue'; ` +
			`Invoke-WebRequest -Uri "${minGitURL}" -OutFile "$env:TEMP\mingit.zip"; ` +
			`Expand-Archive -Path "$env:TEMP\mingit.zip" -DestinationPath "$dest" -Force; ` +
			`$env:Path += ";${dest}\cmd"; ` +
			`[Environment]::SetEnvironmentVariable("Path", $env:Path, [System.EnvironmentVariableTarget]::User); ` +
			`$env:GIT_CONFIG_NOSYSTEM=1; git config --system --unset-all include.path; ` +
			`}`
		basePath = `c:\tmp\foo`
		imageMapper = func(_, windowsImage string) string {
			return getWindowsImage(t, windowsImage, map[string]string{
				windows.V1809: "nanoserver-1809",
				windows.V21H2: "windowsservercore-ltsc2022",
			})
		}
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var w shells.ShellWriter = &shells.PsWriter{Shell: shells.SNPwsh, EOL: "\n"}

			confFile := w.Join(basePath, "cred.conf")

			// setup empty repo
			w.MkDir(basePath)
			w.Cd(basePath)
			w.Command("git", "init", "--quiet")

			// setup global caching git cred helper
			w.Command("git", "config", "--global", "credential.helper", "store")

			// inject invalid creds into global cred helper
			w.Line(`echo "url=https://invalidUser:invalidPass@foo.bar/repo" | git credential approve`)

			// configure the custom cred helper and include it locally
			w.SetupGitCredHelper(confFile, "credential", "some-user")
			w.Command("git", "config", "include.path", confFile)

			// dump out the creds
			w.Line(`echo "url=https://foo.bar/repo" | git credential fill`)

			script := w.Finish(debug)

			build := getBuildForOS(t, func() (spec.Job, error) {
				cmds := []string{gitInstaller}
				if debug {
					cmds = append(cmds, "Set-PSDebug -Trace 2", "$env:GIT_TRACE=2")
				}
				cmds = append(cmds, script)
				return common.GetRemoteBuildResponse(cmds...)
			})

			build.Runner.Docker.Image = imageMapper(tc.linuxImage, tc.windowsImage)
			build.Runner.Docker.DisableCache = true
			build.Runner.Shell = shells.SNPwsh
			build.Variables = append(build.Variables,
				spec.Variable{Key: "GIT_STRATEGY", Value: "none"},
				spec.Variable{Key: "minGitURL", Value: minGitURL},
			)

			// with native arg passing, we need to enable the experimental feature in a separate shell session,
			// thus we prepend a step enabling the feature and run the actual script in a separate step
			if tc.withNativeArgPassing {
				build.Steps = append([]spec.Step{{
					Name:   "enable_experimental_feature",
					Script: spec.StepScript{`Enable-ExperimentalFeature -Name PSNativeCommandArgumentPassing`},
				}}, build.Steps...)
			}

			out, err := buildtest.RunBuildReturningOutput(t, &build)
			require.NoError(t, err)
			usernamePattern := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\S+\s+username=some-user\n`)
			assert.Regexp(t, usernamePattern, out)
			passwordPattern := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s+\S+\s+password=test-job-token\n`)
			assert.Regexp(t, passwordPattern, out)

			if tc.withNativeArgPassing {
				assert.Contains(t, out,
					"WARNING: Enabling and disabling experimental features do not take effect until next start of PowerShell.",
					"expected the experimental feature 'PSNativeCommandArgumentPassing' to be enabled",
				)
			}
		})
	}
}

func TestDockerCommand_MacAddressConfig(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")
	test.SkipIfDockerDaemonAPIVersionNotAtLeast(t, minDockerDaemonVersion)

	macAddress := "92:d0:c6:0a:29:33"

	apiVersionAtLeast1_44, err := test.IsDockerDaemonAPIVersionAtLeast("1.44")
	require.NoError(t, err)

	type testCase struct {
		networkMode     string
		networkPerBuild bool
		expectedRunErr  bool
		validate        func(*testing.T, container.InspectResponse)
	}

	tests := map[string]testCase{
		"empty (user defined), network per build enabled": {networkMode: "", networkPerBuild: true, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Contains(t, k, "runner-")
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		"empty (user defined), network per build disabled": {networkMode: "", networkPerBuild: false, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Equal(t, "bridge", k)
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		"default, network per build enabled": {networkMode: "default", networkPerBuild: true, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Equal(t, "bridge", k)
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		"default, network per build disabled": {networkMode: "default", networkPerBuild: false, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Equal(t, "bridge", k)
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		"bridge, network per build enabled": {networkMode: "bridge", networkPerBuild: true, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Equal(t, "bridge", k)
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		"bridge, network per build disabled": {networkMode: "bridge", networkPerBuild: false, validate: func(t *testing.T, info container.InspectResponse) {
			assert.Len(t, info.NetworkSettings.Networks, 1)
			for k, v := range info.NetworkSettings.Networks {
				assert.Equal(t, "bridge", k)
				assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
			}
		}},
		// the cases below fail with "exit code 1" when run in a CI pipeline, and "conflicting options: mac-address and
		// the network mode" when run locally.
		"none, network per build enabled":  {networkMode: "none", networkPerBuild: true, expectedRunErr: true},
		"none, network per build disabled": {networkMode: "none", networkPerBuild: false, expectedRunErr: true},

		"host, network per build enabled": {
			networkMode: "host", networkPerBuild: true, expectedRunErr: !apiVersionAtLeast1_44,
			validate: func(t *testing.T, info container.InspectResponse) {
				assert.Len(t, info.NetworkSettings.Networks, 1)
				for k, v := range info.NetworkSettings.Networks {
					assert.Equal(t, "host", k)
					assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
				}
			},
		},
		"host, network per build disabled": {
			networkMode: "host", networkPerBuild: false, expectedRunErr: !apiVersionAtLeast1_44,
			validate: func(t *testing.T, info container.InspectResponse) {
				assert.Len(t, info.NetworkSettings.Networks, 1)
				for k, v := range info.NetworkSettings.Networks {
					assert.Equal(t, "host", k)
					assert.Equal(t, macAddress, v.MacAddress.String(), k+" network")
				}
			},
		},
	}

	// we'll make some direct docker API calls in this tests...
	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err, "creating docker client")
	defer client.Close()

	ctx := context.Background()

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runnerID := 987654321
			// make a build according to the test case parameters...
			rc := getRunnerConfigForOS(t)
			rc.Docker.MacAddress = macAddress
			rc.Docker.NetworkMode = tc.networkMode
			build := getBuildForOS(t, func() (spec.Job, error) {
				return common.GetRemoteBuildResponse("sleep 10")
			})
			build.Runner = rc
			build.ProjectRunnerID = runnerID
			build.Variables = append(build.Variables, spec.Variable{
				Key:   featureflags.NetworkPerBuild,
				Value: strconv.FormatBool(tc.networkPerBuild),
			})

			wg := sync.WaitGroup{}
			wg.Add(1)
			defer wg.Wait() // wait for build job to finish

			go func(t *testing.T, tc testCase) {
				defer wg.Done()
				// run the build...
				err := build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: &bytes.Buffer{}})

				if tc.expectedRunErr {
					assert.Error(t, err, "running build")
				} else {
					require.NoError(t, err, "running build")
				}
			}(t, tc)

			if tc.expectedRunErr {
				// we expect build.Run to fail so there's noting else to do...
				return
			}

			re := regexp.MustCompile("runner-.*-project-0-concurrent-" + strconv.Itoa(runnerID) + "-.*-build")
			var ctr container.Summary
			// wait for the build container to be created...
			require.Eventually(t, func() bool {
				list, err := client.ContainerList(ctx, mobyclient.ContainerListOptions{})
				assert.NoError(t, err, "listing containers")

				for _, l := range list {
					for _, n := range l.Names {
						if re.MatchString(n) {
							ctr = l
							return true
						}
					}
				}
				return false
			}, time.Second*60, time.Millisecond*100)

			// inspect the build container to examine the MacAddress configuration
			info, err := client.ContainerInspect(ctx, ctr.ID)
			assert.NoError(t, err, "inspecting container %q", ctr.ID)

			tc.validate(t, info)
		})
	}
}

func TestDockerCommand_DNSConfig(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	build := getBuildForOS(t, func() (spec.Job, error) {
		return common.GetRemoteBuildResponse("cat /etc/resolv.conf")
	})
	build.Runner.Docker.DNS = []string{"1.1.1.1", "8.8.8.8"}

	out, err := buildtest.RunBuildReturningOutput(t, &build)
	assert.NoError(t, err)
	assert.Contains(t, out, "nameserver 1.1.1.1")
	assert.Contains(t, out, "nameserver 8.8.8.8")
}

// buildManyExposedPortsFixtureImage builds the tests/dockerfiles/many-exposed-ports
// fixture (an image declaring 25 EXPOSEd tcp ports) and returns its local image
// tag. The image is only tagged locally -- it is never pushed -- so the caller
// must use PullPolicyIfNotPresent.
func buildManyExposedPortsFixtureImage(t *testing.T) string {
	const tag = "gitlab-runner-test/many-exposed-ports:latest"

	cmd := exec.Command("docker", "build", "-t", tag, "../../tests/dockerfiles/many-exposed-ports")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "building many-exposed-ports fixture image: %s", out)

	return tag
}

// TestDockerServiceManyExposedPorts exercises getContainerIPAndExposedPorts
// against a real container inspect response for an image that EXPOSEs more
// than maxPortsCheck (20) tcp ports. This is a regression test for the moby
// v29 SDK migration: ExposedPorts moved from a range-keyed nat.PortSet to a
// map keyed by individual network.Port values, so this validates that the
// real daemon's response still parses correctly and the build doesn't
// error/panic when a service declares many ports. The lowest-20-ports
// sort+cap logic itself is already covered by a unit test
// (docker_test.go's TestGetContainerIPAndExposedPorts-style cases).
func TestDockerServiceManyExposedPorts(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	image := buildManyExposedPortsFixtureImage(t)

	client, err := docker.New(docker.Credentials{})
	require.NoError(t, err)
	defer client.Close()

	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()

		// The name filter also matches the "-wait-for-service" healthcheck
		// sidecar container the runner spins up alongside the service, so
		// filter that out explicitly rather than relying on len(list) == 1.
		nameFilter := mobyclient.Filters{}.Add("name", "many-exposed-ports-0")
		containerList := mobyclient.ContainerListOptions{Filters: nameFilter}

		// require.NoError/require.Eventually call t.FailNow(), which only
		// unwinds the calling goroutine via runtime.Goexit() rather than
		// failing the test from the parent goroutine's perspective -- use
		// assert here so a failure is recorded on t without silently
		// swallowing it.
		var containerID string
		assert.Eventually(t, func() bool {
			list, err := client.ContainerList(context.Background(), containerList)
			assert.NoError(t, err)
			if err != nil {
				return false
			}
			for _, c := range list {
				for _, n := range c.Names {
					if strings.HasSuffix(n, "many-exposed-ports-0") {
						containerID = c.ID
						return true
					}
				}
			}
			return false
		}, time.Second*10, time.Millisecond*500)

		// Inspect while the build (sleep 3) is still running -- the service
		// container is removed as part of the build's own cleanup, which
		// happens synchronously before build.Run returns below.
		info, err := client.ContainerInspect(context.Background(), containerID)
		assert.NoError(t, err)
		assert.Len(t, info.Config.ExposedPorts, 25,
			"the real daemon should report all 25 declared ports on the container, "+
				"independent of the runner's own 20-port healthcheck cap")
	}()

	successfulBuild, err := common.GetRemoteBuildResponse("sleep 3")
	require.NoError(t, err)
	successfulBuild.Services = spec.Services{{Name: image, Alias: "service-1"}}

	build := &common.Build{
		Job: successfulBuild,
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Executor: "docker",
				Docker: &common.DockerConfig{
					Image:      common.TestAlpineImage,
					PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
				},
			},
		},
		ExecutorProvider: docker_executor.NewProvider(),
	}

	err = build.Run(context.Background(), &common.Config{}, &common.Trace{Writer: os.Stdout})
	assert.NoError(t, err, "build should succeed even though the service exposes more than 20 ports")

	wg.Wait()
}

func Test_CacheVolumeProtected(t *testing.T) {
	test.SkipIfGitLabCIOn(t, test.OSWindows)
	helpers.SkipIntegrationTests(t, "docker", "info")

	tests := map[string]struct {
		protectedRef          bool
		cacheKey              string
		noCache               bool
		gitFetch              bool
		expectProtectedVolume bool
	}{
		"not protected ref, not protected cache key":   {protectedRef: false, cacheKey: "blammo", expectProtectedVolume: false},
		"not protected ref, non_protected cache key":   {protectedRef: false, cacheKey: "blammo-non_protected", expectProtectedVolume: false},
		"protected ref, unsuffixed key (setting off)":  {protectedRef: true, cacheKey: "blammo", expectProtectedVolume: false},
		"protected ref, non_protected key (unprotect)": {protectedRef: true, cacheKey: "blammo-non_protected", expectProtectedVolume: false},
		"not protected ref, protected cache key":       {protectedRef: false, cacheKey: "blammo-protected", expectProtectedVolume: false},
		"protected ref, protected cache key":           {protectedRef: true, cacheKey: "blammo-protected", expectProtectedVolume: true},
		"protected ref, no cache":                      {protectedRef: true, noCache: true, expectProtectedVolume: true},
		"not protected ref, no cache":                  {protectedRef: false, noCache: true, expectProtectedVolume: false},
		"protected ref, unsuffixed key, git fetch": {
			protectedRef: true, cacheKey: "blammo", gitFetch: true, expectProtectedVolume: false,
		},
		"not protected ref, unsuffixed key, git fetch": {
			protectedRef: false, cacheKey: "blammo", gitFetch: true, expectProtectedVolume: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			successfulBuild, err := common.GetRemoteSuccessfulBuild()
			assert.NoError(t, err)

			successfulBuild.GitInfo.Protected = &tt.protectedRef

			successfulBuild.JobInfo.ProjectID = time.Now().Unix()
			successfulBuild.Cache = spec.Caches{
				spec.Cache{
					Key:   tt.cacheKey,
					Paths: spec.ArtifactPaths{"cached/*"},
				},
			}
			if tt.noCache {
				successfulBuild.Cache = nil
			}
			if tt.gitFetch {
				successfulBuild.Variables = append(successfulBuild.Variables,
					spec.Variable{Key: "GIT_STRATEGY", Value: "fetch"})
			}

			build := &common.Build{
				Job: successfulBuild,
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						Executor: "docker",
						Docker: &common.DockerConfig{
							Image:      common.TestAlpineImage,
							PullPolicy: common.StringOrArray{common.PullPolicyIfNotPresent},
							Volumes:    []string{"/cache"},
						},
						Cache: &cacheconfig.Config{},
					},
				},
				ExecutorProvider: docker_executor.NewProvider(),
			}

			// Run a job. We only care that the cache volume is created.
			_, err = buildtest.RunBuildReturningOutput(t, build)
			require.NoError(t, err)

			client, err := docker.New(docker.Credentials{})
			require.NoError(t, err, "creating docker client")
			defer client.Close()

			// Inspect the created volumes
			vols, err := client.VolumeList(context.Background(), mobyclient.VolumeListOptions{
				Filters: mobyclient.Filters{}.Add("name", build.ProjectRealUniqueName()),
			})
			require.NoError(t, err)

			volumesAt := func(destination string) []volume.Volume {
				var found []volume.Volume
				for _, v := range vols.Items {
					if v.Labels["com.gitlab.gitlab-runner.destination"] == destination {
						found = append(found, v)
					}
				}
				return found
			}

			assertProtection := func(t *testing.T, vol volume.Volume, protected bool) {
				t.Helper()
				assert.Equal(t, "cache", vol.Labels["com.gitlab.gitlab-runner.type"], "volume label 'com.gitlab.gitlab-runner.type' should be 'cache'")
				assert.Equal(t, protected, strings.HasSuffix(vol.Name, "-protected"), "volume %q protected suffix", vol.Name)
				assert.Equal(t, strconv.FormatBool(protected), vol.Labels["com.gitlab.gitlab-runner.protected"], "volume %q protected label", vol.Name)
			}

			cacheVols := volumesAt("/cache")
			require.Len(t, cacheVols, 1)
			assertProtection(t, cacheVols[0], tt.expectProtectedVolume)

			if tt.gitFetch {
				// The build volume always follows ref protection, whatever the cache keys say.
				buildVols := volumesAt(build.RootDir)
				require.Len(t, buildVols, 1)
				assertProtection(t, buildVols[0], tt.protectedRef)
			}
		})
	}
}

func setupExecutor(t *testing.T, build *common.Build) {
	build.ExecutorProvider = docker_executor.NewProvider()
}
