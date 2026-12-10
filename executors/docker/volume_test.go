//go:build !integration

package docker

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/volumes/parser"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
)

func TestCacheVolumeProtected(t *testing.T) {
	protected, unprotected := true, false

	tests := map[string]struct {
		gitInfoProtected *bool
		refProtectedVar  string
		cacheKeys        []string
		emptyCache       bool
		fallbackKeys     []string
		want             bool
	}{
		"no cache, unprotected ref":        {gitInfoProtected: &unprotected, want: false},
		"no cache, protected ref":          {gitInfoProtected: &protected, want: true},
		"no cache, legacy var fallback":    {refProtectedVar: "true", want: true},
		"empty cache slice, protected ref": {gitInfoProtected: &protected, emptyCache: true, want: true},
		"setting off, protected ref":       {gitInfoProtected: &protected, cacheKeys: []string{"blammo"}, want: false},
		"setting off, unprotected ref":     {gitInfoProtected: &unprotected, cacheKeys: []string{"blammo"}, want: false},
		// With the setting off, GitLab sends key: "" as-is.
		"setting off, empty key":             {gitInfoProtected: &protected, cacheKeys: []string{""}, want: false},
		"keyed job ignores ref (legacy var)": {refProtectedVar: "true", cacheKeys: []string{"blammo"}, want: false},
		"setting on, protected ref":          {gitInfoProtected: &protected, cacheKeys: []string{"blammo-protected"}, want: true},
		"setting on, unprotected ref":        {gitInfoProtected: &unprotected, cacheKeys: []string{"blammo-non_protected"}, want: false},
		"setting on, unprotected ref, maintainer protected cache": {
			gitInfoProtected: &unprotected, cacheKeys: []string{"blammo-protected"}, want: false,
		},
		"setting on, protected ref, unprotect": {
			gitInfoProtected: &protected, cacheKeys: []string{"blammo-non_protected"}, want: false,
		},
		"setting on, mixed unprotect and normal": {
			gitInfoProtected: &protected, cacheKeys: []string{"a-non_protected", "b-protected"}, want: true,
		},
		"setting on, jobs cache index then suffix": {
			gitInfoProtected: &protected, cacheKeys: []string{"blammo-3-protected"}, want: true,
		},
		"setting off, whitespace key": {gitInfoProtected: &protected, cacheKeys: []string{" "}, want: false},
		// Keys are compared exactly as received: no trimming.
		"setting off, trailing space after literal suffix": {
			gitInfoProtected: &protected, cacheKeys: []string{"x-protected "}, want: false,
		},
		// With the setting on, GitLab sends key: "" as the bare suffix.
		"setting on, empty key, protected ref":   {gitInfoProtected: &protected, cacheKeys: []string{"-protected"}, want: true},
		"setting on, empty key, unprotected ref": {gitInfoProtected: &unprotected, cacheKeys: []string{"-non_protected"}, want: false},
		"setting on, unprotected ref, maintainer mixed": {
			gitInfoProtected: &unprotected, cacheKeys: []string{"a-non_protected", "b-protected"}, want: false,
		},
		// Only the primary keys decide; fallback keys are not read.
		"setting on, protected ref, fallback keys not read": {
			gitInfoProtected: &protected, cacheKeys: []string{"k-non_protected"}, fallbackKeys: []string{"k-protected"}, want: false,
		},
		// Key text can't raise an unprotected ref's protection.
		"setting off, unprotected ref, literal -protected key": {
			gitInfoProtected: &unprotected, cacheKeys: []string{"build-protected"}, want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			build := &common.Build{}
			build.GitInfo.Protected = tt.gitInfoProtected
			if tt.refProtectedVar != "" {
				build.Variables = spec.Variables{{Key: "CI_COMMIT_REF_PROTECTED", Value: tt.refProtectedVar}}
			}
			if tt.emptyCache {
				build.Cache = spec.Caches{}
			}
			for _, key := range tt.cacheKeys {
				build.Cache = append(build.Cache, spec.Cache{Key: key, FallbackKeys: tt.fallbackKeys})
			}

			assert.Equal(t, tt.want, cacheVolumeProtected(build))
		})
	}
}

// TestCreateVolumesManagerProtectionWiring pins which build property feeds each protection field: ref protection
// decides the working-tree volume, cacheVolumeProtected decides the cache volume. A protected ref with an unsuffixed
// (or -non_protected) cache key makes the two differ, so it is the case that catches a swap.
func TestCreateVolumesManagerProtectionWiring(t *testing.T) {
	const buildDir = "/builds/group/project"
	protected, unprotected := true, false

	tests := map[string]struct {
		gitInfoProtected   *bool
		cacheKey           string
		wantBuildProtected bool
		wantCacheProtected bool
	}{
		"protected ref, unsuffixed cache key": {
			gitInfoProtected: &protected, cacheKey: "k", wantBuildProtected: true, wantCacheProtected: false,
		},
		"protected ref, protected cache key": {
			gitInfoProtected: &protected, cacheKey: "k-protected", wantBuildProtected: true, wantCacheProtected: true,
		},
		"unprotected ref, unsuffixed cache key": {
			gitInfoProtected: &unprotected, cacheKey: "k", wantBuildProtected: false, wantCacheProtected: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dockerClient := docker.NewMockClient(t)
			e := executorWithMockClient(dockerClient)
			e.Build.Runner = &common.RunnerConfig{}
			e.Build.BuildDir = buildDir
			e.Build.GitInfo.Protected = tt.gitInfoProtected
			e.Build.Cache = spec.Caches{{Key: tt.cacheKey}}
			e.Config.Docker = &common.DockerConfig{}

			require.NoError(t, e.dockerConnector.Connect(t.Context(), common.ExecutorPrepareOptions{}, e))
			e.volumeParser = parser.NewLinuxParser(e.ExpandValue)
			require.NoError(t, e.createLabeler())
			require.NoError(t, e.createVolumesManager())

			protectedByDestination := map[string]bool{}
			dockerClient.On("VolumeCreate", mock.Anything, mock.Anything).
				Return(func(_ context.Context, opts client.VolumeCreateOptions) (volume.Volume, error) {
					protectedByDestination[opts.Labels["com.gitlab.gitlab-runner.destination"]] =
						strings.HasSuffix(opts.Name, "-protected")
					return volume.Volume{Name: opts.Name}, nil
				}).
				Twice()

			require.NoError(t, e.volumesManager.Create(t.Context(), buildDir))
			require.NoError(t, e.volumesManager.Create(t.Context(), "/cache"))

			assert.Equal(t, map[string]bool{
				buildDir: tt.wantBuildProtected,
				"/cache": tt.wantCacheProtected,
			}, protectedByDestination)
		})
	}
}
