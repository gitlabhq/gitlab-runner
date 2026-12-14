//go:build !integration

package shells

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/cache/cacheconfig"
	"gitlab.com/gitlab-org/gitlab-runner/cache/cachekey"
	_ "gitlab.com/gitlab-org/gitlab-runner/cache/test"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/tls"
	url_helpers "gitlab.com/gitlab-org/gitlab-runner/helpers/url"
)

func TestAbstractShell_guardGetSourcesScriptHooks(t *testing.T) {
	testCases := []struct {
		name     string
		strategy common.GitStrategy
		script   []string
		setup    func(t *testing.T) ShellWriter
	}{
		{
			name:   "no scripts",
			script: []string{},
			setup: func(t *testing.T) ShellWriter {
				return NewMockShellWriter(t)
			},
		},
		{
			name:     "git strategy none",
			strategy: common.GitNone,
			script:   []string{"test"},
			setup: func(t *testing.T) ShellWriter {
				return NewMockShellWriter(t)
			},
		},
		{
			name:     "git strategy empty",
			strategy: common.GitEmpty,
			script:   []string{"test"},
			setup: func(t *testing.T) ShellWriter {
				return NewMockShellWriter(t)
			},
		},
		{
			name:   "writes command",
			script: []string{"test"},
			setup: func(t *testing.T) ShellWriter {
				msw := NewMockShellWriter(t)
				msw.On("Noticef", "$ %s", "test").Once().Return()
				msw.On("Line", "test").Once().Return()
				msw.On("CheckForErrors").Once().Return()
				return msw
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockShellWriter := tc.setup(t)
			shell := AbstractShell{}

			shell.guardGetSourcesScriptHooks(
				mockShellWriter,
				common.ShellScriptInfo{
					Build: &common.Build{
						Job: spec.Job{
							Variables: spec.Variables{
								{Key: "GIT_STRATEGY", Value: string(tc.strategy)},
								{Key: "GIT_CHECKOUT", Value: "false"},
							},
						},
					},
				},
				"",
				func() []string { return tc.script },
			)
		})
	}
}

func TestAbstractShell_writeClearGitCredentials(t *testing.T) {
	tests := map[string]struct {
		repoURL string
		// empty when no `git credential reject` is expected at all
		expectedRemoteHost string
	}{
		"https URL": {
			repoURL:            "https://gitlab-ci-token:xxx@example.com:3443/project/repo.git",
			expectedRemoteHost: "https://example.com:3443",
		},
		"http URL": {
			repoURL:            "http://example.com/project/repo.git",
			expectedRemoteHost: "http://example.com",
		},
		// The local repository the integration tests clone from is built with path.Clean, so
		// it reaches the runner with forward slashes.
		"windows path parses as a scheme without a host": {
			repoURL: "C:/builds/group/project",
		},
		"windows path with backslashes": {
			repoURL: `C:\builds\group\project`,
		},
		"unix path parses as neither scheme nor host": {
			repoURL: "/builds/group/project",
		},
		"file URL has no host": {
			repoURL: "file:///builds/group/project",
		},
		// A host alone is not enough: git has no credentials to erase for this scheme.
		"git URL has a host but an unhandled scheme": {
			repoURL: "git://example.com/group/project.git",
		},
		"ssh URL": {
			repoURL:            "ssh://git@example.com/group/project.git",
			expectedRemoteHost: "ssh://example.com",
		},
		"no URL": {
			repoURL: "",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{RepoURL: tc.repoURL},
				},
			}

			mockWriter := NewMockShellWriter(t)
			if tc.expectedRemoteHost != "" {
				expectClearGitCredentials(mockWriter, tc.expectedRemoteHost)
			}

			new(AbstractShell).writeClearGitCredentials(mockWriter, build)
		})
	}
}

func TestWriteGitSSLConfig(t *testing.T) {
	expectedURL := "https://example.com:3443"

	shell := AbstractShell{}
	build := &common.Build{
		Runner: &common.RunnerConfig{},
		Job: spec.Job{
			GitInfo: spec.GitInfo{
				RepoURL: "https://gitlab-ci-token:xxx@example.com:3443/project/repo.git",
			},
			TLSData: spec.TLSData{
				CAChain:  "CA_CHAIN",
				AuthCert: "TLS_CERT",
				AuthKey:  "TLS_KEY",
			},
		},
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("EnvVariableKey", tls.VariableCAFile).Return("VariableCAFile").Once()
	mockWriter.On("EnvVariableKey", tls.VariableCertFile).Return("VariableCertFile").Once()
	mockWriter.On("EnvVariableKey", tls.VariableKeyFile).Return("VariableKeyFile").Once()

	mockWriter.On(
		"CommandArgExpand",
		"git",
		"config",
		fmt.Sprintf("http.%s.%s", expectedURL, "sslCAInfo"),
		"VariableCAFile",
	).Once()
	mockWriter.On(
		"CommandArgExpand",
		"git",
		"config",
		fmt.Sprintf("http.%s.%s", expectedURL, "sslCert"),
		"VariableCertFile",
	).Once()
	mockWriter.On(
		"CommandArgExpand",
		"git",
		"config",
		fmt.Sprintf("http.%s.%s", expectedURL, "sslKey"),
		"VariableKeyFile",
	).Once()

	shell.writeGitSSLConfig(mockWriter, build, nil)
}

func getJobResponseWithMultipleArtifacts() spec.Job {
	return spec.Job{
		ID:    1000,
		Token: "token",
		Artifacts: spec.Artifacts{
			spec.Artifact{
				Paths: []string{"default"},
			},
			spec.Artifact{
				Paths: []string{"on-success"},
				When:  spec.ArtifactWhenOnSuccess,
			},
			spec.Artifact{
				Paths: []string{"on-failure"},
				When:  spec.ArtifactWhenOnFailure,
			},
			spec.Artifact{
				Paths: []string{"always"},
				When:  spec.ArtifactWhenAlways,
			},
			spec.Artifact{
				Paths:  []string{"zip-archive"},
				When:   spec.ArtifactWhenAlways,
				Format: spec.ArtifactFormatZip,
				Type:   "archive",
			},
			spec.Artifact{
				Paths:  []string{"gzip-junit"},
				When:   spec.ArtifactWhenAlways,
				Format: spec.ArtifactFormatGzip,
				Type:   "junit",
			},
		},
	}
}

func TestWriteWritingArtifactsOnSuccess(t *testing.T) {
	gitlabURL := "https://example.com:3443"

	shell := AbstractShell{}
	build := &common.Build{
		Job: getJobResponseWithMultipleArtifacts(),
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				URL: gitlabURL,
			},
		},
	}
	info := common.ShellScriptInfo{
		RunnerCommand: "gitlab-runner-helper",
		Build:         build,
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Variable", mock.Anything)
	mockWriter.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
	mockWriter.On("SourceEnv", "path/to/env/file").Once()
	mockWriter.On("Cd", mock.Anything)
	mockWriter.On("IfCmd", "gitlab-runner-helper", "--version")
	mockWriter.On("Noticef", mock.Anything)
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "default",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "on-success",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "always",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "zip-archive",
		"--artifact-format", "zip",
		"--artifact-type", "archive",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "gzip-junit",
		"--artifact-format", "gzip",
		"--artifact-type", "junit",
	).Once()
	mockWriter.On("Else")
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything)
	mockWriter.On("EndIf")

	err := shell.writeScript(t.Context(), mockWriter, common.BuildStageUploadOnSuccessArtifacts, info)
	require.NoError(t, err)
}

func TestWriteWritingArtifactsOnFailure(t *testing.T) {
	gitlabURL := "https://example.com:3443"

	shell := AbstractShell{}
	build := &common.Build{
		Job: getJobResponseWithMultipleArtifacts(),
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				URL: gitlabURL,
			},
		},
	}
	info := common.ShellScriptInfo{
		RunnerCommand: "gitlab-runner-helper",
		Build:         build,
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Variable", mock.Anything)
	mockWriter.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
	mockWriter.On("SourceEnv", "path/to/env/file").Once()
	mockWriter.On("Cd", mock.Anything)
	mockWriter.On("IfCmd", "gitlab-runner-helper", "--version")
	mockWriter.On("Noticef", mock.Anything)
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "on-failure",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "always",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "zip-archive",
		"--artifact-format", "zip",
		"--artifact-type", "archive",
	).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "gzip-junit",
		"--artifact-format", "gzip",
		"--artifact-type", "junit",
	).Once()
	mockWriter.On("Else")
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything)
	mockWriter.On("EndIf")

	err := shell.writeScript(t.Context(), mockWriter, common.BuildStageUploadOnFailureArtifacts, info)
	require.NoError(t, err)
}

func TestArtifactsHelperCommandsIgnoreAPIURL(t *testing.T) {
	gitlabURL := "https://example.com:3443"
	allowHTTP2 := false

	shell := AbstractShell{}
	build := &common.Build{
		Job: spec.Job{
			ID:    1000,
			Token: "token",
			Artifacts: spec.Artifacts{
				spec.Artifact{Paths: []string{"default"}},
			},
		},
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				URL:        gitlabURL,
				APIURL:     "https://api.internal.example.com",
				AllowHTTP2: &allowHTTP2,
			},
		},
	}
	info := common.ShellScriptInfo{
		RunnerCommand: "gitlab-runner-helper",
		Build:         build,
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Variable", mock.MatchedBy(func(variable spec.Variable) bool {
		return variable.Key == "RUNNER_ALLOW_HTTP2" && variable.Value == "false" && variable.Internal
	})).Once()
	mockWriter.On("Variable", mock.Anything)
	mockWriter.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
	mockWriter.On("SourceEnv", "path/to/env/file").Once()
	mockWriter.On("Cd", mock.Anything)
	mockWriter.On("IfCmd", "gitlab-runner-helper", "--version")
	mockWriter.On("Noticef", mock.Anything)
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", gitlabURL,
		"--token", "token",
		"--id", "1000",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "default",
	).Once()
	mockWriter.On("Else")
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything)
	mockWriter.On("EndIf")

	err := shell.writeScript(t.Context(), mockWriter, common.BuildStageUploadOnSuccessArtifacts, info)
	require.NoError(t, err)

	mockWriter.On("Noticef", mock.Anything, mock.Anything, mock.Anything)
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-downloader",
		"--url", gitlabURL,
		"--token", "dep-token",
		"--id", "999",
		"--direct-download=true",
	).Once()

	shell.downloadArtifacts(mockWriter, spec.Dependency{ID: 999, Name: "build", Token: "dep-token"}, info)
}

func TestWriteWritingArtifactsWithExcludedPaths(t *testing.T) {
	shell := AbstractShell{}

	build := &common.Build{
		Job: spec.Job{
			ID:    1001,
			Token: "token",
			Artifacts: spec.Artifacts{
				spec.Artifact{
					Paths:   []string{"include/**"},
					Exclude: []string{"include/exclude/*"},
					When:    spec.ArtifactWhenAlways,
					Format:  spec.ArtifactFormatZip,
					Type:    "archive",
				},
			},
		},
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{
				URL: "https://gitlab.example.com",
			},
		},
	}

	info := common.ShellScriptInfo{
		RunnerCommand: "gitlab-runner-helper",
		Build:         build,
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Variable", mock.Anything)
	mockWriter.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
	mockWriter.On("SourceEnv", "path/to/env/file").Once()
	mockWriter.On("Cd", mock.Anything).Once()
	mockWriter.On("IfCmd", "gitlab-runner-helper", "--version").Once()
	mockWriter.On("Noticef", mock.Anything).Once()
	mockWriter.On(
		"Command", "gitlab-runner-helper", "artifacts-uploader",
		"--url", "https://gitlab.example.com",
		"--token", "token",
		"--id", "1001",
		"--timeout", "1h0m0s",
		"--response-header-timeout", "10m0s",
		"--path", "include/**",
		"--exclude", "include/exclude/*",
		"--artifact-format", "zip",
		"--artifact-type", "archive",
	).Once()
	mockWriter.On("Else").Once()
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything).Once()
	mockWriter.On("EndIf").Once()

	err := shell.writeScript(t.Context(), mockWriter, common.BuildStageUploadOnSuccessArtifacts, info)
	require.NoError(t, err)
}

func getJobResponseWithCachePaths() spec.Job {
	return spec.Job{
		ID:    1000,
		Token: "token",
		JobInfo: spec.JobInfo{
			Name: "some-job-name",
		},
		GitInfo: spec.GitInfo{
			Ref: "some-git-ref",
		},
		Cache: spec.Caches{
			spec.Cache{
				Key:       "cache-key1",
				Untracked: true,
				Policy:    spec.CachePolicyPush,
				Paths:     []string{"vendor/"},
				When:      spec.CacheWhenOnSuccess,
			},
			spec.Cache{
				Key:    "cache-key1",
				Policy: spec.CachePolicyPush,
				Paths:  []string{"some/path1", "other/path2"},
				When:   spec.CacheWhenOnSuccess,
			},
			spec.Cache{
				Key:       "cache-key1",
				Untracked: true,
				Policy:    spec.CachePolicyPush,
				Paths:     []string{"when-on-failure"},
				When:      spec.CacheWhenOnFailure,
			},
			spec.Cache{
				Key:    "cache-key1",
				Policy: spec.CachePolicyPush,
				Paths:  []string{"when-always"},
				When:   spec.CacheWhenAlways,
			},
			spec.Cache{
				Key:   "", // this forces the default cache key, comprised of the job name & the git ref
				Paths: []string{"unset-cache-key"},
				When:  spec.CacheWhenAlways,
			},
		},
	}
}

var headerMatcher = mock.MatchedBy(func(arg string) bool {
	return regexp.
		MustCompile(`^(Header-1: a value|X-Fakecloud-Meta-Cachekey: (cache-key1|some-job-name\/some-git-ref))$`).
		MatchString(arg)
})

var checkURLMatcher = mock.MatchedBy(func(arg string) bool {
	u, err := url.Parse(arg)
	return err == nil && u.Scheme == "test" && u.Host == "head"
})

func localCacheFileMatcher(t *testing.T, expectedCacheDir string) any {
	expectedCacheDir = regexp.QuoteMeta(expectedCacheDir)
	sep := regexp.QuoteMeta(string(filepath.Separator))
	cacheKey := ".+" // can be different for hashed & unhashed cache keys
	re := regexp.MustCompile("^" + expectedCacheDir + sep + cacheKey + sep + "cache.zip" + "$")
	return mock.MatchedBy(func(actualCacheFile string) bool {
		return assert.Regexp(t, re, actualCacheFile, "local cache file path")
	})
}

func TestWriteWritingArchiveCache(t *testing.T) {
	const (
		gitlabURL    = "https://example.com:3443"
		cacheEnvFile = "/some/path/to/runner-cache-env"
	)

	shell := AbstractShell{}

	// for caches on the build see: getJobResponseWithCachePaths
	buildStages := map[common.BuildStage][][]any{
		common.BuildStageArchiveOnSuccessCache: [][]any{
			{"--path", "vendor/", "--untracked"},
			{"--path", "some/path1", "--path", "other/path2"},
			{"--path", "when-always"},
			{"--path", "unset-cache-key"},
		},
		common.BuildStageArchiveOnFailureCache: [][]any{
			{"--path", "when-on-failure", "--untracked"},
			{"--path", "when-always"},
			{"--path", "unset-cache-key"},
		},
	}

	tests := map[string]struct {
		cacheType                    string
		uploadArgs                   []any
		additionalExpectedAssertions func(shellWriter *MockShellWriter, nrOfCaches int)
	}{
		"no cache upload": {},
		"pre-signed URL cache": {
			cacheType: "test",
			uploadArgs: []any{
				"--url", mock.Anything,
				"--header", headerMatcher,
				"--header", headerMatcher,
				"--check-url", checkURLMatcher,
			},
		},
		"GoCloud cache": {
			cacheType: "goCloudTest",
			uploadArgs: []any{
				"--gocloud-url", mock.Anything,
			},
		},
	}

	for buildStage, expectedArgsPerCache := range buildStages {
		t.Run(string(buildStage), func(t *testing.T) {
			for tn, tt := range tests {
				t.Run(tn, func(t *testing.T) {
					info := common.ShellScriptInfo{
						RunnerCommand: "gitlab-runner-helper",
						Build: &common.Build{
							CacheDir: "cache_dir",
							Job:      getJobResponseWithCachePaths(),
							Runner: &common.RunnerConfig{
								RunnerSettings: common.RunnerSettings{
									Cache: &cacheconfig.Config{
										Type:   tt.cacheType,
										Shared: true,
									},
								},
								RunnerCredentials: common.RunnerCredentials{
									URL: gitlabURL,
								},
							},
						},
					}

					mockWriter := NewMockShellWriter(t)
					mockWriter.On("Variable", mock.MatchedBy(func(v spec.Variable) bool {
						return v.Key == "GITLAB_ENV"
					})).Once()
					mockWriter.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
					mockWriter.On("SourceEnv", "path/to/env/file").Once()
					mockWriter.On("Cd", mock.Anything).Once()

					for _, perCacheCommandArgs := range expectedArgsPerCache {
						allArgs := slices.Concat(
							// we expect this cmd & args, even if we don't upload
							[]any{
								"gitlab-runner-helper",
								"cache-archiver",
								"--file", localCacheFileMatcher(t, info.Build.CacheDir),
								"--alternate-file", localCacheFileMatcher(t, info.Build.CacheDir),
								"--timeout", mock.Anything,
							},
							// args per cache, e.g. paths of to-be-cached files
							perCacheCommandArgs,
							// args for the upload, e.g. URL, headers, env file
							tt.uploadArgs,
							// lastly, we expect the env file arg
							[]any{
								"--env-file", cacheEnvFile,
							},
						)

						mockWriter.On("IfCmd", "gitlab-runner-helper", "--version").Once()
						mockWriter.On("Noticef", "Creating cache %s...", mock.Anything).Once()

						mockWriter.On("IfCmdWithOutput", allArgs...).Once()

						mockWriter.On("Noticef", "Created cache").Once()
						mockWriter.On("Else").Once()
						mockWriter.On("Warningf", "Failed to create cache").Once()
						mockWriter.On("EndIf").Once()
						mockWriter.On("Else").Once()
						mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything).Once()
						mockWriter.On("EndIf").Once()

						mockWriter.On("DotEnvVariables", "gitlab_runner_cache_env", mock.Anything).Return(cacheEnvFile).Once()
						mockWriter.On("RmFile", cacheEnvFile).Once()
					}

					varCount := len(info.Build.GetAllVariables())
					mockWriter.On("Variable", mock.Anything).Times(varCount)

					err := shell.writeScript(t.Context(), mockWriter, buildStage, info)
					require.NoError(t, err)
				})
			}
		})
	}
}

func TestWriteArchiveCache_RedactURL(t *testing.T) {
	shell := AbstractShell{}

	info := common.ShellScriptInfo{
		RunnerCommand: "gitlab-runner-helper",
		Build: &common.Build{
			CacheDir: "cache_dir",
			Job:      getJobResponseWithCachePaths(),
			Runner: &common.RunnerConfig{
				RunnerSettings: common.RunnerSettings{
					Cache: &cacheconfig.Config{
						Type:      "test",
						Shared:    true,
						RedactURL: true,
					},
				},
				RunnerCredentials: common.RunnerCredentials{
					URL: "https://example.com",
				},
			},
		},
	}

	redactSeen := false
	checkRedact := func(args mock.Arguments) {
		for _, a := range args {
			if s, ok := a.(string); ok && s == "--redact-url" {
				redactSeen = true
			}
		}
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Variable", mock.Anything).Maybe()
	mockWriter.On("TmpFile", mock.Anything).Return("path/to/env/file").Maybe()
	mockWriter.On("SourceEnv", mock.Anything).Maybe()
	mockWriter.On("Cd", mock.Anything).Maybe()
	mockWriter.On("IfCmd", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Noticef", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Noticef", mock.Anything).Maybe()
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Warningf", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Else").Maybe()
	mockWriter.On("EndIf").Maybe()
	mockWriter.On("DotEnvVariables", mock.Anything, mock.Anything).Return("/env-file").Maybe()
	mockWriter.On("RmFile", mock.Anything).Maybe()
	mockWriter.On("IfCmdWithOutput", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything,
	).Maybe().Run(checkRedact)

	err := shell.writeScript(t.Context(), mockWriter, common.BuildStageArchiveOnSuccessCache, info)
	require.NoError(t, err)
	assert.True(t, redactSeen, "--redact-url flag missing from cache-archiver args")
}

