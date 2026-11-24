//go:build !integration

package builder

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/builder/variables"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run/cacheprovider"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run/stages"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
)

func newTestVars(t *testing.T, overrides map[string]string, setup ...func(*variables.MockProvider)) *variables.MockProvider {
	t.Helper()

	m := variables.NewMockProvider(t)

	defaults := map[string]string{
		"CI_SERVER_URL":            "https://gitlab.example.com",
		"CI_SERVER_HOST":           "gitlab.example.com",
		"CI_SERVER_SHELL_SSH_HOST": "",
		"CI_SERVER_SHELL_SSH_PORT": "",
		"CI_PROJECT_PATH":          "group/project",
		"CI_RUNNER_ID":             "42",
	}

	maps.Copy(defaults, overrides)

	for k, v := range defaults {
		m.EXPECT().Get(k).Maybe().Return(v)
		m.EXPECT().ExpandValue(k).Maybe().Return(v)
	}

	for _, fn := range setup {
		fn(m)
	}

	m.On("Get", mock.Anything).Maybe().Return("")
	// ExpandValue defaults to identity for any unmocked input — matches
	// real-world behaviour where strings with no $VAR references pass
	// through unchanged. Without this, builder code that defensively
	// expands every string field (e.g. artifact.name, expire_in, paths)
	// would see empty values for any literal that wasn't pre-mocked.
	m.On("ExpandValue", mock.Anything).Maybe().Return(func(s string) string { return s })

	return m
}

func expandValues(mappings map[string]string) func(*variables.MockProvider) {
	return func(m *variables.MockProvider) {
		for k, v := range mappings {
			m.EXPECT().ExpandValue(k).Maybe().Return(v)
		}
	}
}

func buildConfig(t *testing.T, job spec.Job, vars variables.Provider, opts ...Option) run.Config {
	t.Helper()

	data, err := Build(job, vars, opts...)
	require.NoError(t, err)

	var config run.Config
	require.NoError(t, json.Unmarshal(data, &config))

	return config
}

func baseJob() spec.Job {
	return spec.Job{
		ID:    123,
		Token: "test-token",
		GitInfo: spec.GitInfo{
			RepoURL:  "https://gitlab.example.com/group/project.git",
			Ref:      "main",
			Sha:      "abc123def456",
			Refspecs: []string{"+refs/heads/*:refs/remotes/origin/*"},
			Depth:    0,
		},
		JobInfo: spec.JobInfo{
			Name:      "test-job",
			ProjectID: 99,
		},
		RunnerInfo: spec.RunnerInfo{
			Timeout: 3600,
		},
	}
}

func TestBuild_BasicConfig(t *testing.T) {
	tests := map[string]struct {
		opts   []Option
		assert func(t *testing.T, config run.Config)
	}{
		"explicit options": {
			opts: []Option{WithShell("bash"), WithCacheDir("/cache")},
			assert: func(t *testing.T, c run.Config) {
				assert.Equal(t, "bash", c.Shell)
				assert.Equal(t, "/cache", c.CacheDir)
			},
		},
		"defaults": {
			opts: nil,
			assert: func(t *testing.T, c run.Config) {
				assert.Equal(t, "sh", c.Shell)
				assert.Equal(t, "cache", c.CacheDir)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := buildConfig(t, baseJob(), newTestVars(t, nil), tc.opts...)

			assert.Equal(t, int64(123), config.ID)
			assert.Equal(t, "test-token", config.Token)
			assert.Equal(t, "https://gitlab.example.com", config.BaseURL)
			assert.Equal(t, 3600*time.Second, config.Timeout)
			tc.assert(t, config)
		})
	}
}

