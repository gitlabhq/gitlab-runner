//go:build !integration

package helpers

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	clihelpers "gitlab.com/gitlab-org/golang-cli-helpers"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
)

var downloaderCredentials = common.JobCredentials{
	ID:    1000,
	Token: "test",
	URL:   "test",
}

func TestArtifactsDownloaderRequirements(t *testing.T) {
	removeHook := helpers.MakeFatalToPanic()
	defer removeHook()

	cmd := ArtifactsDownloaderCommand{}
	assert.Panics(t, func() {
		cmd.Execute(nil)
	})
}

func TestArtifactsDownloader(t *testing.T) {
	testCases := map[string]struct {
		downloadState                common.DownloadState
		directDownload               bool
		stagingDir                   string
		expectedSuccess              bool
		expectedDownloadCalled       int
		expectedDirectDownloadCalled int
	}{
		"download not found": {
			downloadState:          common.DownloadNotFound,
			expectedSuccess:        false,
			expectedDownloadCalled: 1,
		},
		"download forbidden": {
			downloadState:          common.DownloadForbidden,
			expectedSuccess:        false,
			expectedDownloadCalled: 1,
		},
		"download unauthorized": {
			downloadState:          common.DownloadUnauthorized,
			expectedSuccess:        false,
			expectedDownloadCalled: 1,
		},
		"retries are called": {
			downloadState:          common.DownloadFailed,
			expectedSuccess:        false,
			expectedDownloadCalled: 3,
		},
		"first try is always direct download": {
			downloadState:                common.DownloadFailed,
			directDownload:               true,
			expectedSuccess:              false,
			expectedDirectDownloadCalled: 1,
			expectedDownloadCalled:       3,
		},
		"downloads artifact without direct download if requested": {
			downloadState:                common.DownloadSucceeded,
			directDownload:               false,
			expectedSuccess:              true,
			expectedDirectDownloadCalled: 0,
			expectedDownloadCalled:       1,
		},
		"downloads artifact with direct download if requested": {
			downloadState:                common.DownloadSucceeded,
			directDownload:               true,
			expectedSuccess:              true,
			expectedDirectDownloadCalled: 1,
			expectedDownloadCalled:       1,
		},
		"setting invalid staging directory": {
			downloadState: common.DownloadSucceeded,
			stagingDir:    "/dev/null",
		},
	}

	removeHook := helpers.MakeFatalToPanic()
	defer removeHook()

	for testName, testCase := range testCases {
		OnEachZipArchiver(t, func(t *testing.T) {
			t.Run(testName, func(t *testing.T) {
				network := &testNetwork{
					downloadState: testCase.downloadState,
				}
				cmd := ArtifactsDownloaderCommand{
					JobCredentials: downloaderCredentials,
					DirectDownload: testCase.directDownload,
					network:        network,
					retryHelper: retryHelper{
						Retry: 2,
					},
					StagingDir: testCase.stagingDir,
				}

				cdTempDir(t)

				if testCase.expectedSuccess {
					require.NotPanics(t, func() {
						cmd.Execute(nil)
					})

					assert.FileExists(t, artifactsTestArchivedFile)
				} else {
					require.Panics(t, func() {
						cmd.Execute(nil)
					})
				}

				assert.Equal(t, testCase.expectedDirectDownloadCalled, network.directDownloadCalled)
				assert.Equal(t, testCase.expectedDownloadCalled, network.downloadCalled)
			})
		})
	}
}