func TestExtractCache_RedactURL(t *testing.T) {
	shell := AbstractShell{}

	build := &common.Build{
		BuildDir: "/builds",
		CacheDir: "/cache",
		Job: spec.Job{
			JobInfo: spec.JobInfo{ProjectID: 1},
			Cache: spec.Caches{
				{Key: "mykey", Policy: spec.CachePolicyPull, Paths: []string{"vendor/"}},
			},
		},
		Runner: &common.RunnerConfig{
			RunnerSettings: common.RunnerSettings{
				Cache: &cacheconfig.Config{
					Type:      "test",
					Shared:    true,
					RedactURL: true,
				},
			},
			RunnerCredentials: common.RunnerCredentials{
				URL: "https://example.com",
			},
		},
	}

	info := common.ShellScriptInfo{
		RunnerCommand: "runner-command",
		Build:         build,
	}

	redactSeen := false
	checkRedact := func(args mock.Arguments) {
		for _, a := range args {
			if s, ok := a.(string); ok && s == "--redact-url" {
				redactSeen = true
			}
		}
	}

	mockWriter := NewMockShellWriter(t)
	mockWriter.On("Noticef", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Noticef", mock.Anything).Maybe()
	mockWriter.On("Warningf", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything).Maybe()
	mockWriter.On("Else").Maybe()
	mockWriter.On("EndIf").Maybe()
	mockWriter.On("IfCmd", mock.Anything, mock.Anything).Maybe()
	mockWriter.On("IfDirectory", mock.Anything).Return(true).Maybe()
	mockWriter.On("IfFile", mock.Anything).Return(true).Maybe()
	mockWriter.On("IfCmdWithOutputArgExpand", "test", "$(id -u)", "=", "0").Maybe()
	mockWriter.On("Line", mock.Anything).Return("").Maybe()
	mockWriter.On("IfCmdWithOutput", mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Maybe().Run(checkRedact)

	err := shell.cacheExtractor(t.Context(), mockWriter, info)
	require.NoError(t, err)
	assert.True(t, redactSeen, "--redact-url flag missing from cache-extractor args")
}

func TestAbstractShell_handleGetSourcesStrategy(t *testing.T) {
	const (
		// The jobResponse is always a http(s) URL. If it were a `git@example.com/...` URL, go's url.Parse() would fail. To
		// make the runner pull via SSH, `clone_url` would need to be used, to change from a http(s) URL to an SSH URL.
		repoURI        = "https://gitlab-ci-token:pass@example.com/project/repo.git"
		cleanedRepoURI = "https://example.com/project/repo.git"
		repoHostURI    = "https://example.com"
	)

	v := common.AppVersion
	userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)

	withoutNative := func(m *MockShellWriter, repoURI, buildDir, templateDir string) {
		m.EXPECT().Noticef("Fetching changes...").Once()

		expectGitHeadRemoval(m, buildDir)
		m.EXPECT().Command("git", "init", buildDir, "--template", templateDir).Once()
		m.EXPECT().Cd("build/dir").Once()

		m.EXPECT().IfCmd("git", "remote", "add", "origin", repoURI).Once()
		m.EXPECT().Noticef("Created fresh repository.").Once()
		m.EXPECT().Else().Once()
		m.EXPECT().Command("git", "remote", "set-url", "origin", repoURI).Once()
		calls := expectSetupExistingRepoConfig(m, externalGitConfigFile)
		require.NotNil(t, calls)
		m.EXPECT().EndIf().Once()

		m.EXPECT().IfFile(".git/shallow").Once()
		m.EXPECT().Command("git", "-c", userAgent, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet", "--unshallow").Once()
		m.EXPECT().Else().Once()
		m.EXPECT().Command("git", "-c", userAgent, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet").Once()
		m.EXPECT().EndIf().Once()
	}

	expectedInsteadOfs := func(useTokenFromEnv bool) [][2]string {
		if useTokenFromEnv {
			// when we use the token from the env (FF_GIT_URLS_WITHOUT_TOKENS) we don't expect any setup of (externalized)
			// insteadOfs; it's handled by the git credential helper
			return nil
		}
		return [][2]string{
			{"https://gitlab-ci-token:pass@example.com/project/repo.git", "https://example.com/project/repo.git"},
		}
	}

	testCases := []struct {
		name              string
		buildDir          string
		depth             int
		ref               string
		gitStrategy       string
		cloneExtraArgs    string
		nativeClone       bool
		setupExpectations func(shellWriter *MockShellWriter, repoURL, buildDir, templateDir string)
	}{
		{
			name:              "clone strategy without native",
			buildDir:          "build/dir",
			gitStrategy:       "clone",
			setupExpectations: withoutNative,
		},
		{
			name:        "clone strategy with native",
			buildDir:    "build/dir",
			gitStrategy: "clone",
			nativeClone: true,
			setupExpectations: func(m *MockShellWriter, repoURI, buildDir, templateDir string) {
				m.EXPECT().IfGitVersionIsAtLeast("2.49").Once()
				m.EXPECT().Noticef("Cloning repository...").Once()

				m.EXPECT().Command("git", "-c", userAgent, "clone", "--no-checkout", repoURI, buildDir, "--template", templateDir).Once()
				m.EXPECT().Cd("build/dir").Once()

				m.EXPECT().Else().Once()
				withoutNative(m, repoURI, buildDir, templateDir)
				m.EXPECT().EndIf().Once()
			},
		},
		{
			name:        "clone strategy with native and branch ref",
			buildDir:    "build/dir",
			gitStrategy: "clone",
			nativeClone: true,
			ref:         "feature",
			setupExpectations: func(m *MockShellWriter, repoURI, buildDir, templateDir string) {
				m.EXPECT().IfGitVersionIsAtLeast("2.49").Once()
				m.EXPECT().Noticef("Cloning repository for %s...", "feature").Once()

				m.EXPECT().Command("git", "-c", userAgent, "clone", "--no-checkout", repoURI, buildDir, "--template", templateDir, "--branch", "feature").Once()
				m.EXPECT().Cd("build/dir").Once()

				m.EXPECT().Else().Once()
				withoutNative(m, repoURI, buildDir, templateDir)
				m.EXPECT().EndIf().Once()
			},
		},
		{
			name:        "clone strategy with native and ref",
			buildDir:    "build/dir",
			gitStrategy: "clone",
			nativeClone: true,
			ref:         "refs/some/thing",
			setupExpectations: func(m *MockShellWriter, repoURI, buildDir, templateDir string) {
				m.EXPECT().IfGitVersionIsAtLeast("2.49").Once()
				m.EXPECT().Noticef("Cloning repository for %s...", "refs/some/thing").Once()

				m.EXPECT().Command("git", "-c", userAgent, "clone", "--no-checkout", repoURI, buildDir, "--template", templateDir, "--revision", "refs/some/thing").Once()
				m.EXPECT().Cd("build/dir").Once()

				m.EXPECT().Else().Once()
				withoutNative(m, repoURI, buildDir, templateDir)
				m.EXPECT().EndIf().Once()
			},
		},
		{
			name:           "clone strategy with native and ref and extra clone args",
			buildDir:       "build/dir",
			gitStrategy:    "clone",
			cloneExtraArgs: "--reference-if-available /tmp/test",
			nativeClone:    true,
			ref:            "refs/some/thing",
			setupExpectations: func(m *MockShellWriter, repoURI, buildDir, templateDir string) {
				m.EXPECT().IfGitVersionIsAtLeast("2.49").Once()
				m.EXPECT().Noticef("Cloning repository for %s...", "refs/some/thing").Once()

				m.EXPECT().Command("git", "-c", userAgent, "clone", "--no-checkout", repoURI, buildDir, "--template", templateDir, "--revision", "refs/some/thing", "--reference-if-available", "/tmp/test").Once()
				m.EXPECT().Cd("build/dir").Once()

				m.EXPECT().Else().Once()
				withoutNative(m, repoURI, buildDir, templateDir)
				m.EXPECT().EndIf().Once()
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, jobTokenFromEnv := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s:%t", featureflags.GitURLsWithoutTokens, jobTokenFromEnv), func(t *testing.T) {
					build := &common.Build{
						Runner: &common.RunnerConfig{
							RunnerSettings: common.RunnerSettings{
								FeatureFlags: map[string]bool{
									featureflags.UseGitNativeClone:    tc.nativeClone,
									featureflags.GitURLsWithoutTokens: jobTokenFromEnv,
								},
							},
						},
						Job: spec.Job{
							GitInfo: spec.GitInfo{
								Depth:   tc.depth,
								Ref:     tc.ref,
								RepoURL: repoURI,
							},
							Variables: spec.Variables{
								{Key: "GIT_STRATEGY", Value: tc.gitStrategy},
								{Key: "GIT_CLONE_EXTRA_FLAGS", Value: tc.cloneExtraArgs},
							},
							JobRequestCorrelationID: "foobar",
							Token:                   "pass",
						},
						BuildDir: tc.buildDir,
					}

					info := common.ShellScriptInfo{
						RunnerCommand: "gitlab-runner-helper",
						Build:         build,
					}

					mockShellWriter := NewMockShellWriter(t)

					// common expectations across all test cases
					mockShellWriter.EXPECT().RmDir("build/dir").Once()

					expectFileCleanup(mockShellWriter, "build/dir/.git", false)
					expectGitConfigCleanup(mockShellWriter, "build/dir", false)

					templateDir, _ := expectSetupTemplate(mockShellWriter,
						tc.buildDir,
						build.IsFeatureFlagOn(featureflags.GitURLsWithoutTokens),
						repoHostURI,
						expectedInsteadOfs(jobTokenFromEnv)...,
					)

					// additional specific expectations per test case
					tc.setupExpectations(mockShellWriter, cleanedRepoURI, tc.buildDir, templateDir)

					shell := AbstractShell{}

					assert.NoError(t, shell.handleGetSourcesStrategy(mockShellWriter, info))
				})
			}
		})
	}
}

func TestAbstractShell_writeGetSourcesScript(t *testing.T) {
	t.Parallel()
	const (
		bash       = "bash"
		pwsh       = "pwsh"
		powershell = "powershell"
	)

	for _, shell := range []string{bash, pwsh, powershell} {
		for _, useJobTokenFromEnv := range []bool{true, false} {
			testCases := []struct {
				name     string
				strategy common.GitStrategy
				setup    func(t *testing.T) ShellWriter
			}{
				{
					name:     "strategy none",
					strategy: common.GitNone,
					setup: func(t *testing.T) ShellWriter {
						msw := NewMockShellWriter(t)
						msw.EXPECT().Variable(mock.Anything)
						msw.EXPECT().TmpFile("gitlab_runner_env").Return("path/to/env/file").Once()
						msw.EXPECT().SourceEnv("path/to/env/file").Once()
						if useJobTokenFromEnv {
							extConfig := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
							seedConfig := path.Join("git-temp-dir", "some-glr.gconf")
							expectExportGitConfigGlobal(msw, seedConfig)
							msw.EXPECT().TmpFile(externalGitConfigFile).Return(extConfig).Once()
							expectSetupGlobalGitConfigSeed(msw, seedConfig, extConfig)
							expectSetupCredHelperOnly(msw, extConfig, "https://repo-url")
						}
						msw.EXPECT().Noticef("Skipping Git repository setup").Once()
						msw.EXPECT().MkDir("build-dir").Once()
						msw.EXPECT().Noticef("Skipping Git checkout").Once()
						msw.EXPECT().Noticef("Skipping Git submodules setup").Once()
						if shell == bash {
							msw.EXPECT().IfFile("/.gitlab-build-uid-gid").Once()
							msw.EXPECT().IfCmdWithOutputArgExpand("test", "$(id -u)", "=", "0").Once()
							msw.EXPECT().EndIf().Twice()
						}
						expectClearGitCredentials(msw, "https://repo-url")
						return msw
					},
				},
				{
					name:     "strategy empty",
					strategy: common.GitEmpty,
					setup: func(t *testing.T) ShellWriter {
						msw := NewMockShellWriter(t)
						msw.EXPECT().Variable(mock.Anything)
						msw.EXPECT().TmpFile("gitlab_runner_env").Return("path/to/env/file").Once()
						msw.EXPECT().SourceEnv("path/to/env/file").Once()
						if useJobTokenFromEnv {
							extConfig := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
							seedConfig := path.Join("git-temp-dir", "some-glr.gconf")
							expectExportGitConfigGlobal(msw, seedConfig)
							msw.EXPECT().TmpFile(externalGitConfigFile).Return(extConfig).Once()
							expectSetupGlobalGitConfigSeed(msw, seedConfig, extConfig)
							expectSetupCredHelperOnly(msw, extConfig, "https://repo-url")
						}
						msw.EXPECT().Noticef("Skipping Git repository setup and creating an empty build directory").Once()
						msw.EXPECT().RmDir("build-dir").Once()
						msw.EXPECT().MkDir("build-dir").Once()
						msw.EXPECT().Noticef("Skipping Git checkout").Once()
						msw.EXPECT().Noticef("Skipping Git submodules setup").Once()
						if shell == bash {
							msw.EXPECT().IfFile("/.gitlab-build-uid-gid").Once()
							msw.EXPECT().IfCmdWithOutputArgExpand("test", "$(id -u)", "=", "0").Once()
							msw.EXPECT().EndIf().Twice()
						}
						expectClearGitCredentials(msw, "https://repo-url")
						return msw
					},
				},
				{
					name:     "strategy clone",
					strategy: common.GitClone,
					setup: func(t *testing.T) ShellWriter {
						msw := NewMockShellWriter(t)
						msw.EXPECT().Variable(mock.Anything)
						msw.EXPECT().TmpFile("gitlab_runner_env").Return("path/to/env/file").Once()
						msw.EXPECT().SourceEnv("path/to/env/file").Once()
						if useJobTokenFromEnv {
							extConfig := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
							seedConfig := path.Join("git-temp-dir", "some-glr.gconf")
							expectExportGitConfigGlobal(msw, seedConfig)
							msw.EXPECT().TmpFile(externalGitConfigFile).Return(extConfig).Once()
							expectSetupGlobalGitConfigSeed(msw, seedConfig, extConfig)
						}
						msw.EXPECT().Noticef("$ %s", "config pre_get_sources").Once()
						msw.EXPECT().Line("config pre_get_sources").Once()
						msw.EXPECT().Noticef("$ %s", "job payload").Once()
						msw.EXPECT().Line("job payload").Once()
						msw.EXPECT().Noticef("$ %s", "pre_get_sources").Once()
						msw.EXPECT().Line("pre_get_sources").Once()
						msw.EXPECT().CheckForErrors()
						msw.EXPECT().Noticef("Fetching changes...").Once()
						msw.EXPECT().RmDir("build-dir").Once()

						templateDir, templateSetupCommands := expectSetupTemplate(msw, "build-dir", useJobTokenFromEnv, "https://repo-url")
						expectFileCleanup(msw, "build-dir/.git", false)
						gitCleanupCommands := expectGitConfigCleanup(msw, "build-dir", false)
						// Ensure, cleanup happens before template dir setup
						mock.InOrder(slices.Concat(gitCleanupCommands, templateSetupCommands)...)

						expectGitHeadRemoval(msw, "build-dir")
						msw.EXPECT().Command("git", "init", "build-dir", "--template", templateDir).Once()
						msw.EXPECT().Cd("build-dir").Once()

						msw.EXPECT().IfCmd("git", "remote", "add", "origin", "https://repo-url/some/repo").Once()
						msw.EXPECT().Noticef("Created fresh repository.").Once()
						msw.EXPECT().Else().Once()
						msw.EXPECT().Command("git", "remote", "set-url", "origin", "https://repo-url/some/repo").Once()
						// For existing repositories, include external git config
						extConfigFile := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
						expectSetupExistingRepoConfig(msw, extConfigFile)
						msw.EXPECT().EndIf().Once()

						msw.EXPECT().IfFile(".git/shallow").Once()
						msw.EXPECT().Command("git", "-c", mock.Anything, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet", "--unshallow").Once()
						msw.EXPECT().Else().Once()
						msw.EXPECT().Command("git", "-c", mock.Anything, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet").Once()
						msw.EXPECT().EndIf().Once()

						msw.EXPECT().Noticef("Skipping Git checkout").Once()
						msw.EXPECT().Noticef("Skipping Git submodules setup").Once()

						msw.EXPECT().Noticef("$ %s", "job payload").Once()
						msw.EXPECT().Line("job payload").Once()
						msw.EXPECT().Noticef("$ %s", "post_get_sources").Once()
						msw.EXPECT().Line("post_get_sources").Once()
						msw.EXPECT().Noticef("$ %s", "config post_get_sources").Once()
						msw.EXPECT().Line("config post_get_sources").Once()

						if shell == bash {
							msw.EXPECT().IfFile("/.gitlab-build-uid-gid").Once()
							msw.EXPECT().IfCmdWithOutputArgExpand("test", "$(id -u)", "=", "0").Once()
							msw.EXPECT().EndIf().Twice()
						}
						expectClearGitCredentials(msw, "https://repo-url")
						return msw
					},
				},
				{
					name:     "strategy fetch",
					strategy: common.GitFetch,
					setup: func(t *testing.T) ShellWriter {
						msw := NewMockShellWriter(t)
						msw.EXPECT().Variable(mock.Anything)
						msw.EXPECT().TmpFile("gitlab_runner_env").Return("path/to/env/file").Once()
						msw.EXPECT().SourceEnv("path/to/env/file").Once()
						if useJobTokenFromEnv {
							extConfig := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
							seedConfig := path.Join("git-temp-dir", "some-glr.gconf")
							expectExportGitConfigGlobal(msw, seedConfig)
							msw.EXPECT().TmpFile(externalGitConfigFile).Return(extConfig).Once()
							expectSetupGlobalGitConfigSeed(msw, seedConfig, extConfig)
						}
						msw.EXPECT().Noticef("$ %s", "config pre_get_sources").Once()
						msw.EXPECT().Line("config pre_get_sources").Once()
						msw.EXPECT().Noticef("$ %s", "job payload").Once()
						msw.EXPECT().Line("job payload").Once()
						msw.EXPECT().Noticef("$ %s", "pre_get_sources").Once()
						msw.EXPECT().Line("pre_get_sources").Once()
						msw.EXPECT().CheckForErrors()
						msw.EXPECT().Noticef("Fetching changes...").Once()

						templateDir, templateSetupCommands := expectSetupTemplate(msw, "build-dir", useJobTokenFromEnv, "https://repo-url")
						expectFileCleanup(msw, "build-dir/.git", false)
						gitCleanupCommands := expectGitConfigCleanup(msw, "build-dir", false)
						// Ensure, cleanup happens before template dir setup
						mock.InOrder(slices.Concat(gitCleanupCommands, templateSetupCommands)...)

						expectGitHeadRemoval(msw, "build-dir")
						msw.EXPECT().Command("git", "init", "build-dir", "--template", templateDir).Once()
						msw.EXPECT().Cd("build-dir").Once()
						msw.EXPECT().IfCmd("git", "remote", "add", "origin", "https://repo-url/some/repo").Once()
						msw.EXPECT().Noticef("Created fresh repository.").Once()
						msw.EXPECT().Else().Once()
						msw.EXPECT().Command("git", "remote", "set-url", "origin", "https://repo-url/some/repo").Once()
						// For existing repositories, include external git config
						extConfigFile := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
						expectSetupExistingRepoConfig(msw, extConfigFile)
						msw.EXPECT().EndIf().Once()
						msw.EXPECT().IfFile(".git/shallow").Once()
						msw.EXPECT().Command("git", "-c", mock.Anything, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet", "--unshallow").Once()
						msw.EXPECT().Else().Once()
						msw.EXPECT().Command("git", "-c", mock.Anything, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet").Once()
						msw.EXPECT().EndIf().Once()
						msw.EXPECT().Noticef("Skipping Git checkout").Once()
						msw.EXPECT().Noticef("Skipping Git submodules setup").Once()

						msw.EXPECT().Noticef("$ %s", "job payload").Once()
						msw.EXPECT().Line("job payload").Once()
						msw.EXPECT().Noticef("$ %s", "post_get_sources").Once()
						msw.EXPECT().Line("post_get_sources").Once()

						msw.EXPECT().Noticef("$ %s", "config post_get_sources").Once()
						msw.EXPECT().Line("config post_get_sources").Once()
						if shell == bash {
							msw.EXPECT().IfFile("/.gitlab-build-uid-gid").Once()
							msw.EXPECT().IfCmdWithOutputArgExpand("test", "$(id -u)", "=", "0").Once()
							msw.EXPECT().EndIf().Twice()
						}
						expectClearGitCredentials(msw, "https://repo-url")
						return msw
					},
				},
			}

			for _, tc := range testCases {
				t.Run(tc.name+" with shell "+shell+" use job token from env "+fmt.Sprintf("%t", useJobTokenFromEnv), func(t *testing.T) {
					// Arrange
					info := common.ShellScriptInfo{
						Shell: shell,
						Build: &common.Build{
							Job: spec.Job{
								Token: "some-token",
								Variables: spec.Variables{
									{Key: "GIT_STRATEGY", Value: string(tc.strategy)},
									{Key: "GIT_CHECKOUT", Value: "false"},
								},
								GitInfo: spec.GitInfo{
									RepoURL: "https://repo-url/some/repo",
								},
								Hooks: spec.Hooks{
									{
										Name:   spec.HookPreGetSourcesScript,
										Script: spec.StepScript{"job payload", "pre_get_sources"},
									},
									{
										Name:   spec.HookPostGetSourcesScript,
										Script: spec.StepScript{"job payload", "post_get_sources"},
									},
								},
								JobRequestCorrelationID: "foobar",
							},
							Runner: &common.RunnerConfig{
								RunnerSettings: common.RunnerSettings{
									FeatureFlags: map[string]bool{
										featureflags.GitURLsWithoutTokens: useJobTokenFromEnv,
									},
								},
							},
							BuildDir: "build-dir",
						},
						PreGetSourcesScript:  "config pre_get_sources",
						PostGetSourcesScript: "config post_get_sources",
					}
					msw := tc.setup(t)
					shell := new(AbstractShell)

					// Act
					err := shell.writeGetSourcesScript(t.Context(), msw, info)
					assert.NoError(t, err)

					// Assert: assertion on shell wrtier performed in the setup of each test case.
				})
			}
		}
	}
}

func TestAbstractShell_writeCleanupBuildDirectoryScript(t *testing.T) {
	testCases := []struct {
		name                 string
		buildDir             string
		gitStrategy          string
		gitCleanFlags        string
		gitSubmoduleStrategy string
		setupExpectations    func(*MockShellWriter)
	}{
		{
			name:        "cloned repository",
			buildDir:    "build/dir",
			gitStrategy: "clone",
			setupExpectations: func(m *MockShellWriter) {
				m.On("RmDir", "build/dir")
			},
		},
		{
			name:        "empty git strategy",
			buildDir:    "build/dir",
			gitStrategy: "empty",
			setupExpectations: func(m *MockShellWriter) {
				m.On("RmDir", "build/dir")
			},
		},
		{
			name:        "no git strategy",
			buildDir:    "build/dir",
			gitStrategy: "none",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Noticef", "Skipping build directory cleanup step")
			},
		},
		{
			name:        "git fetch strategy",
			buildDir:    "some/dir/to/the/repo",
			gitStrategy: "fetch",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Cd", "some/dir/to/the/repo")
				m.On("Command", "git", "clean", "-ffdx")
				m.On("Command", "git", "reset", "--hard")
			},
		},
		{
			name:          "git fetch with git clean flags",
			buildDir:      "/build/dir/for/project",
			gitStrategy:   "fetch",
			gitCleanFlags: "-x -d -f",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Cd", "/build/dir/for/project")
				m.On("Command", "git", "clean", "-x", "-d", "-f")
				m.On("Command", "git", "reset", "--hard")
			},
		},
		{
			name:                 "git fetch with recursive submodule strategy",
			buildDir:             "/dir/for/project",
			gitStrategy:          "fetch",
			gitCleanFlags:        "-n -q",
			gitSubmoduleStrategy: "recursive",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Cd", "/dir/for/project")
				m.On("Command", "git", "clean", "-n", "-q")
				m.On("Command", "git", "reset", "--hard")
				m.On("Command", "git", "submodule", "foreach", "--recursive", "git", "clean", "-n", "-q")
				m.On("Command", "git", "submodule", "foreach", "--recursive", "git", "reset", "--hard")
			},
		},
		{
			name:                 "git fetch with normal submodule strategy",
			buildDir:             "/dir/for/project",
			gitStrategy:          "fetch",
			gitCleanFlags:        "-x",
			gitSubmoduleStrategy: "normal",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Cd", "/dir/for/project")
				m.On("Command", "git", "clean", "-x")
				m.On("Command", "git", "reset", "--hard")
				m.On("Command", "git", "submodule", "foreach", "git", "clean", "-x")
				m.On("Command", "git", "submodule", "foreach", "git", "reset", "--hard")
			},
		},
		{
			name:        "invalid git strategy",
			buildDir:    "/dir/for/project",
			gitStrategy: "use-svn",
			setupExpectations: func(m *MockShellWriter) {
				m.On("RmDir", "/dir/for/project")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			info := common.ShellScriptInfo{
				Build: &common.Build{
					Job: spec.Job{
						Variables: spec.Variables{
							spec.Variable{
								Key:   "GIT_STRATEGY",
								Value: tc.gitStrategy,
							},
							spec.Variable{
								Key:   "GIT_CLEAN_FLAGS",
								Value: tc.gitCleanFlags,
							},
							spec.Variable{
								Key:   "GIT_SUBMODULE_STRATEGY",
								Value: tc.gitSubmoduleStrategy,
							},
						},
					},
					BuildDir: tc.buildDir,
				},
			}
			mockShellWriter := NewMockShellWriter(t)
			tc.setupExpectations(mockShellWriter)
			shell := AbstractShell{}

			assert.NoError(t, shell.writeCleanupBuildDirectoryScript(mockShellWriter, info))
		})
	}
}

func TestAbstractShell_writeClearWorktreeScript(t *testing.T) {
	info := common.ShellScriptInfo{
		Build: &common.Build{
			BuildDir: "build/dir",
			Job: spec.Job{
				GitInfo: spec.GitInfo{
					RepoURL: "https://repo-url/some/repo",
				},
			},
		},
	}

	mockShellWriter := NewMockShellWriter(t)
	mockShellWriter.On("Noticef", "Deleting tracked and untracked files...").Once()
	mockShellWriter.On("IfDirectory", "build/dir").Return(true).Once()
	mockShellWriter.On("Cd", "build/dir").Once()
	mockShellWriter.On("Command", "git", "rm", "-rf", "--ignore-unmatch", "--quiet", ".").Once()
	mockShellWriter.On("Command", "git", "clean", "-ffdx", "-q").Once()
	mockShellWriter.On("EndIf").Once()

	shell := AbstractShell{}
	assert.NoError(t, shell.writeClearWorktreeScript(t.Context(), mockShellWriter, info))
}

func TestGitCleanFlags(t *testing.T) {
	tests := map[string]struct {
		value string

		expectedGitClean      bool
		expectedGitCleanFlags []any
	}{
		"empty clean flags": {
			value:                 "",
			expectedGitClean:      true,
			expectedGitCleanFlags: []any{"-ffdx"},
		},
		"use custom flags": {
			value:                 "custom-flags",
			expectedGitClean:      true,
			expectedGitCleanFlags: []any{"custom-flags"},
		},
		"use custom flags with multiple arguments": {
			value:                 "-ffdx -e cache/",
			expectedGitClean:      true,
			expectedGitCleanFlags: []any{"-ffdx", "-e", "cache/"},
		},
		"disabled": {
			value:            "none",
			expectedGitClean: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			const dummySha = "01234567abcdef"
			const dummyRef = "main"

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, Ref: dummyRef},
					Variables: spec.Variables{
						{Key: "GIT_CLEAN_FLAGS", Value: test.value},
					},
				},
			}

			mockWriter := NewMockShellWriter(t)
			mockWriter.On("Noticef", "Checking out %s as detached HEAD (ref is %s)...", dummySha[0:8], dummyRef).Once()
			mockWriter.On("Command", "git", "-c", "submodule.recurse=false", "checkout", "-f", "-q", dummySha).Once()

			if test.expectedGitClean {
				command := []any{"git", "clean"}
				command = append(command, test.expectedGitCleanFlags...)
				mockWriter.On("Command", command...).Once()
			}

			shell.writeCheckoutCmd(mockWriter, build)
		})
	}
}