func TestBuild_GetSources(t *testing.T) {
	t.Run("git strategy", func(t *testing.T) {
		for _, strategy := range []string{"fetch", "clone", "none", "empty"} {
			t.Run(strategy, func(t *testing.T) {
				vars := newTestVars(t, map[string]string{"GIT_STRATEGY": strategy})
				config := buildConfig(t, baseJob(), vars)
				assert.Equal(t, strategy, config.GetSources.GitStrategy)
			})
		}
	})

	t.Run("defaults", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil))

		assert.Equal(t, "clone", config.GetSources.GitStrategy)
		assert.True(t, config.GetSources.Checkout)
		assert.Equal(t, 1, config.GetSources.MaxAttempts)
		assert.Equal(t, "none", config.GetSources.SubmoduleStrategy)
		assert.Equal(t, "sha1", config.GetSources.ObjectFormat)
		assert.False(t, config.GetSources.LFSDisabled)
	})

	t.Run("depth", func(t *testing.T) {
		job := baseJob()
		job.GitInfo.Depth = 50
		config := buildConfig(t, job, newTestVars(t, nil))
		assert.Equal(t, 50, config.GetSources.Depth)
	})

	t.Run("object format reads from GitInfo.RepoObjectFormat", func(t *testing.T) {
		t.Run("sha256 repo", func(t *testing.T) {
			job := baseJob()
			job.GitInfo.RepoObjectFormat = "sha256"
			config := buildConfig(t, job, newTestVars(t, nil))
			assert.Equal(t, "sha256", config.GetSources.ObjectFormat)
		})

		t.Run("empty defaults to sha1", func(t *testing.T) {
			job := baseJob()
			job.GitInfo.RepoObjectFormat = ""
			config := buildConfig(t, job, newTestVars(t, nil))
			assert.Equal(t, "sha1", config.GetSources.ObjectFormat)
		})

		t.Run("GIT_OBJECT_FORMAT CI variable is ignored", func(t *testing.T) {
			job := baseJob()
			job.GitInfo.RepoObjectFormat = ""
			vars := newTestVars(t, map[string]string{"GIT_OBJECT_FORMAT": "sha256"})
			config := buildConfig(t, job, vars)
			assert.Equal(t, "sha1", config.GetSources.ObjectFormat,
				"GIT_OBJECT_FORMAT CI variable must not override GitInfo")
		})
	})

	t.Run("flags", func(t *testing.T) {
		vars := newTestVars(t, map[string]string{
			"GIT_CLONE_EXTRA_FLAGS": "--no-tags --single-branch",
			"GIT_FETCH_EXTRA_FLAGS": "--prune",
			"GIT_CLEAN_FLAGS":       "-ffdx",
		})
		config := buildConfig(t, baseJob(), vars)

		assert.Equal(t, []string{"--no-tags", "--single-branch"}, config.GetSources.GitCloneFlags)
		assert.Equal(t, []string{"--prune"}, config.GetSources.GitFetchFlags)
		assert.Equal(t, []string{"-ffdx"}, config.GetSources.GitCleanFlags)
	})

	t.Run("submodules", func(t *testing.T) {
		vars := newTestVars(t, map[string]string{
			"GIT_SUBMODULE_STRATEGY":     "recursive",
			"GIT_SUBMODULE_DEPTH":        "5",
			"GIT_SUBMODULE_UPDATE_FLAGS": "--remote",
			"GIT_SUBMODULE_PATHS":        "sub1 sub2",
		})
		config := buildConfig(t, baseJob(), vars)

		assert.Equal(t, "recursive", config.GetSources.SubmoduleStrategy)
		assert.Equal(t, 5, config.GetSources.SubmoduleDepth)
		assert.Equal(t, []string{"--remote"}, config.GetSources.SubmoduleUpdateFlags)
		assert.Equal(t, []string{"sub1", "sub2"}, config.GetSources.SubmodulePaths)
	})

	t.Run("GIT_SUBMODULE_UPDATE_FLAGS=none clears flags", func(t *testing.T) {
		// Match common/build_settings.go validate[cmdFlags]: the literal
		// "none" opts out of any extra flags rather than being passed
		// through as a positional arg to `git submodule update`. Without
		// this, the literal "none" reaches git and fails the submodule
		// stage.
		vars := newTestVars(t, map[string]string{
			"GIT_SUBMODULE_STRATEGY":     "recursive",
			"GIT_SUBMODULE_UPDATE_FLAGS": "none",
		})
		config := buildConfig(t, baseJob(), vars)
		assert.Empty(t, config.GetSources.SubmoduleUpdateFlags)
	})

	t.Run("lfs pull flags", func(t *testing.T) {
		vars := newTestVars(t, map[string]string{
			"GIT_LFS_PULL_FLAGS": "--include=*.bin --exclude=large/**",
		})
		config := buildConfig(t, baseJob(), vars)
		assert.Equal(t, []string{"--include=*.bin", "--exclude=large/**"}, config.GetSources.LFSPullFlags)
	})

	t.Run("GIT_LFS_PULL_FLAGS=none clears flags", func(t *testing.T) {
		vars := newTestVars(t, map[string]string{
			"GIT_LFS_PULL_FLAGS": "none",
		})
		config := buildConfig(t, baseJob(), vars)
		assert.Empty(t, config.GetSources.LFSPullFlags)
	})

	t.Run("feature flags", func(t *testing.T) {
		ff := func(name string) bool {
			switch name {
			case featureflags.UseGitNativeClone,
				featureflags.UseGitBundleURIs,
				featureflags.UseGitProactiveAuth:
				return true
			}
			return false
		}
		config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))

		assert.True(t, config.GetSources.UseNativeClone)
		assert.True(t, config.GetSources.UseBundleURIs)
		assert.True(t, config.GetSources.UseProactiveAuth)
	})

	t.Run("packfile URIs", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil))
		assert.False(t, config.GetSources.UsePackfileURIs)

		config = buildConfig(t, baseJob(), newTestVars(t, nil), WithPackfileURIs(true))
		assert.True(t, config.GetSources.UsePackfileURIs)
	})

	t.Run("pre/post clone scripts", func(t *testing.T) {
		ff := func(name string) bool { return name == featureflags.UseLegacyBashEval }
		config := buildConfig(t, baseJob(), newTestVars(t, nil),
			WithPreCloneScript([]string{"echo pre"}),
			WithPostCloneScript([]string{"echo post"}),
			WithFeatureFlagProvider(ff),
		)

		assert.Equal(t, "pre_clone_script", config.GetSources.PreCloneStep.Step)
		assert.Equal(t, []string{"echo pre"}, config.GetSources.PreCloneStep.Script)
		assert.True(t, config.GetSources.PreCloneStep.OnSuccess)
		assert.True(t, config.GetSources.PreCloneStep.UseLegacyBashEval)

		assert.Equal(t, "post_clone_script", config.GetSources.PostCloneStep.Step)
		assert.Equal(t, []string{"echo post"}, config.GetSources.PostCloneStep.Script)
		assert.True(t, config.GetSources.PostCloneStep.OnSuccess)
		assert.True(t, config.GetSources.PostCloneStep.UseLegacyBashEval)
	})

	t.Run("options", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil),
			WithSafeDirectoryCheckout(true),
			WithGitCleanConfig(true),
			WithIsSharedEnv(true),
			WithUserAgent("runner/1.0"),
			WithGitalyCorrelationID("corr-123"),
		)

		assert.True(t, config.GetSources.SafeDirectoryCheckout)
		assert.True(t, config.GetSources.CleanGitConfig)
		assert.True(t, config.GetSources.IsSharedEnv)
		assert.Equal(t, "runner/1.0", config.GetSources.UserAgent)
		assert.Equal(t, "corr-123", config.GetSources.GitalyCorrelationID)
	})
}

func TestBuild_Steps(t *testing.T) {
	t.Run("pre/post build script wraps each user step in same shell", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "build", Script: []string{"make build"}, When: spec.StepWhenOnSuccess},
			{Name: "test", Script: []string{"make test"}, When: spec.StepWhenAlways},
		}

		config := buildConfig(t, job, newTestVars(t, nil),
			WithPreBuildScript([]string{"echo pre-build"}),
			WithPostBuildScript([]string{"echo post-build"}),
		)

		require.Len(t, config.Steps, 2)

		assert.Equal(t, "build", config.Steps[0].Step)
		assert.True(t, config.Steps[0].OnSuccess)
		assert.False(t, config.Steps[0].OnFailure)
		assert.Equal(t,
			[]string{"echo pre-build", "make build", "echo post-build"},
			config.Steps[0].Script)

		assert.Equal(t, "test", config.Steps[1].Step)
		assert.True(t, config.Steps[1].OnSuccess)
		assert.True(t, config.Steps[1].OnFailure)
		assert.Equal(t,
			[]string{"echo pre-build", "make test", "echo post-build"},
			config.Steps[1].Script)
	})

	t.Run("when mapping to OnSuccess/OnFailure", func(t *testing.T) {
		cases := map[string]struct {
			when                 spec.StepWhen
			onSuccess, onFailure bool
		}{
			"on_success":                   {when: spec.StepWhenOnSuccess, onSuccess: true, onFailure: false},
			"on_failure":                   {when: spec.StepWhenOnFailure, onSuccess: false, onFailure: true},
			"always":                       {when: spec.StepWhenAlways, onSuccess: true, onFailure: true},
			"empty defaults to on_success": {when: "", onSuccess: true, onFailure: false},
		}

		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Steps = []spec.Step{
					{Name: "build", Script: []string{"make"}, When: tc.when},
				}

				config := buildConfig(t, job, newTestVars(t, nil))

				require.Len(t, config.Steps, 1)
				assert.Equal(t, tc.onSuccess, config.Steps[0].OnSuccess)
				assert.Equal(t, tc.onFailure, config.Steps[0].OnFailure)
			})
		}
	})

	t.Run("after_script is not wrapped with pre/post build", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: spec.StepNameAfterScript, Script: []string{"echo cleanup"}, When: spec.StepWhenAlways},
		}

		config := buildConfig(t, job, newTestVars(t, nil),
			WithPreBuildScript([]string{"echo pre-build"}),
			WithPostBuildScript([]string{"echo post-build"}),
		)

		require.Len(t, config.Steps, 1)
		assert.Equal(t, string(spec.StepNameAfterScript), config.Steps[0].Step)
		assert.Equal(t, []string{"echo cleanup"}, config.Steps[0].Script)
	})

	t.Run("after_script moved to end", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "build", Script: []string{"make"}, When: spec.StepWhenOnSuccess},
			{Name: spec.StepNameAfterScript, Script: []string{"echo cleanup"}, When: spec.StepWhenAlways},
		}

		config := buildConfig(t, job, newTestVars(t, nil))

		last := config.Steps[len(config.Steps)-1]
		assert.Equal(t, string(spec.StepNameAfterScript), last.Step)
		assert.False(t, last.AllowFailure)
		assert.True(t, last.OnSuccess)
		assert.True(t, last.OnFailure)
	})

	t.Run("release expands variables", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "release", Script: []string{"release-cli create --name $CI_COMMIT_TAG"}, When: spec.StepWhenOnSuccess},
		}

		vars := newTestVars(t, nil, func(m *variables.MockProvider) {
			m.EXPECT().ExpandValue("release-cli create --name $CI_COMMIT_TAG").Return("release-cli create --name v1.0.0")
		})

		config := buildConfig(t, job, vars)

		var releaseStep *stages.Step
		for i := range config.Steps {
			if config.Steps[i].Step == "release" {
				releaseStep = &config.Steps[i]
				break
			}
		}
		require.NotNil(t, releaseStep)
		assert.Equal(t, []string{"release-cli create --name v1.0.0"}, releaseStep.Script)
	})

	t.Run("debug and sections", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "build", Script: []string{"make"}, When: spec.StepWhenOnSuccess},
		}
		job.Features = spec.GitlabFeatures{TraceSections: true}

		ff := func(name string) bool {
			return name == featureflags.ScriptSections || name == featureflags.EnableBashExitCodeCheck
		}
		config := buildConfig(t, job, newTestVars(t, nil), WithDebug(true), WithFeatureFlagProvider(ff))

		for _, step := range config.Steps {
			assert.True(t, step.Debug)
			assert.True(t, step.BashExitCodeCheck)
			assert.True(t, step.ScriptSections)
		}
	})
}

