package docker

import (
	"slices"
	"strings"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/volumes"
)

const protectedCacheKeySuffix = "-protected"

// cacheVolumeProtected reports whether the job's cache volumes must be separated from non-protected refs.
//
// Ref protection comes from GitLab, so it decides first: a job on an unprotected ref never mounts the protected
// volume, whatever its cache keys say. Otherwise keys can only lower protection. With "Use separate caches for
// protected branches" on, Ci::Build#apply_cache_protection_suffix ends every key with -protected or -non_protected;
// with it off, or with cache:unprotect, no key ends with -protected and the job shares the unprotected volume.
// Jobs without cache entries stay on the protected volume (https://gitlab.com/gitlab-org/gitlab/-/issues/547332).
// The raw (unexpanded) key is checked on purpose so CI variables cannot influence the decision.
func cacheVolumeProtected(build *common.Build) bool {
	if !build.IsProtected() {
		return false
	}

	if len(build.Cache) == 0 {
		return true
	}

	return slices.ContainsFunc(build.Cache, func(c spec.Cache) bool {
		return strings.HasSuffix(c.Key, protectedCacheKeySuffix)
	})
}

var createVolumesManager = func(e *executor) (volumes.Manager, error) {
	config := volumes.ManagerConfig{
		CacheDir:       e.Config.Docker.CacheDir,
		BasePath:       e.Build.FullProjectDir(),
		UniqueName:     e.Build.ProjectRealUniqueName(),
		TemporaryName:  e.getProjectUniqRandomizedName(),
		DisableCache:   e.Config.Docker.DisableCache,
		Driver:         e.Config.Docker.VolumeDriver,
		DriverOpts:     e.Config.Docker.VolumeDriverOps,
		Protected:      e.Build.IsProtected(),
		CacheProtected: cacheVolumeProtected(e.Build),
	}

	if e.newVolumePermissionSetter != nil {
		setter, err := e.newVolumePermissionSetter()
		if err != nil {
			return nil, err
		}
		config.PermissionSetter = setter
	}

	volumesManager := volumes.NewManager(&e.BuildLogger, e.volumeParser, e.dockerConn, config, e.labeler)

	return volumesManager, nil
}

func (e *executor) createVolumesManager() error {
	vm, err := createVolumesManager(e)
	if err != nil {
		return err
	}

	e.volumesManager = vm

	return nil
}