func TestGitProactiveAuthCheckout(t *testing.T) {
	const (
		dummySha     = "01234567abcdef"
		dummyRef     = "main"
		dummyRepoUrl = "https://gitlab.com/my/repo.git"
	)

	tests := map[string]struct {
		proactiveAuthEnabled bool
		expectProactiveAuth  bool
	}{
		"proactive auth enabled on checkout": {
			proactiveAuthEnabled: true,
			expectProactiveAuth:  true,
		},
		"proactive auth disabled on checkout": {
			proactiveAuthEnabled: false,
			expectProactiveAuth:  false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: map[string]bool{
							featureflags.UseGitProactiveAuth: test.proactiveAuthEnabled,
						},
					},
				},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, Ref: dummyRef, RepoURL: dummyRepoUrl},
				},
			}

			mockWriter := NewMockShellWriter(t)
			mockWriter.On("Noticef", "Checking out %s as detached HEAD (ref is %s)...", dummySha[0:8], dummyRef).Once()

			if test.expectProactiveAuth {
				mockWriter.On("Command", "git", "-c", "submodule.recurse=false", "-c", "http.https://gitlab.com.proactiveAuth=basic", "checkout", "-f", "-q", dummySha).Once()
			} else {
				mockWriter.On("Command", "git", "-c", "submodule.recurse=false", "checkout", "-f", "-q", dummySha).Once()
			}
			// writeCheckoutCmd also issues the default `git clean -ffdx`
			// when GIT_CLEAN_FLAGS is unset.
			mockWriter.On("Command", "git", "clean", "-ffdx").Once()

			shell.writeCheckoutCmd(mockWriter, build)
		})
	}
}

func TestProactiveAuthArgs(t *testing.T) {
	const dummySha = "01234567abcdef"

	tests := map[string]struct {
		proactiveAuthEnabled bool
		repoURL              string
		expected             []string
		// warningArgs is the expected argument list passed to Warningf.
		// nil means no warning expected. The first element matches the
		// format string; the rest match the variadic arguments. Use
		// mock.Anything to match any value at that position.
		warningArgs []any
	}{
		"disabled returns nil": {
			proactiveAuthEnabled: false,
			repoURL:              "https://gitlab.com/my/repo.git",
			expected:             nil,
		},
		"enabled with valid URL returns scoped config": {
			proactiveAuthEnabled: true,
			repoURL:              "https://gitlab.com/my/repo.git",
			expected:             []string{"-c", "http.https://gitlab.com.proactiveAuth=basic"},
		},
		"enabled with URL including port returns scoped config": {
			proactiveAuthEnabled: true,
			repoURL:              "https://gitlab.example.com:8443/my/repo.git",
			expected:             []string{"-c", "http.https://gitlab.example.com:8443.proactiveAuth=basic"},
		},
		"enabled with invalid URL falls back to unscoped config and warns": {
			proactiveAuthEnabled: true,
			repoURL:              "https://gitlab.com/%ZZ",
			expected:             []string{"-c", "http.proactiveAuth=basic"},
			warningArgs: []any{
				"proactive auth: can't get repository host, using unscoped config. %v",
				mock.Anything,
			},
		},
		"enabled with empty URL falls back to unscoped config and warns": {
			proactiveAuthEnabled: true,
			repoURL:              "",
			expected:             []string{"-c", "http.proactiveAuth=basic"},
			warningArgs: []any{
				"proactive auth: repository host is empty, using unscoped config",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: map[string]bool{
							featureflags.UseGitProactiveAuth: test.proactiveAuthEnabled,
						},
					},
				},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, RepoURL: test.repoURL},
				},
			}

			mockWriter := NewMockShellWriter(t)
			if test.warningArgs != nil {
				mockWriter.On("Warningf", test.warningArgs...).Once()
			}

			args := shell.proactiveAuthArgs(mockWriter, build)
			assert.Equal(t, test.expected, args)
		})
	}
}

func TestGitCloneFlags(t *testing.T) {
	const (
		dummySha        = "01234567abcdef"
		dummyRef        = "main"
		dummyProjectDir = "./"
		dummyRepoUrl    = "https://gitlab.com/my/repo.git"
		templateDir     = "/some/template/dir"
	)

	tests := map[string]struct {
		value                 string
		depth                 int
		expectedGitCloneFlags []any
	}{
		"empty clone flags": {
			value:                 "",
			depth:                 0,
			expectedGitCloneFlags: []any{},
		},
		"use custom flags": {
			value:                 "custom-flags",
			depth:                 1,
			expectedGitCloneFlags: []any{"custom-flags"},
		},
		"use custom flags with multiple arguments": {
			value:                 "--no-tags --filter=blob:none",
			depth:                 2,
			expectedGitCloneFlags: []any{"--no-tags", "--filter=blob:none"},
		},
		"disabled": {
			value: "none",
			depth: 0,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, Ref: dummyRef, Depth: test.depth, RepoURL: dummyRepoUrl},
					Variables: spec.Variables{
						{Key: "GIT_CLONE_EXTRA_FLAGS", Value: test.value},
					},
				},
				BuildDir: dummyProjectDir,
			}
			build.SafeDirectoryCheckout = true

			mockWriter := NewMockShellWriter(t)
			shellScriptInfo := common.ShellScriptInfo{
				Build: build,
			}

			if test.depth == 0 {
				mockWriter.EXPECT().Noticef("Cloning repository for %s...", dummySha).Once()
			} else {
				mockWriter.EXPECT().Noticef("Cloning repository for %s with git depth set to %d...", dummySha, test.depth).Once()
			}

			v := common.AppVersion
			userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)
			command := []any{"-c", userAgent, "clone", "--no-checkout", dummyRepoUrl, dummyProjectDir, "--template", templateDir}
			fetch := []any{"-c", userAgent, "fetch", "origin", "--no-recurse-submodules"}

			if test.depth > 0 {
				command = append(command, "--depth", strconv.Itoa(test.depth))
				fetch = append(fetch, "--depth", strconv.Itoa(test.depth))
			}

			command = append(command, "--revision", dummySha)
			command = append(command, test.expectedGitCloneFlags...)
			fetch = append(fetch, "--prune", "--quiet")

			mockWriter.EXPECT().Cd(mock.Anything).Once()
			mockWriter.EXPECT().Command("git", command...).Once()
			mockWriter.EXPECT().Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*").Once()
			mockWriter.EXPECT().Command("git", fetch...).Once()

			shell.writeCloneRevisionCmd(mockWriter, shellScriptInfo, templateDir, dummyRepoUrl)
		})
	}
}

func TestGitProactiveAuth(t *testing.T) {
	const (
		dummySha        = "01234567abcdef"
		dummyRef        = "main"
		dummyProjectDir = "./"
		dummyRepoUrl    = "https://gitlab.com/my/repo.git"
		templateDir     = "/some/template/dir"
	)

	tests := map[string]struct {
		proactiveAuthEnabled bool
		expectProactiveAuth  bool
	}{
		"proactive auth enabled": {
			proactiveAuthEnabled: true,
			expectProactiveAuth:  true,
		},
		"proactive auth disabled": {
			proactiveAuthEnabled: false,
			expectProactiveAuth:  false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: map[string]bool{
							featureflags.UseGitProactiveAuth: test.proactiveAuthEnabled,
						},
					},
				},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, Ref: dummyRef, Depth: 0, RepoURL: dummyRepoUrl},
				},
				BuildDir: dummyProjectDir,
			}
			build.SafeDirectoryCheckout = true

			mockWriter := NewMockShellWriter(t)
			shellScriptInfo := common.ShellScriptInfo{
				Build: build,
			}

			mockWriter.EXPECT().Noticef("Cloning repository for %s...", dummySha).Once()

			v := common.AppVersion
			userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)

			config := []any{"-c", userAgent}
			if test.expectProactiveAuth {
				config = append(config, "-c", "http.https://gitlab.com.proactiveAuth=basic")
			}
			command := append(append([]any{}, config...), "clone", "--no-checkout", dummyRepoUrl, dummyProjectDir, "--template", templateDir, "--revision", dummySha)
			fetch := append(append([]any{}, config...), "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet")

			mockWriter.EXPECT().Cd(mock.Anything).Once()
			mockWriter.EXPECT().Command("git", command...).Once()
			mockWriter.EXPECT().Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*").Once()
			mockWriter.EXPECT().Command("git", fetch...).Once()

			shell.writeCloneRevisionCmd(mockWriter, shellScriptInfo, templateDir, dummyRepoUrl)
		})
	}
}

func TestGitFetchFlags(t *testing.T) {
	const (
		dummySha        = "01234567abcdef"
		dummyRef        = "main"
		dummyProjectDir = "./"
	)

	tests := map[string]struct {
		value        string
		depth        int
		objectFormat string

		expectedGitFetchFlags []any
	}{
		"empty fetch flags": {
			value:                 "",
			expectedGitFetchFlags: []any{"--prune", "--quiet"},
		},
		"use custom flags": {
			value:                 "--prune",
			expectedGitFetchFlags: []any{"--prune"},
		},
		"depth non zero": {
			depth:                 1,
			value:                 "--quiet",
			expectedGitFetchFlags: []any{"--depth", "1", "--quiet"},
		},
		"object format SHA256": {
			value:                 "",
			objectFormat:          "sha256",
			expectedGitFetchFlags: []any{"--prune", "--quiet"},
		},
		"disabled": {
			value: "none",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: dummySha, Ref: dummyRef, Depth: test.depth, RepoObjectFormat: test.objectFormat},
					Variables: spec.Variables{
						{Key: "GIT_FETCH_EXTRA_FLAGS", Value: test.value},
					},
				},
				BuildDir: dummyProjectDir,
			}
			build.SafeDirectoryCheckout = true

			mockWriter := NewMockShellWriter(t)
			shellScriptInfo := common.ShellScriptInfo{
				Build: build,
			}

			if test.depth == 0 {
				mockWriter.EXPECT().Noticef("Fetching changes...").Once()
			} else {
				mockWriter.EXPECT().Noticef("Fetching changes with git depth set to %d...", test.depth).Once()
			}

			var expectedObjectFormat = "sha1"
			if test.objectFormat != "" {
				expectedObjectFormat = test.objectFormat
			}

			templateDir := "/some/template/dir"
			expectGitHeadRemoval(mockWriter, dummyProjectDir)
			if expectedObjectFormat != "sha1" {
				mockWriter.EXPECT().Command("git", "init", dummyProjectDir, "--template", templateDir, "--object-format", expectedObjectFormat).Once()
			} else {
				mockWriter.EXPECT().Command("git", "init", dummyProjectDir, "--template", templateDir).Once()
			}

			mockWriter.EXPECT().Cd(mock.Anything).Once()
			mockWriter.EXPECT().IfCmd("git", "remote", "add", "origin", mock.Anything).Once()
			mockWriter.EXPECT().Noticef("Created fresh repository.").Once()
			mockWriter.EXPECT().Else().Once()
			mockWriter.EXPECT().Command("git", "remote", "set-url", "origin", mock.Anything).Once()
			// For existing repositories, include external git config
			mockWriter.EXPECT().Join(gitDir, "config").Return(mock.Anything).Once()
			mockWriter.EXPECT().EnvVariableKey(envVarExternalGitConfigFile).Return(mock.Anything).Once()
			mockWriter.EXPECT().CommandArgExpand("git", "config", "--file", mock.Anything, "--replace-all", "include.path", mock.Anything, mock.Anything).Once()
			mockWriter.EXPECT().EndIf().Once()

			v := common.AppVersion
			userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)
			command := []any{"-c", userAgent, "fetch", "origin", "--no-recurse-submodules"}
			command = append(command, test.expectedGitFetchFlags...)

			if test.depth == 0 {
				unshallowArgs := append(command, "--unshallow") //nolint:gocritic
				mockWriter.EXPECT().IfFile(".git/shallow").Once()
				mockWriter.EXPECT().Command("git", unshallowArgs...).Once()
				mockWriter.EXPECT().Else().Once()
				mockWriter.EXPECT().Command("git", command...).Once()
				mockWriter.EXPECT().EndIf().Once()
			} else {
				mockWriter.EXPECT().Command("git", command...).Once()
			}

			shell.writeRefspecFetchCmd(mockWriter, shellScriptInfo, templateDir, "")
		})
	}
}

func expectGitConfigCleanup(sw *MockShellWriter, buildDir string, withSubmodules bool) []*mock.Call {
	calls := []*mock.Call{
		sw.EXPECT().TmpFile("git-template").Return("someGitTemplateDir").Once(),
		sw.EXPECT().Join(buildDir, ".git").Return("someGitDir").Once(),

		sw.EXPECT().Join("someGitTemplateDir", "config").Return("someGitTemplateDir/config").Once(),
		sw.EXPECT().RmFile("someGitTemplateDir/config").Once(),
		sw.EXPECT().Join("someGitTemplateDir", "hooks").Return("someGitTemplateDir/hooks").Once(),
		sw.EXPECT().RmDir("someGitTemplateDir/hooks").Once(),
		sw.EXPECT().Join("someGitDir", "config").Return("someGitDir/config").Once(),
		sw.EXPECT().RmFile("someGitDir/config").Once(),
		sw.EXPECT().Join("someGitDir", "hooks").Return("someGitDir/hooks").Once(),
		sw.EXPECT().RmDir("someGitDir/hooks").Once(),
	}

	if withSubmodules {
		calls = append(calls,
			sw.EXPECT().Join(buildDir, ".git", "modules").Return("someModulesDir").Once(),
			sw.EXPECT().RmFilesRecursive("someModulesDir", "config").Once(),
			sw.EXPECT().RmDirsRecursive("someModulesDir", "hooks").Once(),
		)
	}

	mock.InOrder(calls...)

	return calls
}

func expectGitHeadRemoval(sw *MockShellWriter, buildDir string) []*mock.Call {
	return []*mock.Call{
		sw.EXPECT().Join(buildDir, ".git", "HEAD").Return("someGitDir/HEAD").Once(),
		sw.EXPECT().RmFile("someGitDir/HEAD").Once(),
	}
}

func expectProbedGitConfigCopy(sw *MockShellWriter, foreachArgs []any) {
	for _, kv := range [][2]string{
		{"core.filemode", "false"},
		{"core.ignorecase", "true"},
		{"core.symlinks", "false"},
		{"core.precomposeunicode", "true"},
	} {
		mock.InOrder(
			sw.EXPECT().IfCmd("git", "config", "--local", "--get", kv[0], "^"+kv[1]+"$").Once(),
			sw.EXPECT().Command("git", slices.Concat(foreachArgs, []any{"git", "config", kv[0], kv[1]})...).Once(),
			sw.EXPECT().EndIf().Once(),
		)
	}
}

func TestAbstractShell_writeLFSPullCmd(t *testing.T) {
	tests := map[string]struct {
		lfsPullFlags         string
		expectedLFSPullFlags []any
	}{
		"default": {},
		"with lfs pull flags": {
			lfsPullFlags:         "--include=*.bin --exclude=large/**",
			expectedLFSPullFlags: []any{"--include=*.bin", "--exclude=large/**"},
		},
		"lfs pull flags disabled": {
			lfsPullFlags: "none",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}
			mockWriter := NewMockShellWriter(t)

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					Variables: spec.Variables{
						{Key: "GIT_LFS_PULL_FLAGS", Value: tc.lfsPullFlags},
					},
				},
			}

			mockWriter.EXPECT().IfCmd("git", "lfs", "version").Once()
			mockWriter.EXPECT().Command("git", append([]any{"lfs", "pull"}, tc.expectedLFSPullFlags...)...).Once()
			mockWriter.EXPECT().EmptyLine().Once()
			mockWriter.EXPECT().EndIf().Once()

			shell.writeLFSPullCmd(mockWriter, build)
		})
	}
}

func TestAbstractShell_writeSubmoduleUpdateCmd(t *testing.T) {
	const (
		exampleBaseURL  = "http://test.remote"
		exampleJobToken = "job-token"
		insteadOf       = "url.http://gitlab-ci-token:job-token@test.remote.insteadOf=http://test.remote"
	)

	tests := map[string]struct {
		Recursive               bool
		Depth                   int
		GitCleanFlags           string
		GitSubmoduleUpdateFlags string
		GitLFSPullFlags         string
		CleanGitConfig          *bool
		ExpectedNoticeArgs      []any
		ExpectedGitUpdateFlags  []any
		ExpectedGitForEachFlags []any
		ExpectedGitCleanFlags   []string
		ExpectedGitLFSPullFlags []any
	}{
		"no recursion, no depth limit": {
			Recursive:             false,
			Depth:                 0,
			ExpectedNoticeArgs:    []any{"Updating/initializing submodules..."},
			ExpectedGitCleanFlags: []string{"-ffdx"},
		},
		"no recursion, depth limit 10": {
			Recursive:               false,
			Depth:                   10,
			ExpectedNoticeArgs:      []any{"Updating/initializing submodules with git depth set to %d...", 10},
			ExpectedGitUpdateFlags:  []any{"--depth", "10"},
			ExpectedGitForEachFlags: []any{},
			ExpectedGitCleanFlags:   []string{"-ffdx"},
		},
		"with recursion, no depth limit": {
			Recursive:               true,
			Depth:                   0,
			ExpectedNoticeArgs:      []any{"Updating/initializing submodules recursively..."},
			ExpectedGitUpdateFlags:  []any{"--recursive"},
			ExpectedGitForEachFlags: []any{"--recursive"},
			ExpectedGitCleanFlags:   []string{"-ffdx"},
		},
		"with recursion, depth limit 1": {
			Recursive:               true,
			Depth:                   1,
			ExpectedNoticeArgs:      []any{"Updating/initializing submodules recursively with git depth set to %d...", 1},
			ExpectedGitUpdateFlags:  []any{"--recursive", "--depth", "1"},
			ExpectedGitForEachFlags: []any{"--recursive"},
			ExpectedGitCleanFlags:   []string{"-ffdx"},
		},
		"with custom git clean flags": {
			Recursive:             false,
			Depth:                 0,
			ExpectedNoticeArgs:    []any{"Updating/initializing submodules..."},
			GitCleanFlags:         "custom-flags",
			ExpectedGitCleanFlags: []string{"custom-flags"},
		},
		"with recursion, no depth limit, and update flags": {
			Recursive:               true,
			Depth:                   0,
			GitSubmoduleUpdateFlags: " --remote  --progress  ",
			ExpectedNoticeArgs:      []any{"Updating/initializing submodules recursively..."},
			ExpectedGitUpdateFlags:  []any{"--recursive", "--remote", "--progress"},
			ExpectedGitForEachFlags: []any{"--recursive"},
			ExpectedGitCleanFlags:   []string{"-ffdx"},
		},
		"with git clean flags containing shell metacharacters": {
			Recursive:             false,
			Depth:                 0,
			ExpectedNoticeArgs:    []any{"Updating/initializing submodules..."},
			GitCleanFlags:         "-ffdx a;b c&&d $(e) `f` |g",
			ExpectedGitCleanFlags: []string{"-ffdx", "a;b", "c&&d", "$(e)", "`f`", "|g"},
		},
		"with lfs pull flags": {
			Recursive:               false,
			Depth:                   0,
			GitLFSPullFlags:         "--exclude=large/** --include=*.bin",
			ExpectedNoticeArgs:      []any{"Updating/initializing submodules..."},
			ExpectedGitCleanFlags:   []string{"-ffdx"},
			ExpectedGitLFSPullFlags: []any{"--exclude=large/**", "--include=*.bin"},
		},
		"with clean_git_config disabled": {
			Recursive:             false,
			Depth:                 0,
			CleanGitConfig:        &[]bool{false}[0],
			ExpectedNoticeArgs:    []any{"Updating/initializing submodules..."},
			ExpectedGitCleanFlags: []string{"-ffdx"},
		},
	}

	for _, useJobTokenFromEnv := range []bool{true, false} {
		name := fmt.Sprintf("%s:%t", featureflags.GitURLsWithoutTokens, useJobTokenFromEnv)
		t.Run(name, func(t *testing.T) {
			for tn, tc := range tests {
				t.Run(tn, func(t *testing.T) {
					shell := AbstractShell{}
					mockWriter := NewMockShellWriter(t)

					expectedGitForEachArgsFn := func() []any {
						return append(
							[]any{"submodule", "foreach"},
							tc.ExpectedGitForEachFlags...,
						)
					}
					expectedSubmoduleCleanArgsFn := func() []any {
						args := append(expectedGitForEachArgsFn(), "git", "clean")
						for _, f := range tc.ExpectedGitCleanFlags {
							args = append(args, f)
						}
						return args
					}
					expectSubmoduleCleanCommand := func() {
						mockWriter.EXPECT().Command("git", expectedSubmoduleCleanArgsFn()...).Once()
					}
					expectSubmoduleSyncCommand := func() *mock.Call {
						return mockWriter.EXPECT().Command("git", append([]any{"submodule", "sync"}, tc.ExpectedGitForEachFlags...)...).Once()
					}
					withExplicitSubmoduleCreds := func() []any {
						extConfPath := "some-ext.conf"
						mockWriter.EXPECT().EnvVariableKey("GLR_EXT_GIT_CONFIG_PATH").Return(extConfPath).Once()
						return []any{"-c", "include.path=" + extConfPath}
					}

					mockWriter.EXPECT().Noticef(tc.ExpectedNoticeArgs[0], tc.ExpectedNoticeArgs[1:]...).Once()
					mockWriter.EXPECT().Command("git", "submodule", "init").Once()
					expectSubmoduleSyncCommand()

					mock.InOrder(
						mockWriter.EXPECT().IfCmdWithOutput("git", expectedSubmoduleCleanArgsFn()...).Once(),
						// if branch ...
						mockWriter.EXPECT().Command("git", slices.Concat(expectedGitForEachArgsFn(), []any{"git", "reset", "--hard"})...).Once(),
						mockWriter.EXPECT().Else().Once(),
						// else branch ...
						mockWriter.EXPECT().Warningf("Cleaning submodules failed. Deinitializing them...").Once(),
						mockWriter.EXPECT().Command("git", "submodule", "deinit", "--force", "--all").Once(),
						mockWriter.EXPECT().Command("git", "submodule", "init").Once(),
						expectSubmoduleSyncCommand(),
						mockWriter.EXPECT().EndIf().Once(),
					)

					if tc.CleanGitConfig == nil || *tc.CleanGitConfig {
						expectProbedGitConfigCopy(mockWriter, expectedGitForEachArgsFn())
					}

					mockWriter.EXPECT().IfCmdWithOutputArgExpand("git", slices.Concat(withExplicitSubmoduleCreds(), []any{"submodule", "update", "--init"}, tc.ExpectedGitUpdateFlags)...).Once()
					{ //nolint:gocritic
						// if branch ...
						mockWriter.EXPECT().Noticef("Updated submodules").Once()
						expectSubmoduleSyncCommand()
					}
					mockWriter.EXPECT().Else().Once()
					{ //nolint:gocritic
						// else branch ...
						mockWriter.EXPECT().Warningf("Updating submodules failed. Retrying...").Once()
						if strings.Contains(tc.GitSubmoduleUpdateFlags, "--remote") {
							mockWriter.EXPECT().CommandArgExpand("git", slices.Concat(withExplicitSubmoduleCreds(), []any{"submodule", "foreach"}, tc.ExpectedGitForEachFlags, []any{"git", "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*"})...).Once()
						}
						expectSubmoduleSyncCommand()
						mockWriter.EXPECT().CommandArgExpand("git", slices.Concat(withExplicitSubmoduleCreds(), []any{"submodule", "update", "--init"}, tc.ExpectedGitUpdateFlags)...).Once()
						mockWriter.EXPECT().Command("git", slices.Concat(expectedGitForEachArgsFn(), []any{"git", "reset", "--hard"})...).Once()
					}
					mockWriter.EXPECT().EndIf().Once()

					expectSubmoduleCleanCommand()

					if tc.CleanGitConfig == nil || *tc.CleanGitConfig {
						expectProbedGitConfigCopy(mockWriter, expectedGitForEachArgsFn())
					}

					mockWriter.EXPECT().Noticef("Configuring submodules to use parent git credentials...").Once()
					mockWriter.EXPECT().EnvVariableKey("GLR_EXT_GIT_CONFIG_PATH").Return("$GLR_EXT_GIT_CONFIG_PATH").Once()
					configArgs := []any{"git", "config", "--replace-all", "include.path", "$GLR_EXT_GIT_CONFIG_PATH"}
					if tc.Recursive {
						mockWriter.EXPECT().CommandArgExpand("git", slices.Concat(expectedGitForEachArgsFn(), configArgs)...).Once()
					} else {
						mock.InOrder(
							mockWriter.EXPECT().IfCmdWithOutputArgExpand("git", slices.Concat(expectedGitForEachArgsFn(), []any{"--recursive"}, configArgs)...).Once(),
							mockWriter.EXPECT().Noticef("Configured nested submodules").Once(),
							mockWriter.EXPECT().Else().Once(),
							mockWriter.EXPECT().Warningf("Configuring nested submodules failed. Configuring only the top-level submodules...").Once(),
							mockWriter.EXPECT().CommandArgExpand("git", slices.Concat(expectedGitForEachArgsFn(), configArgs)...).Once(),
							mockWriter.EXPECT().EndIf().Once(),
						)
					}

					mockWriter.EXPECT().IfCmd("git", "lfs", "version").Once()
					mockWriter.EXPECT().Noticef("Pulling LFS files...").Once()
					mockWriter.EXPECT().CommandArgExpand("git", slices.Concat(withExplicitSubmoduleCreds(), expectedGitForEachArgsFn(), []any{"git", "lfs", "pull"}, tc.ExpectedGitLFSPullFlags)...).Once()
					mockWriter.EXPECT().EndIf().Once()

					err := shell.writeSubmoduleUpdateCmd(
						mockWriter,
						&common.Build{
							Job: spec.Job{
								GitInfo: spec.GitInfo{Depth: tc.Depth},
								Token:   exampleJobToken,
								Variables: spec.Variables{
									{Key: "GIT_SUBMODULE_UPDATE_FLAGS", Value: tc.GitSubmoduleUpdateFlags},
									{Key: "GIT_CLEAN_FLAGS", Value: tc.GitCleanFlags},
									{Key: "GIT_LFS_PULL_FLAGS", Value: tc.GitLFSPullFlags},
								},
							},
							Runner: &common.RunnerConfig{
								RunnerCredentials: common.RunnerCredentials{URL: exampleBaseURL},
								RunnerSettings: common.RunnerSettings{
									CleanGitConfig: tc.CleanGitConfig,
									FeatureFlags: map[string]bool{
										featureflags.GitURLsWithoutTokens: useJobTokenFromEnv,
									},
								},
							},
						},
						tc.Recursive,
					)
					assert.NoError(t, err)
				})
			}
		})
	}
}