func TestBuild_Timeouts(t *testing.T) {
	tests := map[string]struct {
		varName  string
		varValue string
		check    func(t *testing.T, config run.Config)
	}{
		"script timeout unset": {
			varName: "RUNNER_SCRIPT_TIMEOUT", varValue: "",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, time.Duration(0), c.ScriptTimeout) },
		},
		"script timeout valid": {
			varName: "RUNNER_SCRIPT_TIMEOUT", varValue: "30m",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, 30*time.Minute, c.ScriptTimeout) },
		},
		"script timeout invalid": {
			varName: "RUNNER_SCRIPT_TIMEOUT", varValue: "notaduration",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, time.Duration(0), c.ScriptTimeout) },
		},
		"after script timeout default": {
			varName: "RUNNER_AFTER_SCRIPT_TIMEOUT", varValue: "",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, 5*time.Minute, c.AfterScriptTimeout) },
		},
		"after script timeout custom": {
			varName: "RUNNER_AFTER_SCRIPT_TIMEOUT", varValue: "10m",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, 10*time.Minute, c.AfterScriptTimeout) },
		},
		"after script timeout invalid": {
			varName: "RUNNER_AFTER_SCRIPT_TIMEOUT", varValue: "bad",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, 5*time.Minute, c.AfterScriptTimeout) },
		},
		"script timeout negative falls back to default": {
			varName: "RUNNER_SCRIPT_TIMEOUT", varValue: "-1m",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, time.Duration(0), c.ScriptTimeout) },
		},
		"after script timeout negative falls back to default": {
			varName: "RUNNER_AFTER_SCRIPT_TIMEOUT", varValue: "-30s",
			check: func(t *testing.T, c run.Config) { assert.Equal(t, 5*time.Minute, c.AfterScriptTimeout) },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			vars := newTestVars(t, map[string]string{tc.varName: tc.varValue})
			config := buildConfig(t, baseJob(), vars)
			tc.check(t, config)
		})
	}
}

func TestBuild_AfterScriptIgnoreErrors(t *testing.T) {
	tests := map[string]struct {
		varValue string
		expected bool
	}{
		"default true":   {varValue: "", expected: true},
		"explicit true":  {varValue: "true", expected: true},
		"explicit false": {varValue: "false", expected: false},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			vars := newTestVars(t, map[string]string{"AFTER_SCRIPT_IGNORE_ERRORS": tc.varValue})
			config := buildConfig(t, baseJob(), vars)
			assert.Equal(t, tc.expected, config.AfterScriptIgnoreErrors)
		})
	}
}