// Some version of urfave have a bug that causes it to balk when the value of an
// argument starts with a `-`. This test is here to ensure we don't up/down
// grade to version of urfave with this bug.
// See https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29448 and
// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29193
func Test_URFavArgParsing(t *testing.T) {
	app := cli.NewApp()
	app.Name = "gitlab-runner-helper"
	app.Usage = "a GitLab Runner Helper"
	app.Version = common.AppVersion.ShortLine()
	app.Commands = []cli.Command{
		NewArtifactsDownloaderCommand(),
	}

	jobToken := "-Abajdbajdbajb"

	cdTempDir(t)

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, jobToken, r.Header.Get("Job-Token"))

		w.WriteHeader(http.StatusOK)
		zw := zip.NewWriter(w)
		defer zw.Close()
		w1, err := zw.Create("foo.txt")
		require.NoError(t, err)
		_, err = w1.Write(bytes.Repeat([]byte("198273qhnjbqwdjbqwe2109u3abcdef3"), 1024*1024))
		require.NoError(t, err)
	}))
	defer s.Close()

	args := []string{
		"gitlab-runner-helper",
		"artifacts-downloader",
		"--url", s.URL,
		"--token", jobToken,
		"--id", "12345",
	}

	err := app.Run(args)
	assert.NoError(t, err)

	if err != nil {
		assert.NotContains(t, err.Error(), "WARNING: Missing build ID (--id)")
		assert.NotContains(t, err.Error(), "FATAL: Incomplete arguments ")
	}
}

// The runner passes --direct-download=<bool>, which must override
// FF_USE_DIRECT_DOWNLOAD, still exported into the job environment.
func TestArtifactsDownloaderDirectDownloadFlag(t *testing.T) {
	tests := map[string]struct {
		env      string
		args     []string
		expected bool
	}{
		"env only":            {env: "true", expected: true},
		"flag false over env": {env: "true", args: []string{"--direct-download=false"}, expected: false},
		"flag true over env":  {env: "false", args: []string{"--direct-download=true"}, expected: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FF_USE_DIRECT_DOWNLOAD", tc.env)

			cmd := &ArtifactsDownloaderCommand{}
			app := cli.NewApp()
			app.Flags = clihelpers.GetFlagsFromStruct(cmd)
			app.Action = func(*cli.Context) {}

			require.NoError(t, app.Run(append([]string{"helper"}, tc.args...)))
			assert.Equal(t, tc.expected, cmd.DirectDownload)
		})
	}
}

func TestArtifactsDownloaderCleansUpTempFileOnFailure(t *testing.T) {
	if os.Getenv("GITLAB_RUNNER_ARTIFACTS_DOWNLOADER_SUBPROCESS") == "1" {
		stagingDir := os.Getenv("GITLAB_RUNNER_TEST_STAGING_DIR")
		mode := os.Getenv("GITLAB_RUNNER_TEST_MODE")

		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case "download_error":
				w.WriteHeader(http.StatusNotFound)
			case "extract_error":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("not-a-valid-archive"))
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer s.Close()

		app := cli.NewApp()
		app.Commands = []cli.Command{NewArtifactsDownloaderCommand()}
		_ = app.Run([]string{
			"gitlab-runner-helper",
			"artifacts-downloader",
			"--url", s.URL,
			"--token", "test-token",
			"--id", "12345",
			"--archiver-staging-dir", stagingDir,
		})
		return
	}

	tests := []string{"download_error", "extract_error"}
	for _, mode := range tests {
		t.Run(mode, func(t *testing.T) {
			stagingDir := t.TempDir()
			workDir := t.TempDir()

			cmd := exec.Command(os.Args[0], "-test.run=^TestArtifactsDownloaderCleansUpTempFileOnFailure$")
			cmd.Dir = workDir
			cmd.Env = append(
				os.Environ(),
				"GITLAB_RUNNER_ARTIFACTS_DOWNLOADER_SUBPROCESS=1",
				"GITLAB_RUNNER_TEST_STAGING_DIR="+stagingDir,
				"GITLAB_RUNNER_TEST_MODE="+mode,
			)

			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "expected non-zero exit code, output: %s", string(output))
			assert.Equal(t, 1, exitErr.ExitCode(), "output: %s", string(output))

			entries, err := os.ReadDir(stagingDir)
			require.NoError(t, err)
			assert.Empty(t, entries, "expected staging directory to be empty after failed %s", mode)
		})
	}
}