func getCacheKeyHasher(hash bool) func(string) string {
	if !hash {
		return func(s string) string { return s }
	}
	return func(s string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
	}
}

// getShardedObjectKey returns a function that, given a (hashed) cache key,
// returns the object path component used by GetAdapter. When sharded is true
// (i.e. FF_HASH_CACHE_KEYS is on), the first two hex characters are inserted
// as a prefix: "<shard>/<key>". Otherwise the key is returned unchanged.
func getShardedObjectKey(sharded bool) func(string) string {
	if !sharded {
		return func(key string) string { return key }
	}
	return func(key string) string {
		if len(key) < 2 {
			return key
		}
		return key[:2] + "/" + key
	}
}

func TestAbstractShell_extractCacheWithDefaultFallbackKey(t *testing.T) {
	const cacheEnvFile = "/some/path/to/runner-cache-env"

	type expectations struct {
		cacheKeys []string
		warnings  [][]any
		notices   [][]any
	}
	type hashMode uint8
	const (
		withOrWithoutHashing hashMode = iota
		withoutHashing
		withHashing
	)

	protectedHash := fmt.Sprintf("%x", sha256.Sum256([]byte("main-protected")))
	shardedProtectedHash := protectedHash[:2] + "/" + protectedHash

	tests := map[string]struct {
		cacheType                string
		cacheKey                 string
		cacheFallbackKeyVarValue string
		expectations             map[hashMode]expectations
	}{
		"using allowed key value": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-fallback-cache-key",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key", "test-fallback-cache-key"},
				},
			},
		},
		"using sanitized fallback key": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: `hello.%2e..there  `,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key", "hello....there"},
					warnings:  [][]any{{"%s", `cache key "hello.%2e..there  " sanitized to "hello....there"`}},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key", "hello.%2e..there  "},
				},
			},
		},
		"using something that looks like a windows path": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: `looks\like\a\win\path`,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key", "looks/like/a/win/path"},
					warnings:  [][]any{{"%s", `cache key "looks\\like\\a\\win\\path" sanitized to "looks/like/a/win/path"`}},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key", "looks\\like\\a\\win\\path"},
				},
			},
		},
		"using path-like fallback cache key": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: `foo/bar/baz`,
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"foo/bar/baz", "test-cache-key"},
				},
			},
		},
		"using invalid fallback cache key": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: `..`,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"%s", `cache key ".." could not be sanitized`}},
					notices:   [][]any{{`Skipping cache extraction due to %v`, fmt.Errorf("empty cache key")}},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key", ".."},
				},
			},
		},
		"using reserved suffix": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-protected",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
			},
		},
		"using trailing dot suffix": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-protected.",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected.", "-protected"}},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected.", "-protected"}},
				},
			},
		},
		"using reserved suffix in upper case": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "MAIN-PROTECTED",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "MAIN-PROTECTED", "-protected"}},
				},
			},
		},
		"using reserved suffix in mixed case with trailing dot": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-Protected.",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-Protected.", "-protected"}},
				},
			},
		},
		// With hashing, the raw key passes the checks and only its sanitized form, the unhashed alternate, is blocked.
		"using reserved suffix with encoded trailing separator": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-protected%2f",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{
						{"%s", `cache key "main-protected%2f" sanitized to "main-protected"`},
						{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"},
					},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
			},
		},
		"using reserved suffix with trailing dot segment": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-protected/.",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{
						{"%s", `cache key "main-protected/." sanitized to "main-protected"`},
						{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"},
					},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
			},
		},
		"using reserved suffix with trailing backslash": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: `main-protected\`,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{
						{"%s", `cache key "main-protected\\" sanitized to "main-protected"`},
						{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"},
					},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
			},
		},
		"using hashed object name with dot segment": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "./" + protectedHash,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{
						{"%s", fmt.Sprintf("cache key %q sanitized to %q", "./"+protectedHash, protectedHash)},
						{"CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", protectedHash},
					},
				},
				withHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{
						{"CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", protectedHash},
					},
				},
			},
		},
		"using hashed object name": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: protectedHash,
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{{
						"CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", protectedHash,
					}},
				},
			},
		},
		"using sharded hashed object name": {
			cacheType:                "test",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: shardedProtectedHash,
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings: [][]any{{
						"CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", shardedProtectedHash,
					}},
				},
			},
		},
		"empty cache key": {
			cacheType: "test",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name"},
				},
			},
		},
		"empty cache key, with fallback": {
			cacheType:                "test",
			cacheFallbackKeyVarValue: "some-fallback",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name", "some-fallback"},
				},
			},
		},
		"empty cache key, with invalid fallback": {
			cacheType:                "test",
			cacheFallbackKeyVarValue: ".",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name"},
					warnings:  [][]any{{"%s", `cache key "." could not be sanitized`}},
					notices:   [][]any{{`Skipping cache extraction due to %v`, fmt.Errorf("empty cache key")}},
				},
				withHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name", "."},
				},
			},
		},
		"GoCloud cache with allowed key value": {
			cacheType:                "goCloudTest",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-fallback-cache-key",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key", "test-fallback-cache-key"},
				},
			},
		},
		"GoCloud cache with reserved suffix": {
			cacheType:                "goCloudTest",
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "main-protected",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"test-cache-key"},
					warnings:  [][]any{{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "main-protected", "-protected"}},
				},
			},
		},
		"GoCloud empty cache key": {
			cacheType: "goCloudTest",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name"},
				},
			},
		},
		"GoCloud empty cache key, with fallback": {
			cacheType:                "goCloudTest",
			cacheFallbackKeyVarValue: "some-fallback",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name", "some-fallback"},
				},
			},
		},
		"GoCloud empty cache key, with invalid fallback": {
			cacheType:                "goCloudTest",
			cacheFallbackKeyVarValue: " /  ",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name"},
					warnings:  [][]any{{"%s", `cache key " /  " could not be sanitized`}},
					notices:   [][]any{{`Skipping cache extraction due to %v`, fmt.Errorf("empty cache key")}},
				},
				withHashing: {
					cacheKeys: []string{"some-job-name/some-ref-name", " /  "},
				},
			},
		},
		"cache:key:files": {
			cacheType: "test",
			cacheKey:  "0_project/dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKeys: []string{`0_project/dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected`},
				},
			},
		},
		"cache:key:files sanitized": {
			cacheType: "test",
			cacheKey:  "0_project/foo/../dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKeys: []string{`0_project/dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected`},
					warnings:  [][]any{{"%s", `cache key "0_project/foo/../dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected" sanitized to "0_project/dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected"`}},
				},
				withHashing: {
					cacheKeys: []string{`0_project/foo/../dependencies-7ab1ff8ddd4179468d07100f16b6f19f91b645a8-non_protected`},
				},
			},
		},
	}

	for _, hashCacheKeys := range []bool{false, true} {
		hashed := getCacheKeyHasher(hashCacheKeys)
		shardedObjectPath := getShardedObjectKey(hashCacheKeys)

		t.Run(fmt.Sprintf("%s:%t", featureflags.HashCacheKeys, hashCacheKeys), func(t *testing.T) {
			for tn, tc := range tests {
				t.Run(tn, func(t *testing.T) {
					runnerConfig := &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							Cache: &cacheconfig.Config{
								Type:   tc.cacheType,
								Shared: true,
							},
							FeatureFlags: map[string]bool{
								featureflags.HashCacheKeys: hashCacheKeys,
							},
						},
					}
					shell := AbstractShell{}

					build := &common.Build{
						BuildDir: "/builds",
						CacheDir: "/cache",
						Runner:   runnerConfig,
						Job: spec.Job{
							ID: 1000,
							JobInfo: spec.JobInfo{
								ProjectID: 1000,
								Name:      "some-job-name",
							},
							GitInfo: spec.GitInfo{
								Ref: "some-ref-name",
							},
							Cache: spec.Caches{
								{
									Key:    tc.cacheKey,
									Policy: spec.CachePolicyPullPush,
									Paths:  []string{"path1", "path2"},
								},
							},
							Variables: spec.Variables{
								{
									Key:   "CACHE_FALLBACK_KEY",
									Value: tc.cacheFallbackKeyVarValue,
								},
							},
						},
					}
					info := common.ShellScriptInfo{
						RunnerCommand: "runner-command",
						Build:         build,
					}

					mockWriter := NewMockShellWriter(t)
					mockWriter.On("IfCmd", "runner-command", "--version").Once()

					var expectations expectations
					if e, ok := tc.expectations[withOrWithoutHashing]; ok {
						expectations = e
					}
					if e, ok := tc.expectations[withHashing]; ok && hashCacheKeys {
						expectations = e
					}
					if e, ok := tc.expectations[withoutHashing]; ok && !hashCacheKeys {
						expectations = e
					}

					for _, expectedCacheKey := range expectations.cacheKeys {
						expectedHashedCacheKey := hashed(expectedCacheKey)
						mockWriter.On("Noticef", "Checking cache for %s...", expectedCacheKey).Once()

						// With hashing, the alternate is the sanitized key, and there is none if the key cannot be
						// sanitized. Use mock.AnythingOfType for the URL value since exact encoding is adapter-dependent.
						alternateURLValid := true
						if hashCacheKeys {
							_, err := cachekey.Sanitize(expectedCacheKey)
							alternateURLValid = err == nil
						}

						if tc.cacheType == "test" {
							extractArgs := []any{
								"runner-command", "cache-extractor",
								"--file", filepath.Join("..", build.CacheDir, expectedHashedCacheKey, "cache.zip"),
								"--timeout", "10",
								"--url", fmt.Sprintf("test://download/project/1000/%s", shardedObjectPath(expectedHashedCacheKey)),
								"--head-url", fmt.Sprintf("test://head/project/1000/%s", shardedObjectPath(expectedHashedCacheKey)),
							}
							if alternateURLValid {
								extractArgs = append(extractArgs,
									"--alternate-url", mock.AnythingOfType("string"),
									"--alternate-head-url", mock.AnythingOfType("string"),
								)
							}
							mockWriter.On("IfCmdWithOutput", extractArgs...).Once()
						} else {
							mockWriter.On("DotEnvVariables", "gitlab_runner_cache_env", mock.Anything).Return(cacheEnvFile).Once()
							extractArgs := []any{
								"runner-command", "cache-extractor",
								"--file", filepath.Join("..", build.CacheDir, expectedHashedCacheKey, "cache.zip"),
								"--timeout", "10",
								"--gocloud-url", fmt.Sprintf("gocloud://test/project/1000/%s", shardedObjectPath(expectedHashedCacheKey)),
								"--env-file", cacheEnvFile,
							}
							if alternateURLValid {
								extractArgs = append(extractArgs, "--alternate-gocloud-url", mock.AnythingOfType("string"))
							}
							mockWriter.On("IfCmdWithOutput", extractArgs...).Once()
						}

						mockWriter.On("Noticef", "Successfully extracted cache").Once()
						mockWriter.On("Else").Once()
						mockWriter.On("Warningf", "Failed to extract cache").Once()
						mockWriter.On("EndIf").Once()

						if tc.cacheType != "test" {
							mockWriter.On("RmFile", cacheEnvFile).Once()
						}
					}

					for _, w := range expectations.warnings {
						mockWriter.On("Warningf", w...).Once()
					}
					for _, e := range expectations.notices {
						mockWriter.On("Noticef", e...)
					}

					mockWriter.On("Else").Once()
					mockWriter.On("Warningf", "Missing %s. %s is disabled.", "runner-command", "Extracting cache").Once()
					mockWriter.On("EndIf").Once()

					mockWriter.On("IfFile", "/.gitlab-build-uid-gid").Return(true).Once()
					mockWriter.On("IfCmdWithOutputArgExpand", "test", "$(id -u)", "=", "0").Once()
					mockWriter.On("IfDirectory", "/cache").Return(true).Once()
					mockWriter.On("Line", "chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'").
						Return("chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'").
						Once()
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()

					err := shell.cacheExtractor(t.Context(), mockWriter, info)
					assert.NoError(t, err)
				})
			}
		})
	}
}

func TestAbstractShell_extractCacheWithMultipleFallbackKeys(t *testing.T) {
	tests := map[string]struct {
		cacheKey                  string
		cacheFallbackKeyVarValue  string
		cacheFallbackKeysValues   []string
		allowedCacheKeys          []string
		variables                 spec.Variables
		expectedAdditionalWarning []any
	}{
		"multiple fallback keys": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
				"test-var-fallback-cache-key",
			},
		},
		"fallback keys with variables": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-$CACHE_FALLBACK_1",
				"test-fallback-cache-$CACHE_FALLBACK_2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
				"test-var-fallback-cache-key",
			},
			variables: spec.Variables{
				{
					Key:   "CACHE_FALLBACK_1",
					Value: "key-1",
				},
				{
					Key:   "CACHE_FALLBACK_2",
					Value: "key-2",
				},
			},
		},
		"protected fallback keys": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-protected-1",
				"test-fallback-protected-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-protected-1",
				"test-fallback-protected-2",
				"test-var-fallback-cache-key",
			},
		},
		"invalid global protected fallback key": {
			cacheKey:                  "test-cache-key",
			cacheFallbackKeyVarValue:  "test-var-fallback-key-protected",
			expectedAdditionalWarning: []any{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "test-var-fallback-key-protected", "-protected"},
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
		},
		"empty cache key": {
			allowedCacheKeys: []string{
				"some-job-name/some-ref-name",
			},
		},
	}

	for _, hashedCacheKey := range []bool{false, true} {
		hashed := getCacheKeyHasher(hashedCacheKey)
		shardedObjectPath := getShardedObjectKey(hashedCacheKey)

		t.Run(fmt.Sprintf("%s:%t", featureflags.HashCacheKeys, hashedCacheKey), func(t *testing.T) {
			for tn, tc := range tests {
				t.Run(tn, func(t *testing.T) {
					runnerConfig := &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							Cache: &cacheconfig.Config{
								Type:   "test",
								Shared: true,
							},
							FeatureFlags: map[string]bool{
								featureflags.HashCacheKeys: hashedCacheKey,
							},
						},
					}
					shell := AbstractShell{}

					variables := spec.Variables{
						{
							Key:   "CACHE_FALLBACK_KEY",
							Value: tc.cacheFallbackKeyVarValue,
						},
					}
					build := &common.Build{
						BuildDir: "/builds",
						CacheDir: "/cache",
						Runner:   runnerConfig,
						Job: spec.Job{
							ID: 1000,
							JobInfo: spec.JobInfo{
								ProjectID: 1000,
								Name:      "some-job-name",
							},
							GitInfo: spec.GitInfo{
								Ref: "some-ref-name",
							},
							Cache: spec.Caches{
								{
									Key:          tc.cacheKey,
									Policy:       spec.CachePolicyPullPush,
									Paths:        []string{"path1", "path2"},
									FallbackKeys: tc.cacheFallbackKeysValues,
								},
							},
							Variables: append(variables, tc.variables...),
						},
					}
					info := common.ShellScriptInfo{
						RunnerCommand: "runner-command",
						Build:         build,
					}

					mockWriter := NewMockShellWriter(t)
					mockWriter.On("IfCmd", "runner-command", "--version").Once()

					for _, cacheKey := range tc.allowedCacheKeys {
						hashedKey := hashed(cacheKey)

						mockWriter.On("Noticef", "Checking cache for %s...", cacheKey).Once()
						// alternate URL valid check mirrors GetAdapter path traversal check
						alternateKey := getCacheKeyHasher(!hashedCacheKey)(cacheKey)
						alternateObjectPath := path.Join("project/1000", alternateKey)
						alternateURLValid := strings.HasPrefix(alternateObjectPath, "project/1000/")
						extractArgs := []any{
							"runner-command", "cache-extractor",
							"--file", filepath.Join("..", build.CacheDir, hashedKey, "cache.zip"),
							"--timeout", "10",
							"--url", fmt.Sprintf("test://download/project/1000/%s", shardedObjectPath(hashedKey)),
							"--head-url", fmt.Sprintf("test://head/project/1000/%s", shardedObjectPath(hashedKey)),
						}
						if alternateURLValid {
							extractArgs = append(extractArgs,
								"--alternate-url", mock.AnythingOfType("string"),
								"--alternate-head-url", mock.AnythingOfType("string"),
							)
						}
						mockWriter.On("IfCmdWithOutput", extractArgs...).Once()
						mockWriter.On("Noticef", "Successfully extracted cache").Once()
						mockWriter.On("Else").Once()
						mockWriter.On("Warningf", "Failed to extract cache").Once()
						mockWriter.On("EndIf").Once()
					}

					mockWriter.On("Else").Once()
					mockWriter.On("Warningf", "Missing %s. %s is disabled.", "runner-command", "Extracting cache").Once()
					mockWriter.On("EndIf").Once()

					mockWriter.On("IfFile", "/.gitlab-build-uid-gid").Return(true)
					mockWriter.On("IfCmdWithOutputArgExpand", "test", "$(id -u)", "=", "0").Once()
					mockWriter.On("IfDirectory", "/cache").Return(true)
					mockWriter.On("Line", "chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'").
						Return("chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'")
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()

					if w := tc.expectedAdditionalWarning; len(w) > 0 {
						mockWriter.On("Warningf", w...).Once()
					}

					err := shell.cacheExtractor(t.Context(), mockWriter, info)
					assert.NoError(t, err)
				})
			}
		})
	}
}

// As above, but enabling FF_CLEAN_UP_FAILED_CACHE_EXTRACT.
func TestAbstractShell_extractCacheWithMultipleFallbackKeysWithCleanup(t *testing.T) {
	tests := map[string]struct {
		cacheKey                  string
		cacheFallbackKeyVarValue  string
		cacheFallbackKeysValues   []string
		allowedCacheKeys          []string
		variables                 spec.Variables
		expectedAdditionalWarning []any
	}{
		"multiple fallback keys": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
				"test-var-fallback-cache-key",
			},
		},
		"fallback keys with variables": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-$CACHE_FALLBACK_1",
				"test-fallback-cache-$CACHE_FALLBACK_2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
				"test-var-fallback-cache-key",
			},
			variables: spec.Variables{
				{
					Key:   "CACHE_FALLBACK_1",
					Value: "key-1",
				},
				{
					Key:   "CACHE_FALLBACK_2",
					Value: "key-2",
				},
			},
		},
		"protected fallback keys": {
			cacheKey:                 "test-cache-key",
			cacheFallbackKeyVarValue: "test-var-fallback-cache-key",
			cacheFallbackKeysValues: []string{
				"test-fallback-protected-1",
				"test-fallback-protected-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-protected-1",
				"test-fallback-protected-2",
				"test-var-fallback-cache-key",
			},
		},
		"invalid global protected fallback key": {
			cacheKey:                  "test-cache-key",
			cacheFallbackKeyVarValue:  "test-var-fallback-key-protected",
			expectedAdditionalWarning: []any{"CACHE_FALLBACK_KEY %q not allowed to end in %q", "test-var-fallback-key-protected", "-protected"},
			cacheFallbackKeysValues: []string{
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
			allowedCacheKeys: []string{
				"test-cache-key",
				"test-fallback-cache-key-1",
				"test-fallback-cache-key-2",
			},
		},
		"empty cache key": {
			allowedCacheKeys: []string{
				"some-job-name/some-ref-name",
			},
		},
	}

	for _, hashedCacheKey := range []bool{false, true} {
		hashed := getCacheKeyHasher(hashedCacheKey)
		shardedObjectPath := getShardedObjectKey(hashedCacheKey)

		t.Run(fmt.Sprintf("%s:%t", featureflags.HashCacheKeys, hashedCacheKey), func(t *testing.T) {
			for tn, tc := range tests {
				t.Run(tn, func(t *testing.T) {
					runnerConfig := &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							Cache: &cacheconfig.Config{
								Type:   "test",
								Shared: true,
							},
							FeatureFlags: map[string]bool{
								featureflags.HashCacheKeys: hashedCacheKey,
							},
						},
					}
					shell := AbstractShell{}

					variables := spec.Variables{
						{
							Key:   "CACHE_FALLBACK_KEY",
							Value: tc.cacheFallbackKeyVarValue,
						},
						{
							Key:   "FF_CLEAN_UP_FAILED_CACHE_EXTRACT",
							Value: "true",
						},
					}
					build := &common.Build{
						BuildDir: "/builds",
						CacheDir: "/cache",
						Runner:   runnerConfig,
						Job: spec.Job{
							ID: 1000,
							JobInfo: spec.JobInfo{
								ProjectID: 1000,
								Name:      "some-job-name",
							},
							GitInfo: spec.GitInfo{
								Ref: "some-ref-name",
							},
							Cache: spec.Caches{
								{
									Key:          tc.cacheKey,
									Policy:       spec.CachePolicyPullPush,
									Paths:        []string{"path1", "path2"},
									FallbackKeys: tc.cacheFallbackKeysValues,
								},
							},
							Variables: append(variables, tc.variables...),
						},
					}
					info := common.ShellScriptInfo{
						RunnerCommand: "runner-command",
						Build:         build,
					}

					mockWriter := NewMockShellWriter(t)
					mockWriter.On("IfCmd", "runner-command", "--version").Once()

					for _, cacheKey := range tc.allowedCacheKeys {
						hashedKey := hashed(cacheKey)

						mockWriter.On("Noticef", "Checking cache for %s...", cacheKey).Once()
						// alternate URL valid check mirrors GetAdapter path traversal check
						alternateKey := getCacheKeyHasher(!hashedCacheKey)(cacheKey)
						alternateObjectPath := path.Join("project/1000", alternateKey)
						alternateURLValid := strings.HasPrefix(alternateObjectPath, "project/1000/")
						extractArgs := []any{
							"runner-command", "cache-extractor",
							"--file", filepath.Join("..", build.CacheDir, hashedKey, "cache.zip"),
							"--timeout", "10",
							"--url", fmt.Sprintf("test://download/project/1000/%s", shardedObjectPath(hashedKey)),
							"--head-url", fmt.Sprintf("test://head/project/1000/%s", shardedObjectPath(hashedKey)),
						}
						if alternateURLValid {
							extractArgs = append(extractArgs,
								"--alternate-url", mock.AnythingOfType("string"),
								"--alternate-head-url", mock.AnythingOfType("string"),
							)
						}
						mockWriter.On("IfCmdWithOutput", extractArgs...).Once()
						mockWriter.On("Noticef", "Successfully extracted cache").Once()
						mockWriter.On("Else").Once()
						mockWriter.On("Warningf", "Failed to extract cache").Once()
						mockWriter.On("Printf", "Removing %s", "path1").Once()
						mockWriter.On("RmDir", "path1").Once()
						mockWriter.On("Printf", "Removing %s", "path2").Once()
						mockWriter.On("RmDir", "path2").Once()
					}

					for range tc.allowedCacheKeys {
						mockWriter.On("EndIf").Once()
					}

					if w := tc.expectedAdditionalWarning; len(w) > 0 {
						mockWriter.On("Warningf", w...).Once()
					}

					mockWriter.On("Else").Once()
					mockWriter.On("Warningf", "Missing %s. %s is disabled.", "runner-command", "Extracting cache").Once()
					mockWriter.On("EndIf").Once()

					mockWriter.On("IfFile", "/.gitlab-build-uid-gid").Return(true)
					mockWriter.On("IfCmdWithOutputArgExpand", "test", "$(id -u)", "=", "0").Once()
					mockWriter.On("IfDirectory", "/cache").Return(true)
					mockWriter.On("Line", "chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'").
						Return("chown -R \"$(stat -c '%u:%g' '/.gitlab-build-uid-gid')\" '/cache'")
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()
					mockWriter.On("EndIf").Once()

					err := shell.cacheExtractor(t.Context(), mockWriter, info)
					assert.NoError(t, err)
				})
			}
		})
	}
}

func TestAbstractShell_cachePolicy(t *testing.T) {
	tests := map[string]struct {
		cacheKey  string
		policy    string
		variables spec.Variables
		errMsg    string
	}{
		"using pull policy": {
			cacheKey:  "test-cache-key",
			policy:    "pull",
			variables: spec.Variables{},
		},
		"using push policy": {
			cacheKey:  "test-cache-key",
			policy:    "push",
			variables: spec.Variables{},
		},
		"using pull-push policy": {
			cacheKey:  "test-cache-key",
			policy:    "pull-push",
			variables: spec.Variables{},
		},
		"using variable with pull-push value": {
			cacheKey: "test-cache-key",
			policy:   "$CACHE_POLICY",
			variables: spec.Variables{
				{
					Key:   "CACHE_POLICY",
					Value: "pull-push",
				},
			},
		},
		"using variable with invalid value": {
			cacheKey: "test-cache-key",
			policy:   "$CACHE_POLICY",
			variables: spec.Variables{
				{
					Key:   "CACHE_POLICY",
					Value: "blah",
				},
			},
			errMsg: "unknown cache policy blah for test-cache-key",
		},
		"using hardcoded value matching variable name": {
			cacheKey: "test-cache-key",
			policy:   "CACHE_POLICY",
			variables: spec.Variables{
				{
					Key:   "CACHE_POLICY",
					Value: "pull",
				},
			},
			errMsg: "unknown cache policy CACHE_POLICY for test-cache-key",
		},
		"empty key": {
			cacheKey: "",
		},
	}

	type cacheFunc func(AbstractShell, common.ShellScriptInfo) error

	functions := map[string]cacheFunc{
		"cacheExtractor": func(shell AbstractShell, info common.ShellScriptInfo) error {
			return shell.cacheExtractor(t.Context(), &BashWriter{}, info)
		},
		"cacheArchiver": func(shell AbstractShell, info common.ShellScriptInfo) error {
			return shell.cacheArchiver(t.Context(), &BashWriter{}, info, true)
		},
	}

	runnerConfig := &common.RunnerConfig{
		RunnerSettings: common.RunnerSettings{
			Cache: &cacheconfig.Config{
				Type:   "test",
				Shared: true,
			},
		},
	}
	shell := AbstractShell{}

	for ft, fn := range functions {
		for tn, tc := range tests {
			t.Run(fmt.Sprintf("%s-%s", ft, tn), func(t *testing.T) {
				build := &common.Build{
					BuildDir: "/builds",
					CacheDir: "/cache",
					Runner:   runnerConfig,
					Job: spec.Job{
						ID: 1000,
						JobInfo: spec.JobInfo{
							ProjectID: 1000,
						},
						Cache: spec.Caches{
							{
								Key:    tc.cacheKey,
								Policy: spec.CachePolicy(tc.policy),
								Paths:  []string{"path1", "path2"},
							},
						},
						Variables: tc.variables,
					},
				}
				info := common.ShellScriptInfo{
					RunnerCommand: "runner-command",
					Build:         build,
				}

				err := fn(shell, info)

				if tc.errMsg == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, tc.errMsg)
				}
			})
		}
	}
}

func TestAbstractShell_archiveCache_keySanitation(t *testing.T) {
	type expectations struct {
		skipUpload        bool
		sanitationWarning string
		cacheKey          string
		notice            []any
		// alternateFile, when set, is the expected --alternate-file instead of the one derived from cacheKey.
		alternateFile string
	}
	type hashMode uint8
	const (
		withOrWithoutHashing hashMode = iota
		withoutHashing
		withHashing

		cacheEnvFile = "/some/path/to/runner-cache-env"
	)

	tests := map[string]struct {
		rawCacheKey  string
		jobName      string
		gitRef       string
		expectations map[hashMode]expectations
	}{
		"defaulted cache key": {
			jobName: "some-job-name",
			gitRef:  "some-git-ref",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKey: "some-job-name/some-git-ref",
				},
			},
		},
		"defaulted cache key sanitized": {
			jobName: `some\job\name`,
			gitRef:  "some/git/ref",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKey:          "some/job/name/some/git/ref",
					sanitationWarning: `cache key "some\\job\\name/some/git/ref" sanitized to "some/job/name/some/git/ref"`,
				},
				withHashing: {
					cacheKey: "some\\job\\name/some/git/ref",
				},
			},
		},
		"cache key": {
			rawCacheKey: "hola",
			expectations: map[hashMode]expectations{
				withOrWithoutHashing: {
					cacheKey: "hola",
				},
			},
		},
		"cache key sanitized": {
			rawCacheKey: `this/../key/will/be\sanitized\  `,
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKey:          "key/will/be/sanitized",
					sanitationWarning: `cache key "this/../key/will/be\\sanitized\\  " sanitized to "key/will/be/sanitized"`,
				},
				withHashing: {
					cacheKey: `this/../key/will/be\sanitized\  `,
				},
			},
		},
		"cache key traversing out of the cache directory": {
			rawCacheKey: "../../group-b/project-b/main",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					cacheKey:          "group-b/project-b/main",
					sanitationWarning: `cache key "../../group-b/project-b/main" sanitized to "group-b/project-b/main"`,
				},
				withHashing: {
					cacheKey:      "../../group-b/project-b/main",
					alternateFile: filepath.Join("../cacheDir", "group-b/project-b/main", "cache.zip"),
				},
			},
		},
		"cannot be sanitized": {
			rawCacheKey: "/",
			expectations: map[hashMode]expectations{
				withoutHashing: {
					skipUpload:        true,
					sanitationWarning: `cache key "/" could not be sanitized`,
					notice:            []any{`Skipping cache archiving due to %v`, fmt.Errorf("empty cache key")},
				},
				withHashing: {
					cacheKey: `/`,
				},
			},
		},
	}

	for _, hashCacheKeys := range []bool{false, true} {
		hashed := getCacheKeyHasher(hashCacheKeys)

		t.Run(fmt.Sprintf("%s:%t", featureflags.HashCacheKeys, hashCacheKeys), func(t *testing.T) {
			for name, test := range tests {
				t.Run(name, func(t *testing.T) {
					info := common.ShellScriptInfo{
						RunnerCommand: "some-runner-command",
						Build: &common.Build{
							CacheDir: "/some/cacheDir",
							BuildDir: "/some/buildDir",
							Runner: &common.RunnerConfig{
								RunnerSettings: common.RunnerSettings{
									FeatureFlags: map[string]bool{featureflags.HashCacheKeys: hashCacheKeys},
								},
							},
							Job: spec.Job{
								JobInfo: spec.JobInfo{Name: test.jobName},
								GitInfo: spec.GitInfo{Ref: test.gitRef},
								Cache: spec.Caches{
									{
										When:  spec.CacheWhenAlways,
										Paths: spec.ArtifactPaths{"foo/bar", "foo/barz"},
										Key:   test.rawCacheKey,
									},
								},
							},
						},
					}
					shell := AbstractShell{}
					w := NewMockShellWriter(t)

					var expectations expectations
					if e, ok := test.expectations[withOrWithoutHashing]; ok {
						expectations = e
					}
					if e, ok := test.expectations[withHashing]; hashCacheKeys && ok {
						expectations = e
					}
					if e, ok := test.expectations[withoutHashing]; !hashCacheKeys && ok {
						expectations = e
					}

					if warning := expectations.sanitationWarning; warning != "" {
						w.On("Warningf", "%s", warning).Once()
					}

					if notice := expectations.notice; len(notice) > 0 {
						w.On("Noticef", notice...).Once()
					}

					if !expectations.skipUpload {
						expectedLocalFile := filepath.Join(
							"../cacheDir", hashed(expectations.cacheKey), "cache.zip",
						)
						alternateHasher := getCacheKeyHasher(!hashCacheKeys)
						expectedAlternateFile := filepath.Join(
							"../cacheDir", alternateHasher(expectations.cacheKey), "cache.zip",
						)
						if hashCacheKeys {
							// With hashing, the alternate is the sanitized key, or the primary if it cannot be sanitized.
							expectedAlternateFile = expectedLocalFile
							if sanitized, err := cachekey.Sanitize(expectations.cacheKey); err == nil {
								expectedAlternateFile = filepath.Join("../cacheDir", sanitized, "cache.zip")
							}
						}
						if expectations.alternateFile != "" {
							expectedAlternateFile = expectations.alternateFile
						}

						w.On("IfCmd", "some-runner-command", "--version").Once()
						w.On("Noticef", "Creating cache %s...", expectations.cacheKey).Once()

						{ // cache metadata passing
							expectedMetadata := map[string]string{
								"cachekey": expectations.cacheKey,
							}
							metadataBlob, err := json.Marshal(expectedMetadata)
							require.NoError(t, err, "marshalling expected cache metadata")
							expectedEnvs := map[string]string{
								"CACHE_METADATA": string(metadataBlob),
							}
							w.On("DotEnvVariables", "gitlab_runner_cache_env", expectedEnvs).Return(cacheEnvFile).Once()
							w.On("RmFile", cacheEnvFile).Once()
						}

						w.On("IfCmdWithOutput",
							"some-runner-command", "cache-archiver",
							"--file", expectedLocalFile,
							"--alternate-file", expectedAlternateFile,
							"--timeout", "10",
							"--path", "foo/bar",
							"--path", "foo/barz",
							"--env-file", cacheEnvFile,
						).Once()
						w.On("Noticef", "Created cache").Once()
						w.On("Else").Once()
						w.On("Warningf", "Failed to create cache").Once()
						w.On("EndIf").Once()
						w.On("Else").Once()
						w.On("Warningf", "Missing %s. %s is disabled.", "some-runner-command", "Creating cache").Once()
						w.On("EndIf")
					}

					_, err := shell.archiveCache(t.Context(), w, info, true)

					assert.NoError(t, err, "expected achiveCache to succeed")
				})
			}
		})
	}
}

func TestAbstractShell_writeSubmoduleUpdateCmdPath(t *testing.T) {
	tests := map[string]struct {
		paths string
	}{
		"single path": {
			paths: "submoduleA",
		},
		"multiple paths": {
			paths: "submoduleA submoduleB submoduleC",
		},
		"exclude paths": {
			paths: ":(exclude)submoduleA :(exclude)submoduleB",
		},
		"paths with dash": {
			paths: "-submoduleA :(exclude)-submoduleB",
		},
		"invalid paths": {
			paths: "submoduleA : (exclude)submoduleB submoduleC :::1(exclude) submoduleD",
		},
		"extra spaces": {
			paths: "submoduleA :   (exclude)submoduleB    submoduleC :::1(exclude)   submoduleD",
		},
		"empty paths": {
			paths: "",
		},
		"spaces": {
			paths: "        ",
		},
	}

	submoduleCommand := func(paths string, args ...string) []any {
		var command []any

		for _, a := range args {
			command = append(command, a)
		}

		subpaths := strings.Fields(paths)
		if len(subpaths) != 0 {
			command = append(command, "--")
			for i := range subpaths {
				command = append(command, subpaths[i])
			}
		}

		return command
	}

	for _, useJobTokenFromEnv := range []bool{true, false} {
		name := fmt.Sprintf("%s:%t", featureflags.GitURLsWithoutTokens, useJobTokenFromEnv)
		t.Run(name, func(t *testing.T) {
			for name, test := range tests {
				t.Run(name, func(t *testing.T) {
					shell := AbstractShell{}
					mockWriter := NewMockShellWriter(t)

					withExplicitSubmoduleCreds := func(orgArgs []any) []any {
						extConfPath := "some-ext.conf"
						mockWriter.EXPECT().EnvVariableKey("GLR_EXT_GIT_CONFIG_PATH").Return(extConfPath).Once()
						return slices.Concat(
							[]any{"-c", "include.path=" + extConfPath},
							orgArgs,
						)
					}

					mockWriter.EXPECT().Noticef("Updating/initializing submodules...").Once()
					mockWriter.EXPECT().Command("git", "submodule", "init").Once()
					mockWriter.EXPECT().Command("git", submoduleCommand(test.paths, "submodule", "sync")...).Once()

					mock.InOrder(
						mockWriter.EXPECT().IfCmdWithOutput("git", "submodule", "foreach", "git", "clean", "-ffdx").Once(),
						mockWriter.EXPECT().Command("git", "submodule", "foreach", "git", "reset", "--hard").Once(),
						mockWriter.EXPECT().Else().Once(),
						mockWriter.EXPECT().Warningf("Cleaning submodules failed. Deinitializing them...").Once(),
						// all submodules are deinitialized, regardless of GIT_SUBMODULE_PATHS
						mockWriter.EXPECT().Command("git", "submodule", "deinit", "--force", "--all").Once(),
						mockWriter.EXPECT().Command("git", "submodule", "init").Once(),
						mockWriter.EXPECT().Command("git", submoduleCommand(test.paths, "submodule", "sync")...).Once(),
						mockWriter.EXPECT().EndIf().Once(),
					)
					expectProbedGitConfigCopy(mockWriter, []any{"submodule", "foreach"})

					mockWriter.EXPECT().Command("git", submoduleCommand(test.paths, "submodule", "sync")...).Twice()

					mockWriter.EXPECT().IfCmdWithOutputArgExpand("git", withExplicitSubmoduleCreds(submoduleCommand(test.paths, "submodule", "update", "--init"))...).Once()

					mockWriter.EXPECT().Noticef("Updated submodules").Once()
					mockWriter.EXPECT().Else().Once()
					mockWriter.EXPECT().Warningf("Updating submodules failed. Retrying...").Once()

					// git submodule foreach 'git fetch origin +refs/heads/*:refs/remotes/origin/*' is only called when the
					// `--remote` flag is actually used.
					mockWriter.EXPECT().CommandArgExpand("git", withExplicitSubmoduleCreds(submoduleCommand(test.paths, "submodule", "update", "--init"))...).Once()

					mockWriter.EXPECT().EndIf().Once()

					mockWriter.EXPECT().Command("git", "submodule", "foreach", "git", "clean", "-ffdx").Once()
					mockWriter.EXPECT().Command("git", "submodule", "foreach", "git", "reset", "--hard").Once()
					expectProbedGitConfigCopy(mockWriter, []any{"submodule", "foreach"})

					mockWriter.EXPECT().Noticef("Configuring submodules to use parent git credentials...").Once()
					mockWriter.EXPECT().EnvVariableKey("GLR_EXT_GIT_CONFIG_PATH").Return("$GLR_EXT_GIT_CONFIG_PATH").Once()
					mock.InOrder(
						mockWriter.EXPECT().IfCmdWithOutputArgExpand("git", "submodule", "foreach", "--recursive", "git", "config", "--replace-all", "include.path", "$GLR_EXT_GIT_CONFIG_PATH").Once(),
						mockWriter.EXPECT().Noticef("Configured nested submodules").Once(),
						mockWriter.EXPECT().Else().Once(),
						mockWriter.EXPECT().Warningf("Configuring nested submodules failed. Configuring only the top-level submodules...").Once(),
						mockWriter.EXPECT().CommandArgExpand("git", "submodule", "foreach", "git", "config", "--replace-all", "include.path", "$GLR_EXT_GIT_CONFIG_PATH").Once(),
						mockWriter.EXPECT().EndIf().Once(),
					)

					mockWriter.EXPECT().IfCmd("git", "lfs", "version").Once()
					mockWriter.EXPECT().Noticef("Pulling LFS files...").Once()
					mockWriter.EXPECT().CommandArgExpand("git", withExplicitSubmoduleCreds([]any{"submodule", "foreach", "git", "lfs", "pull"})...).Once()
					mockWriter.EXPECT().EndIf().Once()

					build := &common.Build{
						Job: spec.Job{Token: "xxx"},
						Runner: &common.RunnerConfig{
							RunnerCredentials: common.RunnerCredentials{URL: "https://example.com"},
							RunnerSettings: common.RunnerSettings{
								FeatureFlags: map[string]bool{
									featureflags.GitURLsWithoutTokens: useJobTokenFromEnv,
								},
							},
						},
					}
					build.Variables = append(build.Variables, spec.Variable{Key: "GIT_SUBMODULE_PATHS", Value: test.paths})
					err := shell.writeSubmoduleUpdateCmd(mockWriter, build, false)
					assert.NoError(t, err)
				})
			}
		})
	}
}

func TestWriteUserScript(t *testing.T) {
	tests := map[string]struct {
		inputSteps        spec.Steps
		prebuildScript    string
		postBuildScript   string
		buildStage        common.BuildStage
		setupExpectations func(*MockShellWriter)
		expectedErr       error
	}{
		"no build steps, after script": {
			inputSteps:        spec.Steps{},
			prebuildScript:    "",
			postBuildScript:   "",
			buildStage:        common.BuildStageAfterScript,
			setupExpectations: func(*MockShellWriter) {},
			expectedErr:       common.ErrSkipBuildStage,
		},
		"single script step": {
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"echo hello"},
				},
			},
			prebuildScript:  "",
			postBuildScript: "",
			buildStage:      "step_script",
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo hello").Once()
				m.On("Line", "echo hello").Once()
				m.On("CheckForErrors").Once()
			},
			expectedErr: nil,
		},
		"prebuild, multiple steps postBuild": {
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"echo script"},
				},
				spec.Step{
					Name:   "release",
					Script: spec.StepScript{"echo release"},
				},
				spec.Step{
					Name:   "a11y",
					Script: spec.StepScript{"echo a11y"},
				},
			},
			prebuildScript:  "echo prebuild",
			postBuildScript: "echo postbuild",
			buildStage:      common.BuildStage("step_release"),
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On("Noticef", "$ %s", "echo release").Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "echo release").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(3)
			},
			expectedErr: nil,
		},
	}

	for tn, tt := range tests {
		t.Run(tn, func(t *testing.T) {
			info := common.ShellScriptInfo{
				PreBuildScript: tt.prebuildScript,
				Build: &common.Build{
					Job: spec.Job{
						Steps: tt.inputSteps,
					},
					Runner: &common.RunnerConfig{},
				},
				PostBuildScript: tt.postBuildScript,
			}
			mockShellWriter := NewMockShellWriter(t)
			tt.setupExpectations(mockShellWriter)
			shell := AbstractShell{}

			err := shell.writeUserScript(mockShellWriter, info, tt.buildStage)
			assert.ErrorIs(t, err, tt.expectedErr)
		})
	}
}

func TestScriptSections(t *testing.T) {
	tests := []struct {
		inputSteps        spec.Steps
		setupExpectations func(*MockShellWriter)
		featureFlagOn     bool
		traceSections     bool
	}{
		{
			featureFlagOn: true,
			traceSections: true,
			inputSteps: spec.Steps{
				spec.Step{
					Name: spec.StepNameScript,
					Script: spec.StepScript{`Multi line
					script 1`, `Multi line
					script 2`, `Multi line
					script 3`},
				},
			},
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On(
					"SectionStart",
					mock.AnythingOfType("string"),
					"$ Multi line\n\t\t\t\t\tscript 1",
					mock.AnythingOfType("[]string"),
				).Once()
				m.On("SectionEnd", mock.AnythingOfType("string")).Once()
				m.On(
					"SectionStart",
					mock.AnythingOfType("string"),
					"$ Multi line\n\t\t\t\t\tscript 2",
					mock.AnythingOfType("[]string"),
				).Once()
				m.On("SectionEnd", mock.AnythingOfType("string")).Once()
				m.On(
					"SectionStart",
					mock.AnythingOfType("string"),
					"$ Multi line\n\t\t\t\t\tscript 3",
					mock.AnythingOfType("[]string"),
				).Once()
				m.On("SectionEnd", mock.AnythingOfType("string")).Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "Multi line\n\t\t\t\t\tscript 1").Once()
				m.On("Line", "Multi line\n\t\t\t\t\tscript 2").Once()
				m.On("Line", "Multi line\n\t\t\t\t\tscript 3").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(5)
			},
		},
		{
			featureFlagOn: true,
			traceSections: true,
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"script 1", "script 2", "script 3"},
				},
			},
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On("Noticef", "$ %s", "script 1").Once()
				m.On("Noticef", "$ %s", "script 2").Once()
				m.On("Noticef", "$ %s", "script 3").Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "script 1").Once()
				m.On("Line", "script 2").Once()
				m.On("Line", "script 3").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(5)
			},
		},
		{
			featureFlagOn: false,
			traceSections: false,
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"script 1", "script 2", "script 3"},
				},
			},
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On("Noticef", "$ %s", "script 1").Once()
				m.On("Noticef", "$ %s", "script 2").Once()
				m.On("Noticef", "$ %s", "script 3").Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "script 1").Once()
				m.On("Line", "script 2").Once()
				m.On("Line", "script 3").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(5)
			},
		},
		{
			featureFlagOn: true,
			traceSections: false,
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"script 1", "script 2", "script 3"},
				},
			},
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On("Noticef", "$ %s", "script 1").Once()
				m.On("Noticef", "$ %s", "script 2").Once()
				m.On("Noticef", "$ %s", "script 3").Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "script 1").Once()
				m.On("Line", "script 2").Once()
				m.On("Line", "script 3").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(5)
			},
		},
		{
			featureFlagOn: false,
			traceSections: true,
			inputSteps: spec.Steps{
				spec.Step{
					Name:   spec.StepNameScript,
					Script: spec.StepScript{"script 1", "script 2", "script 3"},
				},
			},
			setupExpectations: func(m *MockShellWriter) {
				m.On("Variable", mock.Anything)
				m.On("TmpFile", "gitlab_runner_env").Return("path/to/env/file").Once()
				m.On("SourceEnv", "path/to/env/file").Once()
				m.On("Cd", mock.AnythingOfType("string"))
				m.On("Noticef", "$ %s", "echo prebuild").Once()
				m.On("Noticef", "$ %s", "script 1").Once()
				m.On("Noticef", "$ %s", "script 2").Once()
				m.On("Noticef", "$ %s", "script 3").Once()
				m.On("Noticef", "$ %s", "echo postbuild").Once()
				m.On("Line", "echo prebuild").Once()
				m.On("Line", "script 1").Once()
				m.On("Line", "script 2").Once()
				m.On("Line", "script 3").Once()
				m.On("Line", "echo postbuild").Once()
				m.On("CheckForErrors").Times(5)
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			fmt.Sprintf("feature flag %t, trace sections %t", tt.featureFlagOn, tt.traceSections),
			func(t *testing.T) {
				info := common.ShellScriptInfo{
					PreBuildScript: "echo prebuild",
					Build: &common.Build{
						Job: spec.Job{
							Steps: tt.inputSteps,
							Features: spec.GitlabFeatures{
								TraceSections: tt.traceSections,
							},
						},
						Runner: &common.RunnerConfig{RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{featureflags.ScriptSections: tt.featureFlagOn},
						}},
					},
					PostBuildScript: "echo postbuild",
				}
				mockShellWriter := NewMockShellWriter(t)

				tt.setupExpectations(mockShellWriter)
				shell := AbstractShell{}

				assert.NoError(t, shell.writeUserScript(mockShellWriter, info, common.BuildStage("step_script")))
			},
		)
	}
}

func TestSkipBuildStage(t *testing.T) {
	stageTests := map[common.BuildStage]map[string]struct {
		JobResponse spec.Job
		Runner      common.RunnerConfig
	}{
		common.BuildStageRestoreCache: {
			"don't skip if cache has paths": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Paths: []string{"default"},
						},
					},
				},
				common.RunnerConfig{},
			},
			"don't skip if cache uses untracked files": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Untracked: true,
						},
					},
				},
				common.RunnerConfig{},
			},
		},

		common.BuildStageDownloadArtifacts: {
			"don't skip if job has any dependencies": {
				spec.Job{
					Dependencies: spec.Dependencies{
						spec.Dependency{
							ID:            1,
							ArtifactsFile: spec.DependencyArtifactsFile{Filename: "dependency.txt"},
						},
					},
				},
				common.RunnerConfig{},
			},
		},

		"step_script": {
			"don't skip if user script is defined": {
				spec.Job{
					Steps: spec.Steps{
						spec.Step{
							Name: spec.StepNameScript,
						},
					},
				},
				common.RunnerConfig{},
			},
		},

		common.BuildStageAfterScript: {
			"don't skip if an after script is defined and has content": {
				spec.Job{
					Steps: spec.Steps{
						spec.Step{
							Name:   spec.StepNameAfterScript,
							Script: spec.StepScript{"echo 'hello world'"},
						},
					},
				},
				common.RunnerConfig{},
			},
		},

		common.BuildStageArchiveOnSuccessCache: {
			"don't skip if cache has paths": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Paths: []string{"default"},
							When:  spec.CacheWhenOnSuccess,
						},
					},
				},
				common.RunnerConfig{},
			},
			"don't skip if cache uses untracked files": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Untracked: true,
							When:      spec.CacheWhenOnSuccess,
						},
					},
				},
				common.RunnerConfig{},
			},
		},
		common.BuildStageArchiveOnFailureCache: {
			"don't skip if cache has paths": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Paths: []string{"default"},
							When:  spec.CacheWhenOnFailure,
						},
					},
				},
				common.RunnerConfig{},
			},
			"don't skip if cache uses untracked files": {
				spec.Job{
					Cache: spec.Caches{
						spec.Cache{
							Untracked: true,
							When:      spec.CacheWhenOnFailure,
						},
					},
				},
				common.RunnerConfig{},
			},
		},

		common.BuildStageUploadOnSuccessArtifacts: {
			"don't skip if artifact has paths and URL defined": {
				spec.Job{
					Artifacts: spec.Artifacts{
						spec.Artifact{
							When:  spec.ArtifactWhenOnSuccess,
							Paths: []string{"default"},
						},
					},
				},
				common.RunnerConfig{
					RunnerCredentials: common.RunnerCredentials{
						URL: "https://example.com",
					},
				},
			},
			"don't skip if artifact uses untracked files and URL defined": {
				spec.Job{
					Artifacts: spec.Artifacts{
						spec.Artifact{
							When:      spec.ArtifactWhenOnSuccess,
							Untracked: true,
						},
					},
				},
				common.RunnerConfig{
					RunnerCredentials: common.RunnerCredentials{
						URL: "https://example.com",
					},
				},
			},
		},

		common.BuildStageUploadOnFailureArtifacts: {
			"don't skip if artifact has paths and URL defined": {
				spec.Job{
					Artifacts: spec.Artifacts{
						spec.Artifact{
							When:  spec.ArtifactWhenOnFailure,
							Paths: []string{"default"},
						},
					},
				},
				common.RunnerConfig{
					RunnerCredentials: common.RunnerCredentials{
						URL: "https://example.com",
					},
				},
			},
			"don't skip if artifact uses untracked files and URL defined": {
				spec.Job{
					Artifacts: spec.Artifacts{
						spec.Artifact{
							When:      spec.ArtifactWhenOnFailure,
							Untracked: true,
						},
					},
				},
				common.RunnerConfig{
					RunnerCredentials: common.RunnerCredentials{
						URL: "https://example.com",
					},
				},
			},
		},
	}

	shell := AbstractShell{}
	for stage, tests := range stageTests {
		t.Run(string(stage), func(t *testing.T) {
			for tn, tc := range tests {
				t.Run(tn, func(t *testing.T) {
					build := &common.Build{
						Job:    spec.Job{},
						Runner: &common.RunnerConfig{},
					}
					info := common.ShellScriptInfo{
						RunnerCommand: "gitlab-runner-helper",
						Build:         build,
					}

					// empty stages should always be skipped
					err := shell.writeScript(t.Context(), &BashWriter{}, stage, info)
					assert.ErrorIs(t, err, common.ErrSkipBuildStage)

					// stages with bare minimum requirements should not be skipped.
					build = &common.Build{
						Job:    tc.JobResponse,
						Runner: &tc.Runner,
					}
					info = common.ShellScriptInfo{
						RunnerCommand: "gitlab-runner-helper",
						Build:         build,
					}
					err = shell.writeScript(t.Context(), &BashWriter{}, stage, info)
					assert.NoError(t, err, "stage %v should not have been skipped", stage)
				})
			}
		})
	}
}

func TestAbstractShell_writeCleanupScript(t *testing.T) {
	testVar1 := "VAR_1"
	testVar2 := "VAR_2"
	testVar3 := "VAR_3"
	testVar4 := "VAR_4"

	testPath1 := "path/VAR_1_file"
	testPath3 := "path/VAR_3_file"

	someTrue, someFalse := true, false
	type executorName = string

	tests := map[executorName]map[string]struct {
		cleanGitConfig         *bool
		gitStrategy            string
		cloneURL               string
		shouldCleanGitConfig   bool
		shouldClearCredentials bool
	}{
		"shell": {
			"no clean-git-config set": {
				shouldCleanGitConfig: false,
			},
			"clean-git-config explicitly enabled": {
				cleanGitConfig:       &someTrue,
				shouldCleanGitConfig: true,
			},
			"clean-git-config explicitly disabled": {
				cleanGitConfig:       &someFalse,
				shouldCleanGitConfig: false,
			},
			"with clone URL": {
				cloneURL:               "https://test-hostname",
				shouldClearCredentials: true,
			},
		},
		"not-shell": {
			"no clean-git-config set": {
				shouldCleanGitConfig: true,
			},
			"no clean-git-config set, but git strategy is none": {
				shouldCleanGitConfig: false,
				gitStrategy:          "none",
			},
			"clean-git-config explicitly enabled": {
				cleanGitConfig:       &someTrue,
				gitStrategy:          "none",
				shouldCleanGitConfig: true,
			},
			"clean-git-config explicitly disabled": {
				cleanGitConfig:       &someFalse,
				shouldCleanGitConfig: false,
			},
			"with clone URL": {
				cloneURL:               "https://test-hostname",
				shouldCleanGitConfig:   true,
				shouldClearCredentials: true,
			},
		},
	}

	for executorName, testCases := range tests {
		t.Run("executor:"+executorName, func(t *testing.T) {
			for name, test := range testCases {
				t.Run(name, func(t *testing.T) {
					info := common.ShellScriptInfo{
						Build: &common.Build{
							Job: spec.Job{
								Variables: spec.Variables{
									{Key: testVar1, Value: "test", File: true},
									{Key: testVar2, Value: "test", File: false},
									{Key: testVar3, Value: "test", File: true},
									{Key: testVar4, Value: "test", File: false},
								},
							},
							Runner: &common.RunnerConfig{
								RunnerSettings: common.RunnerSettings{
									CleanGitConfig: test.cleanGitConfig,
									Executor:       executorName,
									CloneURL:       test.cloneURL,
									Environment:    []string{"GIT_STRATEGY=" + test.gitStrategy},
								},
							},
						},
					}

					mockShellWriter := NewMockShellWriter(t)

					// writeCleanupScript starts by re-exporting the job environment.
					mockShellWriter.On("Variable", mock.Anything)
					mockShellWriter.On("SourceEnv", "temp_env").Once()

					if test.shouldClearCredentials {
						expectClearGitCredentials(mockShellWriter, test.cloneURL)
					}

					// TmpFile("gitlab_runner_env") is called by writeExports and again for the RmFile.
					mockShellWriter.On("TmpFile", "gitlab_runner_env").Return("temp_env")
					mockShellWriter.On("RmFile", "temp_env").Once()

					mockShellWriter.On("TmpFile", "masking.db").Return("masking.db").Once()
					mockShellWriter.On("RmFile", "masking.db").Once()

					mockShellWriter.On("TmpFile", externalGitConfigFile).Return("some-ext-conf").Once()
					mockShellWriter.On("RmFile", "some-ext-conf").Once()

					mockShellWriter.On("TmpFile", globalGitConfigSeedFile).Return("some-global-seed").Once()
					mockShellWriter.On("RmFile", "some-global-seed").Once()

					// TmpFile(<file var>) is called by writeEnvExports (KEY=<path> export) and again for the RmFile.
					mockShellWriter.On("TmpFile", testVar1).Return(testPath1)
					mockShellWriter.On("RmFile", testPath1).Once()
					mockShellWriter.On("TmpFile", testVar3).Return(testPath3)
					mockShellWriter.On("RmFile", testPath3).Once()

					expectFileCleanup(mockShellWriter, ".git", false)

					if test.shouldCleanGitConfig {
						expectGitConfigCleanup(mockShellWriter, "", false)
					}

					mockShellWriter.On("RmFile", "/.gitlab-build-uid-gid").Once()
					mockShellWriter.On("Join", "", ".gitlab-build-uid-gid").Return("/.gitlab-build-uid-gid").Once()

					shell := new(AbstractShell)

					err := shell.writeCleanupScript(t.Context(), mockShellWriter, info)
					assert.NoError(t, err)
					mockShellWriter.AssertCalled(t, "Variable", spec.Variable{Key: "GIT_TERMINAL_PROMPT", Value: "0"})
					mockShellWriter.AssertCalled(t, "Variable", spec.Variable{Key: "GCM_INTERACTIVE", Value: "Never"})
				})
			}
		})
	}
}

func testGenerateArtifactsMetadataData() (common.ShellScriptInfo, []any) {
	info := common.ShellScriptInfo{
		Build: &common.Build{
			Job: spec.Job{
				Variables: spec.Variables{
					{Key: "CI_RUNNER_ID", Value: "1000"},
					{Key: "TEST_VARIABLE", Value: ""},
					{Key: "SLSA_PROVENANCE_SCHEMA_VERSION", Value: "v1"},
				},
				GitInfo: spec.GitInfo{
					RepoURL: "https://gitlab.com/my/repo.git",
					Sha:     "testsha",
				},
				JobInfo: spec.JobInfo{
					Name: "testjob",
				},
			},
			Runner: &common.RunnerConfig{
				Name: "testrunner",
				RunnerSettings: common.RunnerSettings{
					Executor: "testexecutor",
				},
			},
		},
	}

	parseRFC3339Mock := func(t string) bool {
		_, err := time.Parse(time.RFC3339, t)
		return err == nil
	}

	expected := []any{
		"--generate-artifacts-metadata",
		"--runner-id",
		"1000",
		"--repo-url",
		"https://gitlab.com/my/repo",
		"--repo-digest",
		"testsha",
		"--job-name",
		"testjob",
		"--executor-name",
		"testexecutor",
		"--runner-name",
		"testrunner",
		"--started-at",
		mock.MatchedBy(parseRFC3339Mock),
		"--ended-at",
		mock.MatchedBy(parseRFC3339Mock),
		"--schema-version",
		"v1",
		"--metadata-parameter",
		"CI_RUNNER_ID",
		"--metadata-parameter",
		"TEST_VARIABLE",
		"--metadata-parameter",
		"SLSA_PROVENANCE_SCHEMA_VERSION",
		"--metadata-parameter",
		"RUNNER_GENERATE_ARTIFACTS_METADATA",
	}

	return info, expected
}

func TestWriteUploadArtifactIncludesGenerateArtifactsMetadataArgs(t *testing.T) {
	info, expectedMetadataArgs := testGenerateArtifactsMetadataData()

	info.Build.Runner.URL = "testurl"
	info.Build.Token = "testtoken"
	info.Build.ID = 1000
	info.RunnerCommand = "testcommand"
	info.Build.Variables = append(
		info.Build.Variables,
		spec.Variable{Key: common.GenerateArtifactsMetadataVariable, Value: "true"},
	)

	uploaderArgs := []any{
		"artifacts-uploader",
		"--url",
		"testurl",
		"--token",
		"testtoken",
		"--id",
		"1000",
		"--timeout",
		"1h0m0s",
		"--response-header-timeout",
		"10m0s",
	}

	for _, f := range []spec.ArtifactFormat{
		spec.ArtifactFormatZip,
		spec.ArtifactFormatGzip,
		spec.ArtifactFormatRaw,
		spec.ArtifactFormatDefault,
	} {
		t.Run(string(f), func(t *testing.T) {
			args := []any{"testcommand"}
			args = append(args, uploaderArgs...)

			if f == spec.ArtifactFormatZip {
				args = append(args, expectedMetadataArgs...)
			}

			args = append(args, "--path", "testpath")

			if f != spec.ArtifactFormatDefault {
				args = append(args, "--artifact-format", string(f))
			}

			shellWriter := NewMockShellWriter(t)
			shellWriter.On("IfCmd", mock.Anything, mock.Anything).Once()
			shellWriter.On("Noticef", "Uploading artifacts...").Once()
			shellWriter.On("Command", args...).Once()
			shellWriter.On("Else").Once()
			shellWriter.On("Warningf", mock.Anything, mock.Anything, mock.Anything).Once()
			shellWriter.On("EndIf").Once()

			shell := &AbstractShell{}
			shell.writeUploadArtifact(shellWriter, info, spec.Artifact{
				Paths:  []string{"testpath"},
				Format: f,
			})
		})
	}
}

func BenchmarkScriptStage(b *testing.B) {
	stages := []common.BuildStage{
		common.BuildStagePrepare,
		common.BuildStageGetSources,
		common.BuildStageRestoreCache,
		common.BuildStageDownloadArtifacts,
		common.BuildStageAfterScript,
		common.BuildStageArchiveOnSuccessCache,
		common.BuildStageArchiveOnFailureCache,
		common.BuildStageUploadOnSuccessArtifacts,
		common.BuildStageUploadOnFailureArtifacts,
		common.BuildStageCleanup,
		common.BuildStage("step_release"),
	}

	shells := []common.Shell{
		&BashShell{Shell: "sh"},
		&BashShell{Shell: "bash"},
		&PowerShell{Shell: SNPwsh, EOL: "\n"},
		&PowerShell{Shell: SNPowershell, EOL: "\r\n"},
	}

	for _, shell := range shells {
		for _, stage := range stages {
			b.Run(fmt.Sprintf("%s-%s", shell.GetName(), stage), func(b *testing.B) {
				benchmarkScriptStage(b, shell, stage)
			})
		}
	}
}

func benchmarkScriptStage(b *testing.B, shell common.Shell, stage common.BuildStage) {
	info := common.ShellScriptInfo{
		RunnerCommand:  "runner-helper",
		PreBuildScript: "echo prebuild",
		Build: &common.Build{
			CacheDir: "cache",
			Runner: &common.RunnerConfig{
				RunnerCredentials: common.RunnerCredentials{
					URL: "https://example.com",
				},
				RunnerSettings: common.RunnerSettings{
					BuildsDir: "build",
					CacheDir:  "cache",
					Cache: &cacheconfig.Config{
						Type: "test",
					},
				},
			},
			Job: spec.Job{
				GitInfo: spec.GitInfo{
					Sha: "deadbeef",
				},
				Dependencies: []spec.Dependency{{
					ID: 1,
					ArtifactsFile: spec.DependencyArtifactsFile{
						Filename: "artifact.zip",
					},
				}},
				Artifacts: []spec.Artifact{
					{
						Name:  "artifact",
						Paths: []string{"*"},
						When:  spec.ArtifactWhenOnSuccess,
					},
					{
						Name:  "artifact",
						Paths: []string{"*"},
						When:  spec.ArtifactWhenOnFailure,
					},
				},
				Cache: []spec.Cache{
					{
						Key:    "cache",
						Paths:  []string{"*"},
						Policy: spec.CachePolicyPullPush,
						When:   spec.CacheWhenOnSuccess,
					},
					{
						Key:    "cache",
						Paths:  []string{"*"},
						Policy: spec.CachePolicyPullPush,
						When:   spec.CacheWhenOnFailure,
					},
				},
				Steps: spec.Steps{
					spec.Step{
						Name:   spec.StepNameScript,
						Script: spec.StepScript{"echo script"},
					},
					spec.Step{
						Name:   spec.StepNameAfterScript,
						Script: spec.StepScript{"echo after_script"},
					},
					spec.Step{
						Name:   "release",
						Script: spec.StepScript{"echo release"},
					},
					spec.Step{
						Name:   "a11y",
						Script: spec.StepScript{"echo a11y"},
					},
				},
				Variables: []spec.Variable{
					{
						Key:   "GIT_STRATEGY",
						Value: "fetch",
					},
					{
						Key:   "GIT_SUBMODULE_STRATEGY",
						Value: "normal",
					},
					{
						Key:   "file",
						Value: "value",
						File:  true,
					},
				},
			},
		},
		PostBuildScript: "echo postbuild",
	}

	b.ResetTimer()
	b.ReportAllocs()
	ctx := b.Context()

	for i := 0; i < b.N; i++ {
		script, err := shell.GenerateScript(ctx, stage, info)
		b.SetBytes(int64(len(script)))
		assert.NoError(b, err, stage)
	}
}

func expectSetupTemplate(shellWriter *MockShellWriter, dir string, withCredHelper bool, url string, insteadOfs ...[2]string) (string, []*mock.Call) {
	templateDir := "git-template-dir"
	config := path.Join(templateDir, "config")
	tmpDir := "git-temp-dir"
	extConfig := path.Join(tmpDir, "some-gitlab-runner.external.conf")

	calls := []*mock.Call{
		shellWriter.EXPECT().MkTmpDir("git-template").Return(templateDir).Once(),
		shellWriter.EXPECT().Join("git-template-dir", "config").Return(config).Once(),
		shellWriter.EXPECT().TmpFile(externalGitConfigFile).Return(extConfig).Once(),
		shellWriter.EXPECT().Command("git", "config", "--global", "--add", "safe.directory", dir).Maybe(),
		shellWriter.EXPECT().Command("git", "config", "-f", config, "init.defaultBranch", "none").Once(),
		shellWriter.EXPECT().Command("git", "config", "-f", config, "fetch.recurseSubmodules", "false").Once(),
		shellWriter.EXPECT().Command("git", "config", "-f", config, "credential.interactive", "never").Once(),
		shellWriter.EXPECT().Command("git", "config", "-f", mock.Anything, "gc.autoDetach", "false").Once(),
	}

	calls = append(calls,
		expectSetupExternalGitConfig(shellWriter, extConfig, withCredHelper, url, insteadOfs...)...,
	)

	calls = append(calls,
		expectIncludeExternalGitConfig(shellWriter, config, extConfig)...,
	)

	mock.InOrder(calls...)

	return templateDir, calls
}

// expectSetupGlobalGitConfigSeed pins the seed file writes: a fresh file, the
// user's global config ($HOME/.gitconfig and default XDG) each chained behind
// a readability guard, and the per-job extConfigFile unconditionally.
func expectSetupGlobalGitConfigSeed(w *MockShellWriter, seedFile, extConfigFile string) {
	w.EXPECT().TmpFile(globalGitConfigSeedFile).Return(seedFile).Once()
	w.EXPECT().RmFile(seedFile).Once()
	mock.InOrder(
		w.EXPECT().IfFileReadable("$HOME/.gitconfig").Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", "$HOME/.gitconfig").Once(),
		w.EXPECT().EndIf().Once(),
		w.EXPECT().IfFileReadable("$HOME/.config/git/config").Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", "$HOME/.config/git/config").Once(),
		w.EXPECT().EndIf().Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", extConfigFile).Once(),
	)
}

// expectExportGitConfigGlobal pins the per-stage GIT_CONFIG_GLOBAL export
// emitted by writeExports when FF_GIT_URLS_WITHOUT_TOKENS=true.
func expectExportGitConfigGlobal(w *MockShellWriter, seedFile string) {
	w.EXPECT().TmpFile(globalGitConfigSeedFile).Return(seedFile).Once()
	w.EXPECT().ExportRaw("GIT_CONFIG_GLOBAL", seedFile).Once()
}

// expectSetupCredHelperOnly pins the minimal extConfigFile write performed
// when GIT_STRATEGY is none or empty under FF_GIT_URLS_WITHOUT_TOKENS=true.
// The full setupExternalGitConfig path is skipped in that case, but the
// credential helper must still exist so the seed file's include chain has
// something to resolve.
func expectSetupCredHelperOnly(w *MockShellWriter, extConfigFile, host string) {
	w.EXPECT().RmFile(extConfigFile).Once()
	w.EXPECT().SetupGitCredHelper(extConfigFile, "credential."+host, "gitlab-ci-token").Once()
}

func expectIncludeExternalGitConfig(w *MockShellWriter, target, toInclude string) []*mock.Call {
	pattern := regexp.QuoteMeta(filepath.Base(filepath.ToSlash(toInclude))) + "$"
	calls := []*mock.Call{
		w.EXPECT().CommandArgExpand("git", "config", "--file", target, "--replace-all", "include.path", toInclude, pattern).Once(),
		w.EXPECT().ExportRaw("GLR_EXT_GIT_CONFIG_PATH", mock.Anything).Once(),
	}
	return calls
}

func expectSetupExistingRepoConfig(w *MockShellWriter, extConfigFile string) []*mock.Call {
	gitConfigFile := path.Join(gitDir, "config")
	baseName := path.Base(helpers.ToSlash(externalGitConfigFile))
	pattern := regexp.QuoteMeta(baseName) + "$"

	calls := []*mock.Call{
		w.EXPECT().Join(gitDir, "config").Return(gitConfigFile).Once(),
		w.EXPECT().EnvVariableKey(envVarExternalGitConfigFile).Return(extConfigFile).Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", gitConfigFile, "--replace-all", "include.path", extConfigFile, pattern).Once(),
	}

	return calls
}

func expectSetupExternalGitConfig(w *MockShellWriter, extConfFile string, withCredHelper bool, url string, insteadOfs ...[2]string) []*mock.Call {
	calls := []*mock.Call{
		w.EXPECT().RmFile(extConfFile).Once(),

		w.EXPECT().CommandArgExpand("git", "config", "-f", extConfFile, "transfer.bundleURI", "true").Maybe(),
		w.EXPECT().CommandArgExpand("git", "config", "-f", extConfFile, "fetch.uriProtocols", "https").Maybe(),
		w.EXPECT().CommandArgExpand("git", "config", "-f", extConfFile, "http.extraHeader", "X-Gitaly-Correlation-ID: foobar").Maybe(),
		w.EXPECT().Noticef("Gitaly correlation ID: %s", "foobar").Maybe(),
	}

	for _, io := range insteadOfs {
		orgURL := io[1]
		replace := fmt.Sprintf("url.%s.insteadOf", io[0])
		pattern := "^" + regexp.QuoteMeta(orgURL) + "$"
		calls = append(calls,
			w.EXPECT().CommandArgExpand("git", "config", "--file", extConfFile, "--replace-all", replace, orgURL, pattern).Once(),
		)
	}

	if withCredHelper {
		calls = append(calls,
			w.EXPECT().SetupGitCredHelper(extConfFile, "credential."+url, "gitlab-ci-token").Once(),
		)
	}

	return calls
}

func expectFileCleanup(shellWriter *MockShellWriter, dir string, withSubmodules bool) {
	shellWriter.EXPECT().RmFile(dir + "/hooks/post-checkout").Once()

	if withSubmodules {
		shellWriter.EXPECT().RmFilesRecursive(dir+"/modules", "post-checkout").Once()
	}

	shellWriter.EXPECT().RmFilesRecursive(dir, "*.lock").Once()
}

func expectClearGitCredentials(shellWriter *MockShellWriter, remoteHost string) {
	shellWriter.EXPECT().CommandWithStdin(
		true,
		"url="+remoteHost+"\nusername=gitlab-ci-token",
		"git", "-c", "credential.interactive=never", "credential", "reject",
	).Once()
}

func TestAbstractShell_writeGitCleanup(t *testing.T) {
	v := common.AppVersion
	userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)
	submoduleStrategies := map[common.SubmoduleStrategy]bool{
		common.SubmoduleNone:      false,
		common.SubmoduleNormal:    true,
		common.SubmoduleRecursive: true,
		common.SubmoduleInvalid:   false,
	}
	cleanGitConfigs := map[string]struct {
		configValue                 *bool
		expectGitConfigsToBeCleaned bool
	}{
		"<nil>": {
			expectGitConfigsToBeCleaned: true,
		},
		"enabled": {
			configValue:                 &[]bool{true}[0],
			expectGitConfigsToBeCleaned: true,
		},
		"disabled": {
			configValue:                 &[]bool{false}[0],
			expectGitConfigsToBeCleaned: false,
		},
	}

	expectedInsteadOfs := func(useTokenFromEnv bool) [][2]string {
		if useTokenFromEnv {
			return nil
		}
		return [][2]string{
			{"https://foo:bar@repo-url/some/repo", "https://repo-url/some/repo"},
		}
	}

	for name, cleanGitConfig := range cleanGitConfigs {
		t.Run("cleanGitConfig:"+name, func(t *testing.T) {
			for submoduleStrategy, expectSubmoduleCleanupCalls := range submoduleStrategies {
				t.Run("submoduleStrategy:"+string(submoduleStrategy), func(t *testing.T) {
					for _, gitURLsWithoutTokens := range []bool{true, false} {
						t.Run(fmt.Sprintf("%s:%t", featureflags.GitURLsWithoutTokens, gitURLsWithoutTokens), func(t *testing.T) {
							shell := new(AbstractShell)

							info := common.ShellScriptInfo{
								Build: &common.Build{
									Job: spec.Job{
										Variables: spec.Variables{
											{Key: "GIT_STRATEGY", Value: "fetch"},
											{Key: "GIT_SUBMODULE_STRATEGY", Value: string(submoduleStrategy)},
											{Key: featureflags.GitURLsWithoutTokens, Value: fmt.Sprint(gitURLsWithoutTokens)},
										},
										GitInfo: spec.GitInfo{
											RepoURL: "https://foo:bar@repo-url/some/repo",
										},
										JobRequestCorrelationID: "foobar",
									},
									Runner: &common.RunnerConfig{
										RunnerSettings: common.RunnerSettings{
											CleanGitConfig: cleanGitConfig.configValue,
										},
									},
								},
							}

							// ensure the cleanup is called at the beginning, from handleGetSourcesStrategy
							t.Run("handleGetSourcesStrategy", func(t *testing.T) {
								sw := NewMockShellWriter(t)

								// ---- from handleGetSourcesStrategy
								expectFileCleanup(sw, ".git", expectSubmoduleCleanupCalls)

								templateDir, templateSetupCommands := expectSetupTemplate(sw, "", gitURLsWithoutTokens, "https://repo-url", expectedInsteadOfs(gitURLsWithoutTokens)...)

								if cleanGitConfig.expectGitConfigsToBeCleaned {
									cleanupCommands := expectGitConfigCleanup(sw, "", expectSubmoduleCleanupCalls)
									// Ensure, cleanup happens before template dir setup
									mock.InOrder(slices.Concat(cleanupCommands, templateSetupCommands)...)
								}

								// ---- from writeRefspecFetchCmd
								sw.EXPECT().Noticef("Fetching changes...").Once()

								gitInit := sw.EXPECT().Command("git", "init", "", "--template", templateDir).Once()
								if cleanGitConfig.expectGitConfigsToBeCleaned {
									// a missing HEAD makes git init probe the settings that were removed with the config
									mock.InOrder(append(expectGitHeadRemoval(sw, ""), gitInit)...)
								}
								sw.EXPECT().Cd("").Once()

								sw.EXPECT().IfCmd("git", "remote", "add", "origin", "https://repo-url/some/repo")
								sw.EXPECT().Noticef("Created fresh repository.").Once()
								sw.EXPECT().Else().Once()
								sw.EXPECT().Command("git", "remote", "set-url", "origin", "https://repo-url/some/repo").Once()
								// For existing repositories, include external git config
								extConfigFile := path.Join("git-temp-dir", "some-gitlab-runner.external.conf")
								expectSetupExistingRepoConfig(sw, extConfigFile)
								sw.EXPECT().EndIf().Once()

								sw.EXPECT().IfFile(".git/shallow").Once()
								sw.EXPECT().Command("git", "-c", userAgent, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet", "--unshallow").Once()
								sw.EXPECT().Else().Once()
								sw.EXPECT().Command("git", "-c", userAgent, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet").Once()
								sw.EXPECT().EndIf().Once()

								err := shell.handleGetSourcesStrategy(sw, info)
								assert.NoError(t, err)
							})

							// ensure the cleanup is also called at the end, from writeCleanupScript
							t.Run("writeCleanupScript", func(t *testing.T) {
								sw := NewMockShellWriter(t)

								// writeCleanupScript re-exports the job env, then emits the credential erase.
								sw.EXPECT().Variable(mock.Anything)
								sw.EXPECT().SourceEnv("someRunnerEnv").Once()
								if gitURLsWithoutTokens {
									sw.EXPECT().ExportRaw("GIT_CONFIG_GLOBAL", "some-global-seed").Once()
								}
								expectClearGitCredentials(sw, "https://repo-url")

								sw.EXPECT().TmpFile("masking.db").Return("masking.db").Once()
								sw.EXPECT().RmFile("masking.db").Once()

								sw.EXPECT().TmpFile(externalGitConfigFile).Return("some-ext-conf").Once()
								sw.EXPECT().RmFile("some-ext-conf").Once()

								sw.EXPECT().TmpFile(globalGitConfigSeedFile).Return("some-global-seed")
								sw.EXPECT().RmFile("some-global-seed").Once()

								sw.EXPECT().TmpFile("gitlab_runner_env").Return("someRunnerEnv")
								sw.EXPECT().RmFile("someRunnerEnv").Once()

								expectFileCleanup(sw, ".git", expectSubmoduleCleanupCalls)
								if cleanGitConfig.expectGitConfigsToBeCleaned {
									expectGitConfigCleanup(sw, "", expectSubmoduleCleanupCalls)
								}

								sw.EXPECT().RmFile("/.gitlab-build-uid-gid").Once()
								sw.EXPECT().Join("", ".gitlab-build-uid-gid").Return("/.gitlab-build-uid-gid").Once()

								err := shell.writeCleanupScript(t.Context(), sw, info)
								assert.NoError(t, err)
							})
						})
					}
				})
			}
		})
	}
}

func TestNewCacheConfig(t *testing.T) {
	const (
		fallback = "__fallback__"
		windows  = "windows"
	)

	tests := map[string]struct {
		userKey  string
		buildDir string
		cacheDir string
		ffs      map[string]bool
		jobName  string
		gitRef   string
		vars     spec.Variables

		expectedErrorMsg    string
		expectedCacheConfig map[string]cacheConfig
		expectedWarning     string
	}{
		"no cache dir": {
			expectedErrorMsg: "unset cache directory",
		},
		"empty cache key": {
			cacheDir:         "/some/cache/dir",
			expectedErrorMsg: "empty cache key",
		},
		"not able to resolve cache dir": {
			cacheDir:         "/caches",
			jobName:          "some-job-name",
			expectedErrorMsg: "inability to make the cache file path relative to the build directory",
		},
		"hashed, key from job": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			jobName:  "some-job",
			gitRef:   "some-ref",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some-job/some-ref",
					HashedKey:            "d03a852ba491ba611e907b1ef60ad5c4516a05b8f3aae6abb77f42bc60325aed",
					ArchiveFile:          "../../cache/dir/d03a852ba491ba611e907b1ef60ad5c4516a05b8f3aae6abb77f42bc60325aed/cache.zip",
					AlternateArchiveFile: "../../cache/dir/some-job/some-ref/cache.zip",
					AlternateKey:         "some-job/some-ref",
				},
				windows: {
					HumanKey:             "some-job/some-ref",
					HashedKey:            "d03a852ba491ba611e907b1ef60ad5c4516a05b8f3aae6abb77f42bc60325aed",
					ArchiveFile:          "..\\..\\cache\\dir\\d03a852ba491ba611e907b1ef60ad5c4516a05b8f3aae6abb77f42bc60325aed\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\some-job\\some-ref\\cache.zip",
					AlternateKey:         "some-job/some-ref",
				},
			},
		},
		"hashed, key from user": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "some/user/key",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some/user/key",
					HashedKey:            "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
					ArchiveFile:          "../../cache/dir/7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917/cache.zip",
					AlternateArchiveFile: "../../cache/dir/some/user/key/cache.zip",
					AlternateKey:         "some/user/key",
				},
				windows: {
					HumanKey:             "some/user/key",
					HashedKey:            "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
					ArchiveFile:          "..\\..\\cache\\dir\\7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\some\\user\\key\\cache.zip",
					AlternateKey:         "some/user/key",
				},
			},
		},
		"hasehd, with powershell path resolver enabled": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "some/user/key",
			ffs: map[string]bool{
				featureflags.UsePowershellPathResolver: true,
				featureflags.HashCacheKeys:             true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some/user/key",
					HashedKey:            "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
					ArchiveFile:          "/some/cache/dir/7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917/cache.zip",
					AlternateArchiveFile: "/some/cache/dir/some/user/key/cache.zip",
					AlternateKey:         "some/user/key",
				},
			},
		},
		"unhashed": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "some/user/key",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: false,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some/user/key",
					HashedKey:            "some/user/key",
					ArchiveFile:          "../../cache/dir/some/user/key/cache.zip",
					AlternateArchiveFile: "../../cache/dir/7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917/cache.zip",
					AlternateKey:         "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
				},
				windows: {
					HumanKey:             "some/user/key",
					HashedKey:            "some/user/key",
					ArchiveFile:          "..\\..\\cache\\dir\\some\\user\\key\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917\\cache.zip",
					AlternateKey:         "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
				},
			},
		},
		"unhashed, and key sanitized": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "some%2fuser%2Fkey",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: false,
			},
			expectedWarning: `cache key "some%2fuser%2Fkey" sanitized to "some/user/key"`,
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some/user/key",
					HashedKey:            "some/user/key",
					ArchiveFile:          "../../cache/dir/some/user/key/cache.zip",
					AlternateArchiveFile: "../../cache/dir/7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917/cache.zip",
					AlternateKey:         "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
				},
				windows: {
					HumanKey:             "some/user/key",
					HashedKey:            "some/user/key",
					ArchiveFile:          "..\\..\\cache\\dir\\some\\user\\key\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917\\cache.zip",
					AlternateKey:         "7f6da050858a8c8767cddbfdf331cbe3a0269abba1fc11fd3fa381b8851b7917",
				},
			},
		},
		"unhashed, and sanitizing failure": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "/",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: false,
			},
			expectedWarning:  `cache key "/" could not be sanitized`,
			expectedErrorMsg: "empty cache key",
		},
		"hashed, user key is expanded": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "${foo}/${bar}/baz",
			vars: spec.Variables{
				{Key: "foo", Value: "someFoo"},
				{Key: "bar", Value: "someBar"},
			},
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "someFoo/someBar/baz",
					HashedKey:            "78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb",
					ArchiveFile:          "../../cache/dir/78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb/cache.zip",
					AlternateArchiveFile: "../../cache/dir/someFoo/someBar/baz/cache.zip",
					AlternateKey:         "someFoo/someBar/baz",
				},
				windows: {
					HumanKey:             "someFoo/someBar/baz",
					HashedKey:            "78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb",
					ArchiveFile:          "..\\..\\cache\\dir\\78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\someFoo\\someBar\\baz\\cache.zip",
					AlternateKey:         "someFoo/someBar/baz",
				},
			},
		},
		"unhashed, user key is expanded": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "${foo}/${bar}/baz",
			vars: spec.Variables{
				{Key: "foo", Value: "someFoo"},
				{Key: "bar", Value: "someBar"},
			},
			ffs: map[string]bool{
				featureflags.HashCacheKeys: false,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "someFoo/someBar/baz",
					HashedKey:            "someFoo/someBar/baz",
					ArchiveFile:          "../../cache/dir/someFoo/someBar/baz/cache.zip",
					AlternateArchiveFile: "../../cache/dir/78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb/cache.zip",
					AlternateKey:         "78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb",
				},
				windows: {
					HumanKey:             "someFoo/someBar/baz",
					HashedKey:            "someFoo/someBar/baz",
					ArchiveFile:          "..\\..\\cache\\dir\\someFoo\\someBar\\baz\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb\\cache.zip",
					AlternateKey:         "78c3e86b9d11a834cb5fe576456a2790c90c6068ef9907415873f1a9bd1b87bb",
				},
			},
		},
		"hashed, alternate of traversal key stays in cache dir": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "../../group-b/project-b/main",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "../../group-b/project-b/main",
					HashedKey:            "98e65c9e096e82785cf3cfe09c00c0f4e0930fabe042436dc507af1f9d8168cb",
					ArchiveFile:          "../../cache/dir/98e65c9e096e82785cf3cfe09c00c0f4e0930fabe042436dc507af1f9d8168cb/cache.zip",
					AlternateArchiveFile: "../../cache/dir/group-b/project-b/main/cache.zip",
					AlternateKey:         "group-b/project-b/main",
				},
				windows: {
					HumanKey:             "../../group-b/project-b/main",
					HashedKey:            "98e65c9e096e82785cf3cfe09c00c0f4e0930fabe042436dc507af1f9d8168cb",
					ArchiveFile:          "..\\..\\cache\\dir\\98e65c9e096e82785cf3cfe09c00c0f4e0930fabe042436dc507af1f9d8168cb\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\group-b\\project-b\\main\\cache.zip",
					AlternateKey:         "group-b/project-b/main",
				},
			},
		},
		"hashed, alternate uses sanitized key": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "some%2fuser%2Fkey",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "some%2fuser%2Fkey",
					HashedKey:            "321825c6157b0336c20326d44f150724f520933be34516c602f3af52adafc01b",
					ArchiveFile:          "../../cache/dir/321825c6157b0336c20326d44f150724f520933be34516c602f3af52adafc01b/cache.zip",
					AlternateArchiveFile: "../../cache/dir/some/user/key/cache.zip",
					AlternateKey:         "some/user/key",
				},
				windows: {
					HumanKey:             "some%2fuser%2Fkey",
					HashedKey:            "321825c6157b0336c20326d44f150724f520933be34516c602f3af52adafc01b",
					ArchiveFile:          "..\\..\\cache\\dir\\321825c6157b0336c20326d44f150724f520933be34516c602f3af52adafc01b\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\some\\user\\key\\cache.zip",
					AlternateKey:         "some/user/key",
				},
			},
		},
		"hashed, unsanitizable key falls back to primary as alternate": {
			cacheDir: "/some/cache/dir",
			buildDir: "/some/build/dir",
			userKey:  "/",
			ffs: map[string]bool{
				featureflags.HashCacheKeys: true,
			},
			expectedCacheConfig: map[string]cacheConfig{
				fallback: {
					HumanKey:             "/",
					HashedKey:            "8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1",
					ArchiveFile:          "../../cache/dir/8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1/cache.zip",
					AlternateArchiveFile: "../../cache/dir/8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1/cache.zip",
					AlternateKey:         "8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1",
				},
				windows: {
					HumanKey:             "/",
					HashedKey:            "8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1",
					ArchiveFile:          "..\\..\\cache\\dir\\8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1\\cache.zip",
					AlternateArchiveFile: "..\\..\\cache\\dir\\8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1\\cache.zip",
					AlternateKey:         "8a5edab282632443219e051e4ade2d1d5bbc671c781051bf1437897cbdfea0f1",
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			build := &common.Build{
				Job: spec.Job{
					Variables: test.vars,
					JobInfo: spec.JobInfo{
						Name: test.jobName,
					},
					GitInfo: spec.GitInfo{
						Ref: test.gitRef,
					},
				},
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: test.ffs,
					},
				},
				CacheDir: test.cacheDir,
				BuildDir: test.buildDir,
			}

			actualCacheConfig, warning, err := newCacheConfig(build, test.userKey)

			assert.Equal(t, test.expectedWarning, warning)

			if e := test.expectedErrorMsg; e != "" {
				require.ErrorContains(t, err, e)
				return
			}

			require.NoError(t, err)

			expectedCacheConfig := cmp.Or(
				test.expectedCacheConfig[runtime.GOOS],
				test.expectedCacheConfig[fallback],
			)

			assert.Equal(t, expectedCacheConfig, *actualCacheConfig)
		})
	}
}

func TestNewCacheConfig_KeyChecksApplyToAlternateKey(t *testing.T) {
	blockProtected := func(key string) bool {
		return !strings.HasSuffix(strings.TrimRight(key, ". "), "-protected")
	}

	tests := map[string]struct {
		key         string
		wantBlocked bool
	}{
		"plain key":                  {key: "main"},
		"reserved suffix":            {key: "main-protected", wantBlocked: true},
		"encoded trailing separator": {key: "main-protected%2f", wantBlocked: true},
		"trailing separator":         {key: "main-protected/", wantBlocked: true},
		"trailing backslash":         {key: `main-protected\`, wantBlocked: true},
		"trailing dot segment":       {key: "main-protected/.", wantBlocked: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			build := &common.Build{
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: map[string]bool{featureflags.HashCacheKeys: true},
					},
				},
				CacheDir: "/some/cache/dir",
				BuildDir: "/some/build/dir",
			}

			cc, _, err := newCacheConfig(build, tc.key, blockProtected)
			require.NoError(t, err)
			if tc.wantBlocked {
				assert.Nil(t, cc)
				return
			}
			assert.NotNil(t, cc)
		})
	}
}

func TestNewCacheConfig_HashedObjectNameInAlternateKey(t *testing.T) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("main-protected")))

	// With hashing enabled, the raw key is used only hashed, but its sanitized form becomes the unhashed alternate.
	// These raw keys are not shaped like a hashed object name, but their sanitized forms are.
	tests := map[string]string{
		"encoded separator": hash[:2] + "%2f" + hash,
		"backslash":         hash[:2] + `\` + hash,
		"dot segment":       "./" + hash,
		"traversal":         "x/../" + hash[:2] + "/" + hash,
		"trailing slash":    hash + "/",
	}

	for name, key := range tests {
		t.Run(name, func(t *testing.T) {
			require.False(t, cachekey.IsHashedObjectName(key), "raw key must not match for this test to be meaningful")

			build := &common.Build{
				Runner: &common.RunnerConfig{
					RunnerSettings: common.RunnerSettings{
						FeatureFlags: map[string]bool{featureflags.HashCacheKeys: true},
					},
				},
				CacheDir: "/some/cache/dir",
				BuildDir: "/some/build/dir",
			}

			notHashedObjectName := func(key string) bool { return !cachekey.IsHashedObjectName(key) }
			cc, _, err := newCacheConfig(build, key, notHashedObjectName)
			require.NoError(t, err)
			assert.Nil(t, cc)
		})
	}
}

func TestNewCacheConfig_TrimmedTraversalKeepsCheckedKey(t *testing.T) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("main-protected")))
	blockProtected := func(key string) bool {
		return !strings.HasSuffix(strings.TrimRight(key, ". "), "-protected") && !cachekey.IsHashedObjectName(key)
	}

	// Trimming trailing whitespace used to run after traversals were resolved, so these keys passed the checks with
	// a live ".." and then resolved to the protected cache when joined onto the cache directory. Now the checked key
	// is the one used as a path.
	tests := map[string]struct {
		key          string
		wantUnhashed string
	}{
		"trailing space":           {key: "main-protected/x/.. ", wantUnhashed: "main-protected/x"},
		"trailing space and slash": {key: "main-protected/x/..  /", wantUnhashed: "main-protected/x"},
		"trailing tab after dot":   {key: "main-protected/x/.\t", wantUnhashed: "main-protected/x"},
		"sharded hashed object":    {key: hash[:2] + "/" + hash + "/x/.. ", wantUnhashed: hash[:2] + "/" + hash + "/x"},
	}

	for name, tc := range tests {
		for _, hashEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/hash=%t", name, hashEnabled), func(t *testing.T) {
				build := &common.Build{
					Runner: &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.HashCacheKeys:             hashEnabled,
								featureflags.UsePowershellPathResolver: true,
							},
						},
					},
					CacheDir: "/some/cache/dir",
					BuildDir: "/some/build/dir",
				}

				cc, _, err := newCacheConfig(build, tc.key, blockProtected)
				require.NoError(t, err)
				require.NotNil(t, cc)

				unhashedArchive := cc.AlternateArchiveFile
				if !hashEnabled {
					unhashedArchive = cc.ArchiveFile
				}
				assert.Equal(t, path.Join(build.CacheDir, tc.wantUnhashed, "cache.zip"), unhashedArchive)
			})
		}
	}
}

func TestGetArchivePath_OutsideCacheDir(t *testing.T) {
	build := &common.Build{
		Runner:   &common.RunnerConfig{},
		CacheDir: "/cache/group-a/project-a",
		BuildDir: "/builds/group-a/project-a",
	}

	tests := map[string]struct {
		key     string
		wantErr bool
	}{
		"plain key":               {key: "abc123"},
		"nested key":              {key: "group-b/project-b/main"},
		"dot dot prefix in name":  {key: "..foo"},
		"traversal to sibling":    {key: "../../group-b/project-b/main", wantErr: true},
		"traversal to parent":     {key: "../..", wantErr: true},
		"traversal after segment": {key: "foo/../../bar", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := getArchivePath(build, tc.key)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestSetupExternalConfigFile(t *testing.T) {
	const (
		token             = "some-token"
		urlsWithoutTokens = true
		urlsWithTokens    = false
	)

	tests := []struct {
		name           string
		cloneURL       string
		credentialsURL string
		gitRepoURL     string
		forceHttps     bool
		serverHost     string
		sshHost        string
		sshPort        string

		expectedRemoteURL  string
		expectedInsteadOfs map[bool][][2]string
		expectedError      bool
	}{
		{
			name:              "default",
			gitRepoURL:        "https://some.gitlab.url/project/repo.git",
			expectedRemoteURL: "https://some.gitlab.url/project/repo.git",
		},
		{
			name:              "with clone URL",
			gitRepoURL:        "https://some.gitlab.com/project/repo",
			cloneURL:          "https://some.clone.url",
			expectedRemoteURL: "https://some.clone.url/project/repo.git",
			expectedInsteadOfs: map[bool][][2]string{
				urlsWithTokens: {
					{"https://gitlab-ci-token:some-token@some.clone.url/project/repo.git", "https://some.clone.url/project/repo.git"},
					{"https://gitlab-ci-token:some-token@some.clone.url", "https://some.clone.url"},
					// RepoURL base is added by build_url_helper, but de-duplicated in setupExternalGitConfig
					// since it's different from the clone URL base
					{"https://gitlab-ci-token:some-token@some.gitlab.com", "https://some.gitlab.com"},
				},
			},
		},
		{
			name:              "with cred URL",
			gitRepoURL:        "https://some.gitlab.url/project/repo.git",
			credentialsURL:    "https://some.cred.url",
			forceHttps:        true,
			serverHost:        "some.server.host",
			expectedRemoteURL: "https://some.gitlab.url/project/repo.git",
			expectedInsteadOfs: map[bool][][2]string{
				urlsWithTokens: {
					{"https://gitlab-ci-token:some-token@some.cred.url", "https://some.cred.url"},
					{"https://gitlab-ci-token:some-token@some.cred.url/", "git@some.server.host:"},
					{"https://gitlab-ci-token:some-token@some.cred.url", "ssh://git@some.server.host"},
					// RepoURL base is added by build_url_helper, but de-duplicated in setupExternalGitConfig
					// since it's different from the cred URL base
					{"https://gitlab-ci-token:some-token@some.gitlab.url", "https://some.gitlab.url"},
				},
				urlsWithoutTokens: {
					{"https://some.cred.url/", "git@some.server.host:"},
					{"https://some.cred.url", "ssh://git@some.server.host"},
				},
			},
		},
		{
			name:              "with clone URL and force HTTPS",
			gitRepoURL:        "https://some.gitlab.com/project/repo",
			cloneURL:          "https://some.clone.url",
			forceHttps:        true,
			serverHost:        "some.server.host",
			expectedRemoteURL: "https://some.clone.url/project/repo.git",
			expectedInsteadOfs: map[bool][][2]string{
				urlsWithTokens: {
					{"https://gitlab-ci-token:some-token@some.clone.url/project/repo.git", "https://some.clone.url/project/repo.git"},
					{"https://gitlab-ci-token:some-token@some.clone.url", "https://some.clone.url"},
					{"https://gitlab-ci-token:some-token@some.clone.url/", "git@some.server.host:"},
					{"https://gitlab-ci-token:some-token@some.clone.url", "ssh://git@some.server.host"},
					{"https://gitlab-ci-token:some-token@some.gitlab.com", "https://some.gitlab.com"},
				},
				urlsWithoutTokens: {
					{"https://some.clone.url/", "git@some.server.host:"},
					{"https://some.clone.url", "ssh://git@some.server.host"},
				},
			},
		},
		{
			name:              "with clone URL, force HTTPS, and ssh host&port",
			gitRepoURL:        "https://some.gitlab.com/project/repo",
			cloneURL:          "https://some.clone.url",
			forceHttps:        true,
			sshHost:           "some.ssh.server",
			sshPort:           "4444",
			expectedRemoteURL: "https://some.clone.url/project/repo.git",
			expectedInsteadOfs: map[bool][][2]string{
				urlsWithTokens: {
					{"https://gitlab-ci-token:some-token@some.clone.url/project/repo.git", "https://some.clone.url/project/repo.git"},
					{"https://gitlab-ci-token:some-token@some.clone.url", "https://some.clone.url"},
					{"https://gitlab-ci-token:some-token@some.clone.url", "ssh://git@some.ssh.server:4444"},
					{"https://gitlab-ci-token:some-token@some.gitlab.com", "https://some.gitlab.com"},
				},
				urlsWithoutTokens: {
					{"https://some.clone.url", "ssh://git@some.ssh.server:4444"},
				},
			},
		},
		{
			name:              "with bad repo URL",
			gitRepoURL:        "https://[invalid/",
			expectedRemoteURL: "https://some.clone.url/.git",
			expectedError:     true,
		},
	}

	for _, gitURLsWithoutTokens := range []bool{true, false} {
		t.Run(fmt.Sprintf("%s:%t", featureflags.GitURLsWithoutTokens, gitURLsWithoutTokens), func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					shell := AbstractShell{}

					build := &common.Build{Runner: &common.RunnerConfig{}}
					build.Token = token

					build.Runner.CloneURL = test.cloneURL
					build.Runner.RunnerCredentials.URL = test.credentialsURL
					build.GitInfo.RepoURL = test.gitRepoURL
					build.JobRequestCorrelationID = "foobar"

					repoURL, err := url.Parse(test.gitRepoURL)

					if !test.expectedError {
						require.NoError(t, err, "parsing repo URL")
						projectPath, _ := strings.CutSuffix(repoURL.Path, ".git")
						build.Variables.Set(spec.Variable{Key: "CI_PROJECT_PATH", Value: projectPath})
					}
					if test.forceHttps {
						build.Variables.Set(spec.Variable{Key: "GIT_SUBMODULE_FORCE_HTTPS", Value: "true"})
					}
					if h := test.serverHost; h != "" {
						build.Variables.Set(spec.Variable{Key: "CI_SERVER_HOST", Value: h})
					}
					if h := test.sshHost; h != "" {
						build.Variables.Set(spec.Variable{Key: "CI_SERVER_SHELL_SSH_HOST", Value: h})
					}
					if p := test.sshPort; p != "" {
						build.Variables.Set(spec.Variable{Key: "CI_SERVER_SHELL_SSH_PORT", Value: p})
					}

					build.Runner.FeatureFlags = map[string]bool{
						featureflags.GitURLsWithoutTokens: gitURLsWithoutTokens,
					}

					w := NewMockShellWriter(t)

					extConfigFile := "some/ext/config/file"
					expectedHost := func(full string) string {
						u, err := url.Parse(full)
						require.NoError(t, err)
						return url_helpers.OnlySchemeAndHost(u).String()
					}(test.expectedRemoteURL)
					expectCredHelper := gitURLsWithoutTokens
					if test.expectedError {
						expectCredHelper = false
					}
					expectSetupExternalGitConfig(w, extConfigFile, expectCredHelper, expectedHost, test.expectedInsteadOfs[gitURLsWithoutTokens]...)

					remoteURL, err := shell.setupExternalGitConfig(w, build, extConfigFile)
					if test.expectedError {
						assert.Error(t, err)
					} else {
						assert.NoError(t, err)
						assert.Equal(t, test.expectedRemoteURL, remoteURL)
					}
				})
			}
		})
	}
}

// TestSetupExternalGitConfig_URIs pins the two URI-related git config writes
// to what gates them (FF_USE_GIT_BUNDLE_URIS and the use_git_packfile_uris
// runner setting), and to their defaults.
// The shared expectSetupExternalGitConfig helper registers both as .Maybe(),
// which passes whether or not the line is emitted, so the gating itself
// is asserted here instead.
func TestSetupExternalGitConfig_URIs(t *testing.T) {
	const extConfigFile = "some/ext/config/file"

	tests := map[string]struct {
		bundleURIs   bool
		packfileURIs bool
		// useDefaults leaves both the bundle URI flag and the packfile URI
		// setting unset, so the flag's DefaultValue in
		// helpers/featureflags/flags.go and the setting's nil handling decide.
		// This row fails if either default is flipped without updating it.
		useDefaults bool
	}{
		"both off":      {bundleURIs: false, packfileURIs: false},
		"bundle only":   {bundleURIs: true, packfileURIs: false},
		"packfile only": {bundleURIs: false, packfileURIs: true},
		"both on":       {bundleURIs: true, packfileURIs: true},
		"defaults": {
			useDefaults:  true,
			bundleURIs:   true,
			packfileURIs: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{Runner: &common.RunnerConfig{}}
			build.GitInfo.RepoURL = "https://gitlab.example.com/group/project.git"
			// Both flags below are pinned rather than left to their defaults so
			// this fixture's scope can't shift under an unrelated default flip:
			// UseGitalyCorrelationId would add an http.extraHeader write, and
			// GitURLsWithoutTokens a credential helper. With those off, a repo
			// URL carrying no credentials, and no insteadOfs configured, RmFile
			// plus the URI writes are everything this path emits.
			build.Runner.FeatureFlags = map[string]bool{
				featureflags.UseGitalyCorrelationId: false,
				featureflags.GitURLsWithoutTokens:   false,
			}
			if !tc.useDefaults {
				build.Runner.FeatureFlags[featureflags.UseGitBundleURIs] = tc.bundleURIs
				build.Runner.UseGitPackfileURIs = &tc.packfileURIs
			}

			w := NewMockShellWriter(t)
			w.EXPECT().RmFile(extConfigFile).Once()

			// Only the enabled writes are registered: the mock is strict, so an
			// unregistered write from a disabled option fails the test. If a new
			// write to this path turns every row red, register it explicitly —
			// a catch-all .Maybe() would silently un-assert the disabled cases.
			if tc.bundleURIs {
				w.EXPECT().CommandArgExpand("git", "config", "-f", extConfigFile, "transfer.bundleURI", "true").Once()
			}
			if tc.packfileURIs {
				w.EXPECT().CommandArgExpand("git", "config", "-f", extConfigFile, "fetch.uriProtocols", "https").Once()
			}

			_, err := shell.setupExternalGitConfig(w, build, extConfigFile)
			require.NoError(t, err)
		})
	}
}

// TestSetupGlobalGitConfigSeed pins the seed writes: a fresh file (RmFile
// first), the user's global config ($HOME/.gitconfig and default XDG, $HOME
// expanded at script-runtime via CommandArgExpand) each chained behind a
// readability guard so an unreadable HOME skips the include the same way git
// skips an unreadable global config, then extConfigFile unconditionally.
func TestSetupGlobalGitConfigSeed(t *testing.T) {
	w := NewMockShellWriter(t)
	const extConfigFile = "/tmp/job/.gitlab-runner.ext.conf"
	const seedFile = "/tmp/job/.glr.gconf"

	mock.InOrder(
		w.EXPECT().TmpFile(globalGitConfigSeedFile).Return(seedFile).Once(),
		w.EXPECT().RmFile(seedFile).Once(),
		w.EXPECT().IfFileReadable("$HOME/.gitconfig").Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", "$HOME/.gitconfig").Once(),
		w.EXPECT().EndIf().Once(),
		w.EXPECT().IfFileReadable("$HOME/.config/git/config").Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", "$HOME/.config/git/config").Once(),
		w.EXPECT().EndIf().Once(),
		w.EXPECT().CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", extConfigFile).Once(),
	)

	setupGlobalGitConfigSeed(w, extConfigFile)
}

// TestAbstractShell_writeExports_GitConfigGlobal pins that writeExports exports
// GIT_CONFIG_GLOBAL exactly when FF_GIT_URLS_WITHOUT_TOKENS is on. writeExports
// runs at the top of every stage, so this is what keeps the helper reachable
// in every stage, not just checkout.
func TestAbstractShell_writeExports_GitConfigGlobal(t *testing.T) {
	for _, ffOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("%s=%t", featureflags.GitURLsWithoutTokens, ffOn), func(t *testing.T) {
			info := common.ShellScriptInfo{
				Build: &common.Build{
					Job: spec.Job{
						GitInfo: spec.GitInfo{RepoURL: "https://repo-url/some/repo"},
					},
					Runner: &common.RunnerConfig{
						RunnerSettings: common.RunnerSettings{
							FeatureFlags: map[string]bool{
								featureflags.GitURLsWithoutTokens: ffOn,
							},
						},
					},
					BuildDir: "build-dir",
				},
			}

			msw := NewMockShellWriter(t)
			msw.EXPECT().Variable(mock.Anything)
			msw.EXPECT().TmpFile(gitlabEnvFileName).Return("env-file").Once()
			msw.EXPECT().SourceEnv("env-file").Once()
			// FF off: leaving these unexpected makes the mock fail if emitted.
			if ffOn {
				msw.EXPECT().TmpFile(globalGitConfigSeedFile).Return("seed-file").Once()
				msw.EXPECT().ExportRaw("GIT_CONFIG_GLOBAL", "seed-file").Once()
			}

			shell := new(AbstractShell)
			shell.writeExports(msw, info)
		})
	}
}

func TestAbstractShell_writeBootVerifyProbesScript(t *testing.T) {
	t.Parallel()

	newBuild := func(synthetic bool, bootVerify *common.BootVerify, mod func(*common.Build)) *common.Build {
		build := &common.Build{
			Synthetic: synthetic,
			BuildDir:  "/builds",
			CacheDir:  "/cache",
			Runner:    &common.RunnerConfig{},
		}
		build.Runner.Token = "1234567890abcdef"
		build.Runner.URL = "https://gitlab.example.com/"
		if bootVerify != nil {
			build.Runner.Experimental = &common.RunnerExperimental{BootVerify: bootVerify}
		}
		if mod != nil {
			mod(build)
		}
		return build
	}

	bothProbes := &common.BootVerify{Enabled: true, VerifyServerURL: true, VerifyCache: true}
	shortToken := helpers.ShortenToken("1234567890abcdef")

	tests := map[string]struct {
		build         *common.Build
		runnerCommand string
		wantErr       string
		wantContains  []string
		wantMatches   []string
		wantAbsent    []string
		wantSkip      bool
	}{
		"not synthetic skips the stage": {
			build:         newBuild(false, bothProbes, nil),
			runnerCommand: "runner-command",
			wantSkip:      true,
		},
		"no boot verify config skips the stage": {
			build:         newBuild(true, nil, nil),
			runnerCommand: "runner-command",
			wantSkip:      true,
		},
		"probes disabled skip the stage": {
			build:         newBuild(true, &common.BootVerify{Enabled: true}, nil),
			runnerCommand: "runner-command",
			wantSkip:      true,
		},
		"server url probe prefers clone_url": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true}, func(b *common.Build) {
				b.Runner.CloneURL = "https://clone.example.com/"
			}),
			runnerCommand: "runner-command",
			wantContains: []string{
				"probing server URL https://clone.example.com/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack",
				"probe-url --url $'https://clone.example.com/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack' --timeout 15",
			},
			wantAbsent: []string{"gitlab.example.com"},
		},
		"server url probe falls back to url": {
			build:         newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true}, nil),
			runnerCommand: "runner-command",
			wantContains: []string{
				"probe-url --url $'https://gitlab.example.com/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack' --timeout 15",
			},
		},
		"server url probe uses the build CA chain": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true}, func(b *common.Build) {
				b.TLSData.CAChain = "-----BEGIN CERTIFICATE-----"
			}),
			runnerCommand: "runner-command",
			wantContains: []string{
				"probe-url --url $'https://gitlab.example.com/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack' --timeout 15 --ca-file /tmp-dir/CI_SERVER_TLS_CA_FILE",
			},
		},
		"server url probe skips tls verification when configured": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true, VerifyServerURLInsecure: true}, func(b *common.Build) {
				b.TLSData.CAChain = "-----BEGIN CERTIFICATE-----"
			}),
			runnerCommand: "runner-command",
			wantContains: []string{
				"probe-url --url $'https://gitlab.example.com/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack' --timeout 15 --insecure",
			},
			wantAbsent: []string{"--ca-file"},
		},
		"server url probe without any url fails": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true}, func(b *common.Build) {
				b.Runner.URL = ""
			}),
			runnerCommand: "runner-command",
			wantErr:       "neither clone_url nor url",
		},
		"helper version check emits verify-version with the runner version": {
			build:         newBuild(true, &common.BootVerify{Enabled: true, VerifyHelperVersion: true}, nil),
			runnerCommand: "runner-command",
			wantContains: []string{
				"runner-command verify-version --expected ",
			},
		},
		"helper version check without runner command fails": {
			build:   newBuild(true, &common.BootVerify{Enabled: true, VerifyHelperVersion: true}, nil),
			wantErr: "no runner helper binary",
		},
		"server url probe without runner command fails": {
			build:   newBuild(true, &common.BootVerify{Enabled: true, VerifyServerURL: true}, nil),
			wantErr: "no runner helper binary",
		},
		"cache probe skipped without cache config": {
			build:         newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, nil),
			runnerCommand: "runner-command",
			wantContains:  []string{"skipping cache probe"},
			wantAbsent:    []string{"cache-archiver", "cache-extractor"},
		},
		"cache probe without runner command fails": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, func(b *common.Build) {
				b.Runner.Cache = &cacheconfig.Config{Type: "test", Shared: true}
			}),
			wantErr: "no runner helper binary",
		},
		"cache probe with presigned urls": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, func(b *common.Build) {
				b.Runner.Cache = &cacheconfig.Config{Type: "test", Shared: true}
				b.Runner.FeatureFlags = map[string]bool{featureflags.HashCacheKeys: false}
			}),
			runnerCommand: "runner-command",
			wantContains: []string{
				"mkdir -p /tmp-dir/boot-verify",
				"cat << 'EOF' > /tmp-dir/boot-verify/canary.env\nBOOT_VERIFY=\"1\"\nEOF",
				"cd /tmp-dir/boot-verify",
				"cache-archiver --file canary-upload.zip --timeout 1 --path /tmp-dir/boot-verify/canary.env",
				"--url $'test://upload/project/0/boot-verify/" + shortToken + "/",
				"cache-extractor --file canary-download.zip --timeout 1",
				"--url $'test://download/project/0/boot-verify/" + shortToken + "/",
				"rm \"-f\" \"/tmp-dir/boot-verify/canary.env\"",
				"if [ -e \"/tmp-dir/boot-verify/canary.env\" ]",
				"cache canary missing after download",
			},
		},
		"cache probe with gocloud urls": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, func(b *common.Build) {
				b.Runner.Cache = &cacheconfig.Config{Type: "goCloudTest", Shared: true}
				b.Runner.FeatureFlags = map[string]bool{featureflags.HashCacheKeys: false}
			}),
			runnerCommand: "runner-command",
			wantContains: []string{
				"cache-archiver",
				"--gocloud-url $'gocloud://test/project/0/boot-verify/" + shortToken + "/",
				"--env-file",
				"cache-extractor",
			},
		},
		"cache probe with hashed keys": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, func(b *common.Build) {
				b.Runner.Cache = &cacheconfig.Config{Type: "test", Shared: true}
				b.Runner.FeatureFlags = map[string]bool{featureflags.HashCacheKeys: true}
			}),
			runnerCommand: "runner-command",
			wantMatches: []string{
				`--url \$'test://upload/project/0/[0-9a-f]{2}/[0-9a-f]{64}'`,
			},
			wantAbsent: []string{"boot-verify/" + shortToken},
		},
		"cache probe with unusable adapter fails": {
			build: newBuild(true, &common.BootVerify{Enabled: true, VerifyCache: true}, func(b *common.Build) {
				b.Runner.Cache = &cacheconfig.Config{Type: "no-such-adapter", Shared: true}
			}),
			runnerCommand: "runner-command",
			wantErr:       "no upload URL could be generated",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			writer := &BashWriter{TemporaryPath: "/tmp-dir"}
			info := common.ShellScriptInfo{
				Shell:         "bash",
				RunnerCommand: tc.runnerCommand,
				Build:         tc.build,
			}
			shell := new(AbstractShell)

			err := shell.writeBootVerifyProbesScript(t.Context(), writer, info)

			if tc.wantSkip {
				assert.ErrorIs(t, err, common.ErrSkipBuildStage)
				assert.Empty(t, writer.String())
				return
			}
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			script := writer.String()
			for _, want := range tc.wantContains {
				assert.Contains(t, script, want)
			}
			for _, want := range tc.wantMatches {
				assert.Regexp(t, want, script)
			}
			for _, absent := range tc.wantAbsent {
				assert.NotContains(t, script, absent)
			}
		})
	}
}

func TestAbstractShell_writeBootVerifyCacheProbe_UniqueKeys(t *testing.T) {
	t.Parallel()

	build := &common.Build{
		Synthetic: true,
		BuildDir:  "/builds",
		CacheDir:  "/cache",
		Runner:    &common.RunnerConfig{},
	}
	build.Runner.Token = "1234567890abcdef"
	build.Runner.SystemID = "r_test"
	build.Runner.Cache = &cacheconfig.Config{Type: "test", Shared: true}

	shell := new(AbstractShell)
	uploadURL := regexp.MustCompile(`test://upload/\S+`)

	var keys []string
	for range 2 {
		writer := &BashWriter{TemporaryPath: "/tmp-dir"}
		info := common.ShellScriptInfo{Shell: "bash", RunnerCommand: "runner-command", Build: build}
		require.NoError(t, shell.writeBootVerifyCacheProbe(t.Context(), writer, info))
		key := uploadURL.FindString(writer.String())
		require.NotEmpty(t, key)
		keys = append(keys, key)
	}

	assert.NotEqual(t, keys[0], keys[1])
}