func TestBuild_CacheExtract(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "test-key", Paths: []string{"vendor/", ".cache/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"test-key": "test-key"}))
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		// One primary source carrying its own alternate-key form — see
		// "alternate key form for FF_HASH_CACHE_KEYS migration".
		require.Len(t, config.CacheExtract[0].Sources, 1)
		src := config.CacheExtract[0].Sources[0]
		assert.Equal(t, "test-key", src.Name)
		assert.Equal(t, "test-key", src.Key)
		assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("test-key"))), src.AlternateKey)
		assert.Equal(t, []string{"vendor/", ".cache/"}, config.CacheExtract[0].Paths)
	})

	t.Run("redact URL forwarded to extract stage", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "test-key", Paths: []string{"vendor/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"test-key": "test-key"}))
		config := buildConfig(t, job, vars, WithCacheRedactURL(true))

		require.Len(t, config.CacheExtract, 1)
		assert.True(t, config.CacheExtract[0].RedactURL)
	})

	t.Run("policy filtering", func(t *testing.T) {
		tests := map[string]struct {
			policy        spec.CachePolicy
			expectExtract bool
		}{
			"undefined extracts": {policy: spec.CachePolicyUndefined, expectExtract: true},
			"pull-push extracts": {policy: spec.CachePolicyPullPush, expectExtract: true},
			"pull extracts":      {policy: spec.CachePolicyPull, expectExtract: true},
			"push skips":         {policy: spec.CachePolicyPush, expectExtract: false},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: "cache", Paths: []string{"build/"}, Policy: tc.policy},
				}

				vars := newTestVars(t, nil, expandValues(map[string]string{"cache": "cache"}))
				config := buildConfig(t, job, vars)

				if tc.expectExtract {
					require.Len(t, config.CacheExtract, 1)
				} else {
					assert.Empty(t, config.CacheExtract)
				}
			})
		}
	})

	t.Run("unknown policy rejected", func(t *testing.T) {
		cases := map[string]struct {
			key            string
			policy         string
			policyResolved string
		}{
			"extract (via $VAR)": {"test-cache-key", "$CACHE_POLICY", "blah"},
			"archive (literal)":  {"archive-key", "nonsense", "nonsense"},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: tc.key, Paths: []string{"build/"}, Policy: spec.CachePolicy(tc.policy)},
				}
				vars := newTestVars(t, nil, expandValues(map[string]string{
					tc.policy: tc.policyResolved,
					tc.key:    tc.key,
				}))
				_, err := Build(job, vars)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unknown cache policy "+tc.policyResolved)
				assert.Contains(t, err.Error(), tc.key)
			})
		}
	})

	t.Run("with descriptor", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "my-cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPull},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"my-cache": "my-cache"}))

		alternateKey := fmt.Sprintf("%x", sha256.Sum256([]byte("my-cache")))
		desc := cacheprovider.Descriptor{URL: "https://storage.example.com/cache", GoCloudURL: true}
		altDesc := cacheprovider.Descriptor{URL: "https://storage.example.com/cache-alt", GoCloudURL: true}

		config := buildConfig(t, job, vars,
			WithCacheDownloadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				assert.Equal(t, "my-cache", key)
				return desc, nil
			}),
			WithAlternateCacheDownloadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				assert.Equal(t, alternateKey, key)
				return altDesc, nil
			}),
		)

		require.Len(t, config.CacheExtract, 1)
		require.Len(t, config.CacheExtract[0].Sources, 1)
		src := config.CacheExtract[0].Sources[0]
		assert.Equal(t, desc.URL, src.Descriptor.URL)
		assert.True(t, src.Descriptor.GoCloudURL)
		assert.Equal(t, alternateKey, src.AlternateKey)
		assert.Equal(t, altDesc.URL, src.AlternateDescriptor.URL)
		assert.True(t, src.AlternateDescriptor.GoCloudURL)
	})

	t.Run("alternate key form for FF_HASH_CACHE_KEYS migration", func(t *testing.T) {
		// FF ON  → primary is sha256(humanKey), alternate is humanKey
		// FF OFF → primary is humanKey,         alternate is sha256(humanKey)
		cases := []struct {
			name             string
			hashEnabled      bool
			wantPrimaryKey   func(human, hashed string) string
			wantAlternateKey func(human, hashed string) string
		}{
			{
				name:             "FF on -> primary hashed, alternate unhashed",
				hashEnabled:      true,
				wantPrimaryKey:   func(human, hashed string) string { return hashed },
				wantAlternateKey: func(human, hashed string) string { return human },
			},
			{
				name:             "FF off -> primary unhashed, alternate hashed",
				hashEnabled:      false,
				wantPrimaryKey:   func(human, hashed string) string { return human },
				wantAlternateKey: func(human, hashed string) string { return hashed },
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: "my-cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
				}
				vars := newTestVars(t, nil, expandValues(map[string]string{"my-cache": "my-cache"}))
				ff := func(name string) bool { return tc.hashEnabled && name == featureflags.HashCacheKeys }

				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				require.Len(t, config.CacheExtract, 1)
				require.Len(t, config.CacheExtract[0].Sources, 1)
				src := config.CacheExtract[0].Sources[0]

				humanKey := "my-cache"
				hashedKey := fmt.Sprintf("%x", sha256.Sum256([]byte(humanKey)))

				assert.Equal(t, tc.wantPrimaryKey(humanKey, hashedKey), src.Key, "primary key form")
				assert.Equal(t, tc.wantAlternateKey(humanKey, hashedKey), src.AlternateKey, "alternate key form (opposite of FF setting)")
			})
		}
	})

	t.Run("FF on -> alternate key is sanitized", func(t *testing.T) {
		cases := []struct {
			name             string
			key              string
			wantAlternateKey string
		}{
			{name: "traversal key stays in cache dir", key: "../../group-b/project-b/main", wantAlternateKey: "group-b/project-b/main"},
			{name: "encoded separators", key: "some%2fuser%2Fkey", wantAlternateKey: "some/user/key"},
			{name: "unsanitizable key has no alternate", key: "/", wantAlternateKey: ""},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: tc.key, Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
				}
				vars := newTestVars(t, nil, expandValues(map[string]string{tc.key: tc.key}))
				ff := func(name string) bool { return name == featureflags.HashCacheKeys }

				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				hashedKey := fmt.Sprintf("%x", sha256.Sum256([]byte(tc.key)))

				require.Len(t, config.CacheExtract, 1)
				require.Len(t, config.CacheExtract[0].Sources, 1)
				assert.Equal(t, hashedKey, config.CacheExtract[0].Sources[0].Key)
				assert.Equal(t, tc.wantAlternateKey, config.CacheExtract[0].Sources[0].AlternateKey)

				require.Len(t, config.CacheArchive, 1)
				assert.Equal(t, hashedKey, config.CacheArchive[0].Key)
				assert.Equal(t, tc.wantAlternateKey, config.CacheArchive[0].AlternateKey)
			})
		}
	})

	t.Run("fallback keys", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "primary", FallbackKeys: []string{"fb-1", "fb-2"}, Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{
			"primary": "primary",
			"fb-1":    "fb-1",
			"fb-2":    "fb-2",
		}))

		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		// primary (with alternate-on-primary) + fb-1 + fb-2
		require.Len(t, config.CacheExtract[0].Sources, 3)
		assert.Equal(t, "primary", config.CacheExtract[0].Sources[0].Name)
		assert.Equal(t, "primary", config.CacheExtract[0].Sources[0].Key)
		assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("primary"))), config.CacheExtract[0].Sources[0].AlternateKey)
		assert.Equal(t, "fb-1", config.CacheExtract[0].Sources[1].Name)
		assert.Equal(t, "fb-2", config.CacheExtract[0].Sources[2].Name)
	})

	t.Run("CACHE_FALLBACK_KEY from env", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "primary", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, map[string]string{"CACHE_FALLBACK_KEY": "env-fallback"},
			expandValues(map[string]string{
				"primary":      "primary",
				"env-fallback": "env-fallback",
			}),
		)

		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		// primary (with alternate-on-primary) + env-fallback
		require.Len(t, config.CacheExtract[0].Sources, 2)
		assert.Equal(t, "primary", config.CacheExtract[0].Sources[0].Name)
		assert.Equal(t, "env-fallback", config.CacheExtract[0].Sources[1].Name)
	})

	t.Run("skips when no paths", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "no-paths", Policy: spec.CachePolicyPullPush},
		}

		config := buildConfig(t, job, newTestVars(t, nil))
		assert.Empty(t, config.CacheExtract)
	})

	t.Run("skips push-only policy", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "push-only", Paths: []string{"build/"}, Policy: spec.CachePolicyPush},
		}

		config := buildConfig(t, job, newTestVars(t, nil))
		assert.Empty(t, config.CacheExtract)
	})

	t.Run("hashed cache keys", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "my-key", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"my-key": "my-key"}))

		ff := func(name string) bool { return name == featureflags.HashCacheKeys }
		config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

		require.Len(t, config.CacheExtract, 1)
		src := config.CacheExtract[0].Sources[0]
		assert.Equal(t, "my-key", src.Name)
		assert.NotEqual(t, "my-key", src.Key)
		assert.Len(t, src.Key, 64)
	})

	t.Run("key is expanded via variables", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "$BRANCH_NAME", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"$BRANCH_NAME": "feature/cool-thing"}))
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		assert.Equal(t, "feature/cool-thing", config.CacheExtract[0].Sources[0].Name)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, "feature/cool-thing", config.CacheArchive[0].Name)
	})

	t.Run("empty key defaults to jobName/ref", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil)
		config := buildConfig(t, job, vars)

		expectedKey := "test-job/main"
		require.Len(t, config.CacheExtract, 1)
		assert.Equal(t, expectedKey, config.CacheExtract[0].Sources[0].Name)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, expectedKey, config.CacheArchive[0].Name)
	})

	t.Run("empty key default normalizes traversal and leading slashes", func(t *testing.T) {
		cases := []struct {
			name    string
			jobName string
			ref     string
			want    string
		}{
			{"clean inputs", "test-job", "main", "test-job/main"},
			{"job name with traversal", "..", "main", "main"},
			{"ref with traversal", "test-job", "../main", "main"},
			{"job name with leading slash", "/abs/job", "main", "abs/job/main"},
			{"job name with dot segment", "./test-job", "main", "test-job/main"},
			{"empty job name", "", "main", "main"},
		}

		// HashCacheKeys ON exposes the divergence: in that mode the
		// humanKey is the raw key without sanitation (resolved key is
		// sha256(humanKey)). Under FF off the cachekey.Sanitize call
		// downstream normalizes either form, so the bug is invisible.
		ff := func(name string) bool { return name == featureflags.HashCacheKeys }

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				job := baseJob()
				job.JobInfo.Name = tc.jobName
				job.GitInfo.Ref = tc.ref
				job.Cache = []spec.Cache{
					{Key: "", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
				}

				vars := newTestVars(t, nil)
				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				require.Len(t, config.CacheExtract, 1)
				require.NotEmpty(t, config.CacheExtract[0].Sources)
				assert.Equal(t, tc.want, config.CacheExtract[0].Sources[0].Name)
			})
		}
	})

	t.Run("download descriptor receives resolved key not raw key", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "my-cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPull},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"my-cache": "my-cache"}))
		ff := func(f string) bool { return f == featureflags.HashCacheKeys }

		// HashCacheKeys is on, so primary is hashed and the alternate
		// is the unhashed form. The primary descriptor receives the
		// hashed key; the alternate descriptor receives the unhashed.
		var primaryKey, alternateKey string
		config := buildConfig(t, job, vars,
			WithFeatureFlagProvider(ff),
			WithCacheDownloadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				primaryKey = key
				return cacheprovider.Descriptor{}, nil
			}),
			WithAlternateCacheDownloadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				alternateKey = key
				return cacheprovider.Descriptor{}, nil
			}),
		)

		require.Len(t, config.CacheExtract, 1)
		require.Len(t, config.CacheExtract[0].Sources, 1)
		src := config.CacheExtract[0].Sources[0]

		assert.NotEqual(t, "my-cache", src.Key)
		assert.Len(t, src.Key, 64, "primary key under FF on should be sha256 hex")
		assert.Equal(t, "my-cache", src.AlternateKey, "alternate under FF on should be the unhashed key")

		assert.Equal(t, src.Key, primaryKey, "primary descriptor should receive the resolved (hashed) key")
		assert.Equal(t, src.AlternateKey, alternateKey, "alternate descriptor should receive the unhashed key")
	})

	t.Run("sanitized key produces warning", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: `foo\bar`, Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{`foo\bar`: `foo\bar`}))
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		src := config.CacheExtract[0].Sources[0]
		assert.Equal(t, "foo/bar", src.Name)
		assert.Equal(t, "foo/bar", src.Key)
		require.Len(t, src.Warnings, 1)
		assert.Contains(t, src.Warnings[0], `cache key "foo\\bar" sanitized to "foo/bar"`)
	})
}

func TestBuild_CacheExtract_ProtectedFallbackKey(t *testing.T) {
	protectedHash := fmt.Sprintf("%x", sha256.Sum256([]byte("main-protected")))

	tests := map[string]struct {
		fallbackKey   string
		expandedValue string // empty -> identity expansion
		expectBlocked bool
	}{
		"blocked":            {fallbackKey: "some-key-protected", expectBlocked: true},
		"blocked with dots":  {fallbackKey: "some-key-protected. ", expectBlocked: true},
		"blocked uppercase":  {fallbackKey: "MAIN-PROTECTED", expectBlocked: true},
		"blocked mixed case": {fallbackKey: "main-Protected. ", expectBlocked: true},
		"allowed":            {fallbackKey: "some-key-safe", expectBlocked: false},
		"blocked hashed object name": {
			fallbackKey:   protectedHash,
			expectBlocked: true,
		},
		"blocked sharded hashed object name": {
			fallbackKey:   protectedHash[:2] + "/" + protectedHash,
			expectBlocked: true,
		},
		"blocked via variable expansion": {
			fallbackKey:   "$EVIL_VAR",
			expandedValue: "some-key-protected",
			expectBlocked: true,
		},
		"allowed via variable expansion": {
			fallbackKey:   "$SAFE_VAR",
			expandedValue: "some-key-safe",
			expectBlocked: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			job := baseJob()
			job.Cache = []spec.Cache{
				{Key: "primary", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
			}

			expanded := tc.expandedValue
			if expanded == "" {
				expanded = tc.fallbackKey
			}
			expands := map[string]string{
				"primary":      "primary",
				tc.fallbackKey: expanded,
			}

			vars := newTestVars(t, map[string]string{"CACHE_FALLBACK_KEY": tc.fallbackKey},
				expandValues(expands),
			)
			config := buildConfig(t, job, vars)

			require.Len(t, config.CacheExtract, 1)
			// Primary carries its own alternate-key form; user fallbacks
			// remain as separate sources, so blocked/allowed differ by 1.
			if tc.expectBlocked {
				assert.Len(t, config.CacheExtract[0].Sources, 1)
				assert.NotEmpty(t, config.CacheExtract[0].Warnings)
			} else {
				assert.Len(t, config.CacheExtract[0].Sources, 2)
			}
		})
	}

	t.Run("blocked key does not surface sanitization warnings", func(t *testing.T) {
		// A fallback key that both sanitizes (backslash -> slash) and ends
		// in -protected. The block is the actual reason for the drop, so
		// only the block warning should appear -- a sanitization warning
		// would misleadingly suggest the sanitized key was attempted.
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "primary", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush},
		}
		vars := newTestVars(t, map[string]string{"CACHE_FALLBACK_KEY": `foo\bar-protected`},
			expandValues(map[string]string{
				"primary":           "primary",
				`foo\bar-protected`: `foo\bar-protected`,
			}),
		)
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheExtract, 1)
		assert.Len(t, config.CacheExtract[0].Sources, 1)
		for _, w := range config.CacheExtract[0].Warnings {
			assert.NotContains(t, w, "sanitized to",
				"blocked fallback key must not surface sanitization warnings")
		}
		assert.Contains(t, strings.Join(config.CacheExtract[0].Warnings, "\n"), "not allowed to end in")
	})
}