func TestCloneRevision(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	tests := map[string]struct {
		ref      string
		sha      string
		expected string
	}{
		"merge request ref with sha":    {"refs/merge-requests/42/merge", sha, sha},
		"merge request ref without sha": {"refs/merge-requests/42/merge", "", "refs/merge-requests/42/merge"},
		"branch name with sha":          {"main", sha, sha},
		"branch name without sha":       {"main", "", ""},
		"tag name with sha":             {"v1.0.0", sha, sha},
		"tag name without sha":          {"v1.0.0", "", ""},
		"empty ref":                     {"", sha, sha},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, cloneRevision(tc.ref, tc.sha))
		})
	}
}

func TestCloneRevisionConflict(t *testing.T) {
	tests := map[string]struct {
		flags    []string
		expected string
	}{
		"none":            {[]string{"--no-tags", "--filter=blob:none"}, ""},
		"branch":          {[]string{"--no-tags", "--branch", "main"}, "--branch"},
		"branch equals":   {[]string{"--branch=main"}, "--branch=main"},
		"short branch":    {[]string{"-b", "main"}, "-b"},
		"attached branch": {[]string{"-bmain"}, "-bmain"},
		"mirror":          {[]string{"--mirror"}, "--mirror"},
		"first wins":      {[]string{"--mirror", "--branch", "main"}, "--mirror"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, cloneRevisionConflict(tc.flags))
		})
	}
}

func TestCloneRevisionPrefersPipelineSha(t *testing.T) {
	const (
		dummyProjectDir = "./"
		dummyRepoUrl    = "https://gitlab.com/my/repo.git"
		templateDir     = "/some/template/dir"
		pipelineSha     = "01234567abcdef"
		mergeRef        = "refs/merge-requests/42/merge"
	)

	refspecs := []string{"+" + pipelineSha + ":refs/pipelines/7", "+refs/heads/main:refs/remotes/origin/main"}

	tests := map[string]struct {
		sha            string
		ref            string
		depth          int
		objectFormat   string
		expectedNotice string
		expectedConfig []any
		expectedArgs   []any
		expectedFetch  []any
	}{
		"merged results pipeline clones the sha, not the mutable merge ref": {
			sha:            pipelineSha,
			ref:            mergeRef,
			expectedNotice: pipelineSha,
			expectedArgs:   []any{"--revision", pipelineSha},
			expectedFetch:  []any{"fetch", "origin", "--no-recurse-submodules", refspecs[0], refspecs[1], "--prune", "--quiet"},
		},
		"sha256 repository tells git the object format before it parses the sha": {
			sha:            pipelineSha,
			ref:            mergeRef,
			objectFormat:   "sha256",
			expectedNotice: pipelineSha,
			expectedConfig: []any{"-c", "init.defaultObjectFormat=sha256"},
			expectedArgs:   []any{"--revision", pipelineSha},
			expectedFetch:  []any{"fetch", "origin", "--no-recurse-submodules", refspecs[0], refspecs[1], "--prune", "--quiet"},
		},
		"branch pipeline clones the sha and fetches the branch ref": {
			sha:            pipelineSha,
			ref:            "main",
			expectedNotice: pipelineSha,
			expectedArgs:   []any{"--revision", pipelineSha},
			expectedFetch:  []any{"fetch", "origin", "--no-recurse-submodules", refspecs[0], refspecs[1], "--prune", "--quiet"},
		},
		"depth applies to the clone and the fetch": {
			sha:            pipelineSha,
			ref:            "main",
			depth:          1,
			expectedNotice: pipelineSha,
			expectedArgs:   []any{"--depth", "1", "--revision", pipelineSha},
			expectedFetch:  []any{"fetch", "origin", "--no-recurse-submodules", refspecs[0], refspecs[1], "--depth", "1", "--prune", "--quiet"},
		},
		"without a sha a fully qualified ref is still used": {
			ref:            mergeRef,
			expectedNotice: mergeRef,
			expectedArgs:   []any{"--revision", mergeRef},
		},
		"without a sha a branch name is still used": {
			ref:            "main",
			expectedNotice: "main",
			expectedArgs:   []any{"--branch", "main"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{
						Sha:              test.sha,
						Ref:              test.ref,
						Depth:            test.depth,
						Refspecs:         refspecs,
						RepoURL:          dummyRepoUrl,
						RepoObjectFormat: test.objectFormat,
					},
				},
				BuildDir: dummyProjectDir,
			}
			build.SafeDirectoryCheckout = true

			v := common.AppVersion
			userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)
			command := []any{"-c", userAgent}
			command = append(command, test.expectedConfig...)
			command = append(command, "clone", "--no-checkout", dummyRepoUrl, dummyProjectDir, "--template", templateDir)
			command = append(command, test.expectedArgs...)

			mockWriter := NewMockShellWriter(t)
			if test.depth > 0 {
				mockWriter.EXPECT().Noticef("Cloning repository for %s with git depth set to %d...", test.expectedNotice, test.depth).Once()
			} else {
				mockWriter.EXPECT().Noticef("Cloning repository for %s...", test.expectedNotice).Once()
			}
			mockWriter.EXPECT().Command("git", command...).Once()
			mockWriter.EXPECT().Cd(mock.Anything).Once()
			if test.expectedFetch != nil {
				mockWriter.EXPECT().Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*").Once()
				mockWriter.EXPECT().Command("git", append([]any{"-c", userAgent}, test.expectedFetch...)...).Once()
			}

			shell.writeCloneRevisionCmd(mockWriter, common.ShellScriptInfo{Build: build}, templateDir, dummyRepoUrl)
		})
	}
}