func TestBuild_CacheArchive(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "archive-key", Paths: []string{"dist/"}, Policy: spec.CachePolicyPullPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"archive-key": "archive-key"}))
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, "archive-key", config.CacheArchive[0].Name)
		assert.Equal(t, "archive-key", config.CacheArchive[0].Key)
		assert.Equal(t, []string{"dist/"}, config.CacheArchive[0].Paths)
		assert.True(t, config.CacheArchive[0].OnSuccess)
		assert.False(t, config.CacheArchive[0].OnFailure)
	})

	t.Run("policy filtering", func(t *testing.T) {
		tests := map[string]struct {
			policy        spec.CachePolicy
			expectArchive bool
		}{
			"undefined archives": {policy: spec.CachePolicyUndefined, expectArchive: true},
			"pull-push archives": {policy: spec.CachePolicyPullPush, expectArchive: true},
			"push archives":      {policy: spec.CachePolicyPush, expectArchive: true},
			"pull skips":         {policy: spec.CachePolicyPull, expectArchive: false},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: "cache", Paths: []string{"build/"}, Policy: tc.policy, When: spec.CacheWhenOnSuccess},
				}

				vars := newTestVars(t, nil, expandValues(map[string]string{"cache": "cache"}))
				config := buildConfig(t, job, vars)

				if tc.expectArchive {
					require.Len(t, config.CacheArchive, 1)
				} else {
					assert.Empty(t, config.CacheArchive)
				}
			})
		}
	})

	t.Run("when conditions", func(t *testing.T) {
		tests := map[string]struct {
			when      spec.CacheWhen
			onSuccess bool
			onFailure bool
		}{
			"on_success":                   {when: spec.CacheWhenOnSuccess, onSuccess: true, onFailure: false},
			"on_failure":                   {when: spec.CacheWhenOnFailure, onSuccess: false, onFailure: true},
			"always":                       {when: spec.CacheWhenAlways, onSuccess: true, onFailure: true},
			"empty defaults to on_success": {when: "", onSuccess: true, onFailure: false},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: "cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: tc.when},
				}

				vars := newTestVars(t, nil, expandValues(map[string]string{"cache": "cache"}))
				config := buildConfig(t, job, vars)

				require.Len(t, config.CacheArchive, 1)
				assert.Equal(t, tc.onSuccess, config.CacheArchive[0].OnSuccess)
				assert.Equal(t, tc.onFailure, config.CacheArchive[0].OnFailure)
			})
		}
	})

	t.Run("skips pull-only policy", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "pull-only", Paths: []string{"build/"}, Policy: spec.CachePolicyPull},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"pull-only": "pull-only"}))
		config := buildConfig(t, job, vars)
		assert.Empty(t, config.CacheArchive)
	})

	t.Run("with descriptor", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "upload-cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"upload-cache": "upload-cache"}))

		desc := cacheprovider.Descriptor{
			URL:     "https://storage.example.com/upload",
			Headers: map[string][]string{"X-Custom": {"val"}},
		}

		config := buildConfig(t, job, vars,
			WithCacheUploadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				assert.Equal(t, "upload-cache", key)
				return desc, nil
			}),
		)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, desc.URL, config.CacheArchive[0].Descriptor.URL)
		assert.Equal(t, desc.Headers, config.CacheArchive[0].Descriptor.Headers)
	})

	t.Run("upload descriptor receives resolved key not raw key", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "my-cache", Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"my-cache": "my-cache"}))
		ff := func(f string) bool { return f == featureflags.HashCacheKeys }

		var receivedKey string
		config := buildConfig(t, job, vars,
			WithFeatureFlagProvider(ff),
			WithCacheUploadDescriptor(func(key string) (cacheprovider.Descriptor, error) {
				receivedKey = key
				return cacheprovider.Descriptor{}, nil
			}),
		)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, config.CacheArchive[0].Key, receivedKey,
			"upload descriptor should receive the resolved (hashed) key, not the raw cache key")
		assert.NotEqual(t, "my-cache", receivedKey,
			"with HashCacheKeys on, the descriptor key should be the hash, not the human key")
		assert.Len(t, receivedKey, 64)
	})

	t.Run("max upload size", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "sized", Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"sized": "sized"}))
		config := buildConfig(t, job, vars, WithCacheMaxArchiveSize(100*1024*1024))

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, int64(100*1024*1024), config.CacheArchive[0].MaxUploadedArchiveSize)
	})

	t.Run("redact URL", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "mykey", Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{"mykey": "mykey"}))
		config := buildConfig(t, job, vars, WithCacheRedactURL(true))

		require.Len(t, config.CacheArchive, 1)
		assert.True(t, config.CacheArchive[0].RedactURL)
	})

	t.Run("sanitized key produces warning", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: `path\key`, Paths: []string{"build/"}, Policy: spec.CachePolicyPush, When: spec.CacheWhenOnSuccess},
		}

		vars := newTestVars(t, nil, expandValues(map[string]string{`path\key`: `path\key`}))
		config := buildConfig(t, job, vars)

		require.Len(t, config.CacheArchive, 1)
		assert.Equal(t, "path/key", config.CacheArchive[0].Name)
		require.Len(t, config.CacheArchive[0].Warnings, 1)
		assert.Contains(t, config.CacheArchive[0].Warnings[0], `cache key "path\\key" sanitized to "path/key"`)
	})
}

func TestBuild_ArtifactDownloads(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		job := baseJob()
		job.Dependencies = []spec.Dependency{
			{ID: 456, Token: "dep-token", Name: "build-job", ArtifactsFile: spec.DependencyArtifactsFile{Filename: "artifacts.zip"}},
			{ID: 789, Name: "no-artifact-job"},
		}

		config := buildConfig(t, job, newTestVars(t, nil))

		require.Len(t, config.ArtifactExtract, 1)
		assert.Equal(t, int64(456), config.ArtifactExtract[0].ID)
		assert.Equal(t, "dep-token", config.ArtifactExtract[0].Token)
		assert.Equal(t, "build-job", config.ArtifactExtract[0].ArtifactName)
		assert.Equal(t, "artifacts.zip", config.ArtifactExtract[0].Filename)
	})

	t.Run("skips no filename", func(t *testing.T) {
		job := baseJob()
		job.Dependencies = []spec.Dependency{
			{ID: 789, Name: "no-artifact"},
		}

		config := buildConfig(t, job, newTestVars(t, nil))
		assert.Empty(t, config.ArtifactExtract)
	})

	t.Run("direct download", func(t *testing.T) {
		job := baseJob()
		job.Dependencies = []spec.Dependency{
			{ID: 456, Name: "build-job", ArtifactsFile: spec.DependencyArtifactsFile{Filename: "artifacts.zip"}},
		}

		config := buildConfig(t, job, newTestVars(t, nil))
		require.Len(t, config.ArtifactExtract, 1)
		assert.Nil(t, config.ArtifactExtract[0].DirectDownload, "not set without the option")

		for _, direct := range []bool{true, false} {
			config := buildConfig(t, job, newTestVars(t, nil), WithArtifactDirectDownload(direct))
			require.Len(t, config.ArtifactExtract, 1)
			require.NotNil(t, config.ArtifactExtract[0].DirectDownload)
			assert.Equal(t, direct, *config.ArtifactExtract[0].DirectDownload)
		}
	})
}

func TestBuild_ArtifactUploads(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{
			{
				Name: "my-artifact", Paths: []string{"dist/**"}, Exclude: []string{"dist/temp"},
				ExpireIn: "1 week", Format: spec.ArtifactFormatZip, Type: "archive",
				When: spec.ArtifactWhenOnSuccess,
			},
		}

		config := buildConfig(t, job, newTestVars(t, nil),
			WithArtifactTimeouts(30*time.Minute, 10*time.Minute),
		)

		require.Len(t, config.ArtifactsArchive, 1)
		a := config.ArtifactsArchive[0]
		assert.Equal(t, "my-artifact", a.ArtifactName)
		assert.Equal(t, []string{"dist/**"}, a.Paths)
		assert.Equal(t, []string{"dist/temp"}, a.Exclude)
		assert.Equal(t, "1 week", a.ExpireIn)
		assert.Equal(t, "zip", a.Format)
		assert.Equal(t, "archive", a.Type)
		assert.True(t, a.OnSuccess)
		assert.False(t, a.OnFailure)
		assert.Equal(t, 30*time.Minute, a.Timeout)
		assert.Equal(t, 10*time.Minute, a.ResponseHeaderTimeout)
	})

	t.Run("default when is success", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{{Paths: []string{"output/"}}}

		config := buildConfig(t, job, newTestVars(t, nil))

		require.Len(t, config.ArtifactsArchive, 1)
		assert.True(t, config.ArtifactsArchive[0].OnSuccess)
		assert.False(t, config.ArtifactsArchive[0].OnFailure)
	})

	t.Run("skips no paths", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{{Name: "empty"}}

		config := buildConfig(t, job, newTestVars(t, nil))
		assert.Empty(t, config.ArtifactsArchive)
	})
}

func TestBuild_ArtifactMetadata(t *testing.T) {
	t.Run("generated for zip with flag", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{
			{Paths: []string{"dist/"}, Format: spec.ArtifactFormatZip, When: spec.ArtifactWhenOnSuccess},
		}
		job.Variables = spec.Variables{{Key: "VAR1"}, {Key: "VAR2"}}

		vars := newTestVars(t, map[string]string{"RUNNER_GENERATE_ARTIFACTS_METADATA": "true"})

		config := buildConfig(t, job, vars,
			WithExecutorName("docker"),
			WithRunnerName("my-runner"),
			WithStartedAt(time.Date(2025, 1, 15, 10, 0, 0, 0, time.UTC)),
		)

		require.Len(t, config.ArtifactsArchive, 1)
		meta := config.ArtifactsArchive[0].Metadata
		require.NotNil(t, meta)
		assert.Equal(t, "42", meta.RunnerID)
		assert.Equal(t, "https://gitlab.example.com/group/project", meta.RepoURL)
		assert.Equal(t, "abc123def456", meta.RepoDigest)
		assert.Equal(t, "test-job", meta.JobName)
		assert.Equal(t, "docker", meta.ExecutorName)
		assert.Equal(t, "my-runner", meta.RunnerName)
		assert.Equal(t, "2025-01-15T10:00:00Z", meta.StartedAt)
		assert.Equal(t, "unknown", meta.SchemaVersion)
		assert.Equal(t, []string{"VAR1", "VAR2"}, meta.Parameters)
	})

	t.Run("not generated for non-zip", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{
			{Paths: []string{"dist/"}, Format: spec.ArtifactFormatGzip, When: spec.ArtifactWhenOnSuccess},
		}

		vars := newTestVars(t, map[string]string{"RUNNER_GENERATE_ARTIFACTS_METADATA": "true"})
		config := buildConfig(t, job, vars)

		require.Len(t, config.ArtifactsArchive, 1)
		assert.Nil(t, config.ArtifactsArchive[0].Metadata)
	})

	t.Run("repo url strips userinfo credentials", func(t *testing.T) {
		// The test URL MUST embed userinfo for the NotContains asserts
		// below to mean anything -- with a credential-free URL the
		// asserts pass trivially whether or not the sanitisation runs.
		job := baseJob()
		job.GitInfo.RepoURL = "https://gitlab-ci-token:test-leak-token@gitlab.example.com/group/project.git"
		job.Artifacts = []spec.Artifact{
			{Paths: []string{"dist/"}, Format: spec.ArtifactFormatZip, When: spec.ArtifactWhenOnSuccess},
		}

		vars := newTestVars(t, map[string]string{"RUNNER_GENERATE_ARTIFACTS_METADATA": "true"})
		config := buildConfig(t, job, vars)

		require.Len(t, config.ArtifactsArchive, 1)
		meta := config.ArtifactsArchive[0].Metadata
		require.NotNil(t, meta)
		assert.NotContains(t, meta.RepoURL, "test-leak-token",
			"the userinfo segment of GitInfo.RepoURL must not reach the SLSA artifact metadata")
		assert.NotContains(t, meta.RepoURL, "gitlab-ci-token:",
			"any userinfo prefix from GitInfo.RepoURL must be stripped")
		assert.Equal(t, "https://gitlab.example.com/group/project", meta.RepoURL,
			"sanitized URL should retain scheme, host, and path with `.git` suffix removed")
	})

	t.Run("not generated when flag off", func(t *testing.T) {
		job := baseJob()
		job.Artifacts = []spec.Artifact{
			{Paths: []string{"dist/"}, Format: spec.ArtifactFormatZip, When: spec.ArtifactWhenOnSuccess},
		}

		config := buildConfig(t, job, newTestVars(t, nil))

		require.Len(t, config.ArtifactsArchive, 1)
		assert.Nil(t, config.ArtifactsArchive[0].Metadata)
	})
}

func TestBuild_Cleanup(t *testing.T) {
	vars := newTestVars(t, map[string]string{
		"GIT_STRATEGY":           "clone",
		"GIT_SUBMODULE_STRATEGY": "recursive",
		"GIT_CLEAN_FLAGS":        "-ffdx -e .env",
	})

	ff := func(name string) bool { return name == featureflags.EnableJobCleanup }
	config := buildConfig(t, baseJob(), vars, WithGitCleanConfig(true), WithFeatureFlagProvider(ff))

	assert.Equal(t, "clone", config.Cleanup.GitStrategy)
	assert.Equal(t, "recursive", config.Cleanup.SubmoduleStrategy)
	assert.Equal(t, []string{"-ffdx", "-e", ".env"}, config.Cleanup.GitCleanFlags)
	assert.True(t, config.Cleanup.EnableJobCleanup)
	assert.True(t, config.Cleanup.CleanGitConfig)
}