func TestCloneRevisionWarnsAboutConflictingCloneFlags(t *testing.T) {
	const (
		dummyProjectDir = "./"
		dummyRepoUrl    = "https://gitlab.com/my/repo.git"
		templateDir     = "/some/template/dir"
		pipelineSha     = "01234567abcdef"
		mergeRef        = "refs/merge-requests/42/merge"
	)

	tests := map[string]struct {
		extraFlags       string
		expectedConflict string
		expectedFlags    []any
	}{
		"--branch": {
			extraFlags:       "--branch feature",
			expectedConflict: "--branch",
			expectedFlags:    []any{"--branch", "feature"},
		},
		"--branch=": {
			extraFlags:       "--branch=feature",
			expectedConflict: "--branch=feature",
			expectedFlags:    []any{"--branch=feature"},
		},
		"-b": {
			extraFlags:       "-b feature",
			expectedConflict: "-b",
			expectedFlags:    []any{"-b", "feature"},
		},
		"-b with an attached value": {
			extraFlags:       "-bfeature",
			expectedConflict: "-bfeature",
			expectedFlags:    []any{"-bfeature"},
		},
		"--mirror": {
			extraFlags:       "--mirror",
			expectedConflict: "--mirror",
			expectedFlags:    []any{"--mirror"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shell := AbstractShell{}

			build := &common.Build{
				Runner: &common.RunnerConfig{},
				Job: spec.Job{
					GitInfo: spec.GitInfo{Sha: pipelineSha, Ref: mergeRef, RepoURL: dummyRepoUrl},
					Variables: spec.Variables{
						{Key: "GIT_CLONE_EXTRA_FLAGS", Value: test.extraFlags},
					},
				},
				BuildDir: dummyProjectDir,
			}
			build.SafeDirectoryCheckout = true

			v := common.AppVersion
			userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)
			command := []any{"-c", userAgent, "clone", "--no-checkout", dummyRepoUrl, dummyProjectDir, "--template", templateDir, "--revision", pipelineSha}
			command = append(command, test.expectedFlags...)

			mockWriter := NewMockShellWriter(t)
			mockWriter.EXPECT().Noticef("Cloning repository for %s...", pipelineSha).Once()
			mockWriter.EXPECT().Warningf(
				"GIT_CLONE_EXTRA_FLAGS contains %s, which git clone does not accept together with --revision (used to clone %s)",
				test.expectedConflict, pipelineSha,
			).Once()
			mockWriter.EXPECT().Command("git", command...).Once()
			mockWriter.EXPECT().Cd(mock.Anything).Once()
			mockWriter.EXPECT().Command("git", "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*").Once()
			mockWriter.EXPECT().Command("git", "-c", userAgent, "fetch", "origin", "--no-recurse-submodules", "--prune", "--quiet").Once()

			shell.writeCloneRevisionCmd(mockWriter, common.ShellScriptInfo{Build: build}, templateDir, dummyRepoUrl)
		})
	}
}

func TestAbstractShell_changeFilesOwnership(t *testing.T) {
	build := &common.Build{Runner: &common.RunnerConfig{}}
	build.RootDir = "/builds"

	writer := &BashWriter{}
	new(AbstractShell).changeFilesOwnership(writer, common.ShellScriptInfo{Shell: "bash", Build: build}, "/builds")

	expected := `if [ -e "/builds/.gitlab-build-uid-gid" ]; then
  if test "$(id -u)" "=" "0" ; then
    if [ -d "/builds" ]; then
      chown -R "$(stat -c '%u:%g' '/builds/.gitlab-build-uid-gid')" '/builds'
    fi
  fi
fi
`
	assert.Equal(t, expected, writer.String())
}