func TestBuild_FeatureFlags(t *testing.T) {
	t.Run("HashCacheKeys", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: "my-key", Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush, When: spec.CacheWhenOnSuccess},
		}

		tests := map[string]struct {
			enabled  bool
			checkKey func(t *testing.T, name, key string)
		}{
			"off uses sanitized human key": {
				enabled: false,
				checkKey: func(t *testing.T, name, key string) {
					assert.Equal(t, "my-key", name)
					assert.Equal(t, "my-key", key)
					assert.Equal(t, name, key, "name and key should be identical when hashing is off")
				},
			},
			"on uses human name but hashed key": {
				enabled: true,
				checkKey: func(t *testing.T, name, key string) {
					assert.Equal(t, "my-key", name, "human name should be preserved")
					assert.NotEqual(t, name, key, "key should differ from name when hashed")
					assert.Len(t, key, 64, "hashed key should be sha256 hex")
				},
			},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				vars := newTestVars(t, nil, expandValues(map[string]string{"my-key": "my-key"}))
				ff := func(f string) bool { return f == featureflags.HashCacheKeys && tc.enabled }
				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				require.Len(t, config.CacheExtract, 1)
				src := config.CacheExtract[0].Sources[0]
				tc.checkKey(t, src.Name, src.Key)

				require.Len(t, config.CacheArchive, 1)
				tc.checkKey(t, config.CacheArchive[0].Name, config.CacheArchive[0].Key)
			})
		}
	})

	t.Run("HashCacheKeys skips sanitization", func(t *testing.T) {
		job := baseJob()
		job.Cache = []spec.Cache{
			{Key: `foo\bar`, Paths: []string{"build/"}, Policy: spec.CachePolicyPullPush, When: spec.CacheWhenOnSuccess},
		}

		tests := map[string]struct {
			enabled        bool
			expectedName   string
			expectWarnings bool
		}{
			"off sanitizes key": {
				enabled:        false,
				expectedName:   "foo/bar",
				expectWarnings: true,
			},
			"on preserves raw key": {
				enabled:        true,
				expectedName:   `foo\bar`,
				expectWarnings: false,
			},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				vars := newTestVars(t, nil, expandValues(map[string]string{`foo\bar`: `foo\bar`}))
				ff := func(f string) bool { return f == featureflags.HashCacheKeys && tc.enabled }
				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				require.Len(t, config.CacheExtract, 1)
				src := config.CacheExtract[0].Sources[0]
				assert.Equal(t, tc.expectedName, src.Name)
				if tc.expectWarnings {
					assert.NotEmpty(t, src.Warnings)
				} else {
					assert.Empty(t, src.Warnings)
				}
			})
		}
	})

	t.Run("EnableBashExitCodeCheck", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "build", Script: []string{"make"}, When: spec.StepWhenOnSuccess},
		}

		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.EnableBashExitCodeCheck && tc.enabled }
				config := buildConfig(t, job, newTestVars(t, nil), WithFeatureFlagProvider(ff))

				for _, step := range config.Steps {
					assert.Equal(t, tc.expected, step.BashExitCodeCheck)
				}

				assert.Equal(t, tc.expected, config.GetSources.PreCloneStep.BashExitCodeCheck)
				assert.Equal(t, tc.expected, config.GetSources.PostCloneStep.BashExitCodeCheck)
			})
		}
	})

	t.Run("ScriptSections", func(t *testing.T) {
		job := baseJob()
		job.Steps = []spec.Step{
			{Name: "build", Script: []string{"make"}, When: spec.StepWhenOnSuccess},
		}

		tests := map[string]struct {
			ffEnabled     bool
			traceSections bool
			expected      bool
		}{
			"both off":         {ffEnabled: false, traceSections: false, expected: false},
			"ff on, trace off": {ffEnabled: true, traceSections: false, expected: false},
			"ff off, trace on": {ffEnabled: false, traceSections: true, expected: false},
			"both on":          {ffEnabled: true, traceSections: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				j := job
				j.Features = spec.GitlabFeatures{TraceSections: tc.traceSections}

				ff := func(f string) bool { return f == featureflags.ScriptSections && tc.ffEnabled }
				config := buildConfig(t, j, newTestVars(t, nil), WithFeatureFlagProvider(ff))

				for _, step := range config.Steps {
					assert.Equal(t, tc.expected, step.ScriptSections,
						"step %s: ScriptSections should be %v", step.Step, tc.expected)
				}
			})
		}
	})

	t.Run("EnableJobCleanup", func(t *testing.T) {
		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.EnableJobCleanup && tc.enabled }
				config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, tc.expected, config.Cleanup.EnableJobCleanup)
			})
		}
	})

	t.Run("UseGitNativeClone", func(t *testing.T) {
		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.UseGitNativeClone && tc.enabled }
				config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, tc.expected, config.GetSources.UseNativeClone)
			})
		}
	})

	t.Run("UseGitBundleURIs", func(t *testing.T) {
		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.UseGitBundleURIs && tc.enabled }
				config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, tc.expected, config.GetSources.UseBundleURIs)
			})
		}
	})

	t.Run("UseGitProactiveAuth", func(t *testing.T) {
		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.UseGitProactiveAuth && tc.enabled }
				config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, tc.expected, config.GetSources.UseProactiveAuth)
			})
		}
	})

	t.Run("GitURLsWithoutTokens", func(t *testing.T) {
		tests := map[string]struct {
			enabled  bool
			expected bool
		}{
			"off": {enabled: false, expected: false},
			"on":  {enabled: true, expected: true},
		}

		for name, tc := range tests {
			t.Run(name, func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.GitURLsWithoutTokens && tc.enabled }
				config := buildConfig(t, baseJob(), newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, tc.expected, config.GetSources.UseCredentialHelper)
			})
		}
	})

	t.Run("UseExponentialBackoffStageRetry threads to retry-doing stages", func(t *testing.T) {
		tests := map[string]bool{
			"FF on":  true,
			"FF off": false,
		}
		for name, enabled := range tests {
			t.Run(name, func(t *testing.T) {
				job := baseJob()
				job.Cache = []spec.Cache{
					{Key: "k", Paths: []string{"build/"}, Policy: spec.CachePolicyPull},
				}
				job.Dependencies = []spec.Dependency{
					{ID: 1, Token: "t", Name: "a", ArtifactsFile: spec.DependencyArtifactsFile{Filename: "a.zip"}},
				}
				vars := newTestVars(t, nil, expandValues(map[string]string{"k": "k"}))
				ff := func(f string) bool {
					return f == featureflags.UseExponentialBackoffStageRetry && enabled
				}

				config := buildConfig(t, job, vars, WithFeatureFlagProvider(ff))

				assert.Equal(t, enabled, config.GetSources.UseExponentialBackoffStageRetry,
					"GetSources must follow FF")
				require.Len(t, config.CacheExtract, 1)
				assert.Equal(t, enabled, config.CacheExtract[0].UseExponentialBackoffStageRetry,
					"CacheExtract must follow FF")
				require.Len(t, config.ArtifactExtract, 1)
				assert.Equal(t, enabled, config.ArtifactExtract[0].UseExponentialBackoffStageRetry,
					"ArtifactDownload must follow FF")
			})
		}
	})

	t.Run("GetSources.RepoURL is always tokenless", func(t *testing.T) {
		// RepoURL is the URL git stores as origin and must be tokenless
		// regardless of the feature flag state. The API-supplied URL
		// may embed the job token, but the builder strips any user
		// info before publishing. Otherwise stages/get_sources.go would
		// install an insteadOf rule rewriting the tokenless URL back to
		// a token-bearing one, leaking the token into `git remote -v`
		// output, and the token would also be serialized into the
		// step-runner config JSON.
		job := baseJob()
		job.GitInfo.RepoURL = "https://gitlab-ci-token:test-token@gitlab.example.com/group/project.git"

		const expected = "https://gitlab.example.com/group/project.git"

		for _, enabled := range []bool{true, false} {
			t.Run(map[bool]string{true: "on", false: "off"}[enabled], func(t *testing.T) {
				ff := func(f string) bool { return f == featureflags.GitURLsWithoutTokens && enabled }
				config := buildConfig(t, job, newTestVars(t, nil), WithFeatureFlagProvider(ff))
				assert.Equal(t, expected, config.GetSources.RepoURL)
			})
		}
	})
}

func TestBuild_OptionsWiring(t *testing.T) {
	t.Run("ArchiverStagingDir", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil),
			WithArchiverStagingDir("/tmp/staging"),
		)
		assert.Equal(t, "/tmp/staging", config.ArchiverStagingDir)
	})

	t.Run("LoginShell", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil),
			WithLoginShell(true),
		)
		assert.True(t, config.LoginShell)
	})

	t.Run("LoginShell default false", func(t *testing.T) {
		config := buildConfig(t, baseJob(), newTestVars(t, nil))
		assert.False(t, config.LoginShell)
	})
}
