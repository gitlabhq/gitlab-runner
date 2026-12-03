package shells

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/gitlab-org/gitlab-runner/cache"
	"gitlab.com/gitlab-org/gitlab-runner/cache/cachekey"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/tls"
	url_helpers "gitlab.com/gitlab-org/gitlab-runner/helpers/url"
)

const (
	// When umask is disabled for the Kubernetes executor,
	// a hidden file, .gitlab-build-uid-gid, is created in the `builds_dir` directory to assist the helper container
	// in retrieving the build image's configured `uid:gid`.
	// This information is then applied to the working directories to prevent them from being writable by anyone.
	BuildUidGidFile           = ".gitlab-build-uid-gid"
	StartupProbeFile          = ".gitlab-startup-marker"
	gitlabEnvFileName         = "gitlab_runner_env"
	gitlabCacheEnvFileName    = "gitlab_runner_cache_env"
	gitDir                    = ".git"
	gitTemplateDir            = "git-template"
	defaultFetchRefspec       = "+refs/heads/*:refs/remotes/origin/*"
	gitMinVersionCloneWithRef = "2.49"
)

// probedGitConfigs are the settings git probes from the filesystem when it creates a repository, with the value that
// differs from git's default when the key is missing.
var probedGitConfigs = [][2]string{
	{"core.filemode", "false"},
	{"core.ignorecase", "true"},
	{"core.symlinks", "false"},
	{"core.precomposeunicode", "true"},
}

const (
	// externalGitConfigFile is the base name for externalized git config.
	// The externalized config file holds
	//	- config specific for the repo
	//	- insteadOf configs
	// so that we can
	//	- drop creds in there, without exposing them inside the build dir
	//	- support alternative URL formats (git+ssh, ...) for repo
	externalGitConfigFile = ".gitlab-runner.ext.conf"

	// globalGitConfigSeedFile is the base name of the file GIT_CONFIG_GLOBAL
	// points at when FF_GIT_URLS_WITHOUT_TOKENS=true, so externalGitConfigFile
	// reaches every git invocation in the job, not just those inside the
	// project dir. Seeded with includes for the user's global config and
	// externalGitConfigFile; the job's "git config --global" writes also land
	// here. Never holds credentials.
	globalGitConfigSeedFile = ".glr.gconf"

	// credHelperCommand is the command to use as a git credential helper to pull credentials from the environment.
	// git always comes (or depends) on a POSIX shell, so any helper can rely on that, regardless of the OS, git distribution, ...
	credHelperCommand = `!f(){ if [ "$1" = "get" ] ; then echo "password=${CI_JOB_TOKEN}" ; fi ; } ; f`

	// envVarExternalGitConfigFile is the environment variable name for the variable holding the **absolute** path to the
	// externalized git configuration. This can only be known at runtime (e.g. see: relative builds_dir), and therefore
	// needs to be set up when the main repo is configured/pulled, so that it can then be used explicitly for submodule
	// operations with auth.
	envVarExternalGitConfigFile = "GLR_EXT_GIT_CONFIG_PATH"
)

var errUnknownGitStrategy = errors.New("unknown GIT_STRATEGY")

type stringQuoter func(string) string

func doubleQuote(s string) string {
	return `"` + s + `"`
}

type AbstractShell struct{}

func (b *AbstractShell) GetFeatures(features *common.FeaturesInfo) {
	features.Artifacts = true
	features.UploadMultipleArtifacts = true
	features.UploadRawArtifacts = true
	features.Cache = true
	features.FallbackCacheKeys = true
	features.Refspecs = true
	features.Masking = true
	features.RawVariables = true
	features.ArtifactsExclude = true
	features.MultiBuildSteps = true
	features.VaultSecrets = true
	features.ReturnExitCode = true
}

func (b *AbstractShell) writeCdBuildDir(w ShellWriter, info common.ShellScriptInfo) {
	w.Cd(info.Build.FullProjectDir())
}

type cacheConfig struct {
	// the human readable key, which can be used for logging. It might be sanitized, if not running in hasehd mode.
	HumanKey string
	// the hashed key, which can be used to build URLs. It might be the same as the human-readable key, if not running in
	// hashed mode.
	HashedKey string
	// the archive file path, where the local cache is (to be) stored.
	ArchiveFile string
	// (temporary) the alternate archive file path for the "other" naming scheme.
	// When FF_HASH_CACHE_KEYS is enabled, this is the unhashed path (used to upgrade an existing unhashed artifact).
	// When FF_HASH_CACHE_KEYS is disabled, this is the hashed path (used to downgrade an existing hashed artifact).
	AlternateArchiveFile string
	// (temporary) the cache key for the alternate URL (the "other" naming scheme).
	// Used to fetch the alternate blob's timestamp for comparison during cache download.
	AlternateKey string
}

// cacheAlternateKey returns the "other" archive key relative to the current FF_HASH_CACHE_KEYS setting.
// When hashing is enabled, the alternate is the sanitized (human-readable) key, which is where runners with
// hashing disabled store the archive. humanKey is unsanitized in that case, so it must not be used as a path
// as-is. If the key cannot be sanitized, no unhashed archive can exist, and the primary hashed key is returned.
// When hashing is disabled, the alternate is the SHA256-hashed key.
func cacheAlternateKey(humanKey string, hashEnabled bool) string {
	sha256Key := fmt.Sprintf("%x", sha256.Sum256([]byte(humanKey)))
	if hashEnabled {
		sanitized, err := cachekey.Sanitize(humanKey)
		if err != nil {
			return sha256Key
		}
		return sanitized
	}
	return sha256Key
}

// getArchivePath returns the local archive path for a cache key. It rejects keys that resolve outside the cache
// directory.
func getArchivePath(build *common.Build, key string) (string, error) {
	var err error
	file := path.Join(build.CacheDir, key, "cache.zip")
	if !strings.HasPrefix(file, path.Clean(build.CacheDir)+"/") {
		return "", fmt.Errorf("computed cache path outside of cache directory")
	}
	if !build.IsFeatureFlagOn(featureflags.UsePowershellPathResolver) {
		file, err = filepath.Rel(build.BuildDir, file)
		if err != nil {
			return "", fmt.Errorf("inability to make the cache file path relative to the build directory (is the build directory absolute?)")
		}
	}
	return file, err
}

// newCacheConfig creates a cacheConfig for a provided build and userKey.
// If the userKey is empty, it is defaulted to `${jobName}/${gitRef}`.
// Based on the build configuration (ie. FFs), the cacheConfig provides either a sanitized/human-readable cache
// key, or raw/hashed cache key.
// Additionally, keyChecks can be provided, which validate cache keys just after sanitation.
func newCacheConfig(build *common.Build, userKey string, keyChecks ...func(string) bool) (*cacheConfig, string, error) {
	if build.CacheDir == "" {
		return nil, "", fmt.Errorf("unset cache directory")
	}

	rawKey := path.Join("/", build.JobInfo.Name, build.GitInfo.Ref)[1:]
	if userKey != "" {
		rawKey = build.GetAllVariables().ExpandValue(userKey)
	}

	hasher := func(s string) string { return s }
	sanitizer := cachekey.Sanitize
	// if hash key support is enabled, we don't need to sanitize keys anymore
	if build.IsFeatureFlagOn(featureflags.HashCacheKeys) {
		hasher = func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
		sanitizer = func(s string) (string, error) { return s, nil }
	}

	var warning string
	humanKey, err := sanitizer(rawKey)
	switch {
	case err != nil:
		warning = err.Error()
	case humanKey != rawKey:
		warning = fmt.Sprintf("cache key %q sanitized to %q", rawKey, humanKey)
	}

	// alternateKey is always the "other" naming scheme relative to the current FF setting:
	// - FF ON:  primary=hashed, alternate=unhashed → enables upgrade of old unhashed artifacts
	// - FF OFF: primary=unhashed, alternate=hashed → enables downgrade of old hashed artifacts
	hashEnabled := build.IsFeatureFlagOn(featureflags.HashCacheKeys)
	hashedKey := hasher(humanKey)
	alternateKey := cacheAlternateKey(humanKey, hashEnabled)

	// With hashing enabled, humanKey is unsanitized but the alternate key is its sanitized form, which can differ in
	// what a check looks at (e.g. a suffix), so both must pass. Without hashing, or when the key has no alternate
	// form, the alternate is a hash and is not checked.
	checkAlternate := hashEnabled && alternateKey != hashedKey

	for _, check := range keyChecks {
		if !check(humanKey) || (checkAlternate && !check(alternateKey)) {
			// if a key check does not succeed, we drop out immediately
			return nil, warning, nil
		}
	}

	if humanKey == "" {
		return nil, warning, fmt.Errorf("empty cache key")
	}

	archiveFile, err := getArchivePath(build, hashedKey)
	if err != nil {
		return nil, warning, err
	}

	alternateArchiveFile, err := getArchivePath(build, alternateKey)
	if err != nil {
		return nil, warning, err
	}

	cacheConfig := &cacheConfig{
		HumanKey:             humanKey,
		HashedKey:            hashedKey,
		ArchiveFile:          archiveFile,
		AlternateArchiveFile: alternateArchiveFile,
		AlternateKey:         alternateKey,
	}

	return cacheConfig, warning, nil
}

func (b *AbstractShell) guardRunnerCommand(w ShellWriter, runnerCommand string, action string, f func()) {
	if runnerCommand == "" {
		w.Warningf("%s is not supported by this executor.", action)
		return
	}

	w.IfCmd(runnerCommand, "--version")
	f()
	w.Else()
	w.Warningf("Missing %s. %s is disabled.", runnerCommand, action)
	w.EndIf()
}

func (b *AbstractShell) cacheExtractor(ctx context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	skipRestoreCache := true

	for _, cacheOptions := range info.Build.Cache {
		// Create list of files to extract
		var archiverArgs []string
		for _, path := range cacheOptions.Paths {
			archiverArgs = append(archiverArgs, "--path", path)
		}

		if cacheOptions.Untracked {
			archiverArgs = append(archiverArgs, "--untracked")
		}

		// Skip restoring cache if no cache is defined
		if len(archiverArgs) < 1 {
			continue
		}

		skipRestoreCache = false

		// Skip extraction if no cache is defined
		cacheConfig, warning, err := newCacheConfig(info.Build, cacheOptions.Key)
		if warning != "" {
			w.Warningf("%s", warning)
		}
		if err != nil {
			w.Noticef("Skipping cache extraction due to %v", err)
			continue
		}

		cacheOptions.Policy = spec.CachePolicy(info.Build.GetAllVariables().ExpandValue(string(cacheOptions.Policy)))

		if ok, err := cacheOptions.CheckPolicy(spec.CachePolicyPull); err != nil {
			return fmt.Errorf("%w for %s", err, cacheConfig.HumanKey)
		} else if !ok {
			w.Noticef("Not downloading cache %s due to policy", cacheConfig.HumanKey)
			continue
		}

		b.extractCacheOrFallbackCachesWrapper(ctx, w, info, *cacheConfig, cacheOptions)
	}

	if skipRestoreCache {
		return common.ErrSkipBuildStage
	}

	// Caches and artifacts are managed in the helper container, thus all files
	// would be owned by the user of the helper container.
	// We want all the files to be owned by the user of the build container. Thus we
	// change the ownership in the helper container (to the uid/gid we discovered via
	// the `init-build-uid-gid-collector` container) before the build in the build
	// container runs.
	// We change the directories
	// - project root dir, after extracting the cache/artifact files
	// - the cache dir
	// so that all dirs/files eventually have the correct ownership.
	b.changeFilesOwnership(w, info, info.Build.CacheDir, info.Build.RootDir)

	return nil
}

func (b *AbstractShell) extractCacheOrFallbackCachesWrapper(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
	initialCacheConfig cacheConfig,
	cacheOptions spec.Cache,
) {
	// the "default" cache key
	cacheConfigs := []cacheConfig{initialCacheConfig}

	build := info.Build
	buildVars := build.GetAllVariables()
	addCacheConfig := func(key string, keyChecks ...func(s string) bool) {
		if key == "" {
			return
		}
		cc, warning, err := newCacheConfig(build, key, keyChecks...)
		if warning != "" {
			w.Warningf("%s", warning)
		}
		if err != nil {
			w.Noticef("Skipping cache extraction due to %v", err)
			return
		}
		if cc != nil {
			cacheConfigs = append(cacheConfigs, *cc)
		}
	}

	// the fallback cache keys from the cache config
	for _, cacheKey := range cacheOptions.FallbackKeys {
		addCacheConfig(buildVars.ExpandValue(cacheKey))
	}

	// the fallback key from CACHE_FALLBACK_KEY
	blockProtectedFallback := func(key string) bool {
		const blockedSuffix = "-protected"
		// Local cache directories can be on a case-insensitive file system, where a key such as `MAIN-PROTECTED`
		// resolves to the archive of `main-protected`.
		trimmedKey := strings.ToLower(strings.TrimRight(key, ". "))
		allowed := !strings.HasSuffix(trimmedKey, blockedSuffix)
		if !allowed {
			w.Warningf("CACHE_FALLBACK_KEY %q not allowed to end in %q", key, blockedSuffix)
		}
		// Used unhashed, a key shaped like a hashed object name resolves to the cache of a protected key that hashes to
		// it, which the suffix check cannot see.
		if allowed && cachekey.IsHashedObjectName(key) {
			w.Warningf("CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", key)
			allowed = false
		}
		return allowed
	}
	addCacheConfig(buildVars.Value("CACHE_FALLBACK_KEY"), blockProtectedFallback)

	// Execute cache-extractor command. Failure is not fatal.
	b.guardRunnerCommand(w, info.RunnerCommand, "Extracting cache", func() {
		b.addExtractCacheCommand(ctx, w, info, cacheConfigs, cacheOptions.Paths)
	})
}

func (b *AbstractShell) addExtractCacheCommand(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
	cacheConfigs []cacheConfig,
	cachePaths []string,
) {
	cacheConfig := cacheConfigs[0]

	args := []string{
		"cache-extractor",
		"--file", cacheConfig.ArchiveFile,
		"--timeout", strconv.Itoa(info.Build.GetCacheRequestTimeout()),
	}

	if info.Build.Runner.Cache != nil && info.Build.Runner.Cache.RedactURL {
		args = append(args, "--redact-url")
	}

	w.Noticef("Checking cache for %s...", cacheConfig.HumanKey)

	extraArgs, env, err := getCacheDownloadURLAndEnv(ctx, info.Build, cacheConfig.HashedKey)
	args = append(args, extraArgs...)
	if err != nil {
		w.Warningf("Failed to obtain environment for cache %s: %v", cacheConfig.HumanKey, err)
	}
	if env != nil {
		cacheEnvFilename := b.writeCacheExports(w, env)
		args = append(args, "--env-file", cacheEnvFilename)
		defer w.RmFile(cacheEnvFilename)
	}

	// The alternate key equals the primary key when the key has no alternate form.
	if cacheConfig.AlternateKey != cacheConfig.HashedKey {
		alternateURLArgs, alternateErr := getAlternateCacheDownloadURL(ctx, info.Build, cacheConfig.AlternateKey)
		if alternateErr != nil {
			w.Warningf("Failed to obtain alternate URL for cache %s: %v", cacheConfig.HumanKey, alternateErr)
		} else {
			args = append(args, alternateURLArgs...)
		}
	}

	w.IfCmdWithOutput(info.RunnerCommand, args...)
	w.Noticef("Successfully extracted cache")
	w.Else()
	w.Warningf("Failed to extract cache")

	// When extraction fails, remove the cache directories to avoid problems in cases
	// where archives may have been partially extracted, leaving the cache in an inconsistent
	// state. If we attempt to extract from fallback caches below, we'll remove the same set
	// of directories if that fails.
	if info.Build.IsFeatureFlagOn(featureflags.CleanUpFailedCacheExtract) {
		for _, cachePath := range cachePaths {
			w.Printf("Removing %s", cachePath)
			w.RmDir(cachePath)
		}
	}

	// We check that there is another key than the one we just used
	if len(cacheConfigs) > 1 {
		b.addExtractCacheCommand(ctx, w, info, cacheConfigs[1:], cachePaths)
	}
	w.EndIf()
}

// getAlternateCacheDownloadURL returns the URL args for the alternate cache key, using "--alternate-url" or
// "--alternate-gocloud-url". The alternate blob shares the same backend credentials as the primary, so no
// additional env is returned.
func getAlternateCacheDownloadURL(ctx context.Context, build *common.Build, cacheKey string) ([]string, error) {
	// The alternate key was uploaded under the opposite FF setting, so its object path uses the opposite sharding scheme.
	alternateSharded := !build.IsFeatureFlagOn(featureflags.HashCacheKeys)
	adapter := cache.GetAdapter(build.Runner.Cache, build.GetBuildTimeout(), build.Runner.ShortDescription(), fmt.Sprintf("%d", build.JobInfo.ProjectID), cacheKey, alternateSharded)

	goCloudURL, err := adapter.GetGoCloudURL(ctx, false)
	if err != nil {
		return nil, err
	}
	if goCloudURL.URL != nil {
		return []string{"--alternate-gocloud-url", goCloudURL.URL.String()}, nil
	}

	if url := adapter.GetDownloadURL(ctx); url.URL != nil {
		args := []string{"--alternate-url", url.URL.String()}
		if headURL := adapter.GetHeadURL(ctx); headURL.URL != nil {
			args = append(args, "--alternate-head-url", headURL.URL.String())
		}
		return args, nil
	}

	return nil, nil
}

// getCacheDownloadURLAndEnv will first try to generate the GoCloud URL if it's
// available then fallback to a pre-signed URL.
func getCacheDownloadURLAndEnv(ctx context.Context, build *common.Build, cacheKey string) ([]string, map[string]string, error) {
	adapter := cache.GetAdapter(build.Runner.Cache, build.GetBuildTimeout(), build.Runner.ShortDescription(), fmt.Sprintf("%d", build.JobInfo.ProjectID), cacheKey, build.IsFeatureFlagOn(featureflags.HashCacheKeys))

	// Prefer Go Cloud URL if supported
	goCloudURL, err := adapter.GetGoCloudURL(ctx, false)

	if goCloudURL.URL != nil {
		return []string{"--gocloud-url", goCloudURL.URL.String()}, goCloudURL.Environment, err
	}

	if url := adapter.GetDownloadURL(ctx); url.URL != nil {
		args := []string{"--url", url.URL.String()}
		if headURL := adapter.GetHeadURL(ctx); headURL.URL != nil {
			args = append(args, "--head-url", headURL.URL.String())
		}
		return args, nil, nil
	}

	return []string{}, nil, nil
}

func (b *AbstractShell) downloadArtifacts(w ShellWriter, job spec.Dependency, info common.ShellScriptInfo) {
	args := []string{
		"artifacts-downloader",
		"--url",
		info.Build.Runner.URL,
		"--token",
		job.Token,
		"--id",
		strconv.FormatInt(job.ID, 10),
		"--direct-download=" + strconv.FormatBool(info.Build.Settings().ArtifactDirectDownload),
	}

	w.Noticef("Downloading artifacts for %s (%d)...", job.Name, job.ID)
	w.Command(info.RunnerCommand, args...)
}

func (b *AbstractShell) jobArtifacts(info common.ShellScriptInfo) (otherJobs []spec.Dependency) {
	for _, otherJob := range info.Build.Dependencies {
		if otherJob.ArtifactsFile.Filename == "" {
			continue
		}

		otherJobs = append(otherJobs, otherJob)
	}
	return
}

func (b *AbstractShell) downloadAllArtifacts(w ShellWriter, info common.ShellScriptInfo) error {
	otherJobs := b.jobArtifacts(info)
	if len(otherJobs) == 0 {
		return common.ErrSkipBuildStage
	}

	b.guardRunnerCommand(w, info.RunnerCommand, "Artifacts downloading", func() {
		for _, otherJob := range otherJobs {
			b.downloadArtifacts(w, otherJob, info)
		}
	})

	// Caches and artifacts are managed in the helper container, thus all files
	// would be owned by the user of the helper container.
	// We want all the files to be owned by the user of the build container. Thus we
	// change the ownership in the helper container (to the uid/gid we discovered via
	// the `init-build-uid-gid-collector` container) before the build in the build
	// container runs.
	// We change the directories
	// - project root dir, after extracting the cache/artifact files
	// - the cache dir
	// so that all dirs/files eventually have the correct ownership.
	b.changeFilesOwnership(w, info, info.Build.CacheDir, info.Build.RootDir)

	return nil
}

func (b *AbstractShell) writePrepareScript(_ context.Context, w ShellWriter, _ common.ShellScriptInfo) error {
	w.RmFile(w.TmpFile(gitlabEnvFileName))
	w.RmFile(w.TmpFile("masking.db"))
	return nil
}

func (b *AbstractShell) writeGetSourcesScript(_ context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	b.writeExports(w, info)

	w.Variable(spec.Variable{Key: "GIT_TERMINAL_PROMPT", Value: "0"})
	w.Variable(spec.Variable{Key: "GCM_INTERACTIVE", Value: "Never"})

	if err := b.setupTokenlessGitConfig(w, info.Build); err != nil {
		return err
	}

	if !info.Build.IsSharedEnv() {
		b.writeGitSSLConfig(w, info.Build, []string{"--global"})
	}

	b.guardGetSourcesScriptHooks(w, info, "pre_clone_script", func() []string {
		var s []string

		if info.PreGetSourcesScript != "" {
			s = append(s, info.PreGetSourcesScript)
		}

		h := info.Build.Hooks.Get(spec.HookPreGetSourcesScript)
		if len(h.Script) > 0 {
			s = append(s, h.Script...)
		}

		return s
	})

	if err := b.writeCloneFetchCmds(w, info); err != nil {
		return err
	}

	if err := b.writeSubmoduleUpdateCmds(w, info); err != nil {
		return err
	}

	b.guardGetSourcesScriptHooks(w, info, "post_clone_script", func() []string {
		var s []string

		h := info.Build.Hooks.Get(spec.HookPostGetSourcesScript)
		if len(h.Script) > 0 {
			s = append(s, h.Script...)
		}

		if info.PostGetSourcesScript != "" {
			s = append(s, info.PostGetSourcesScript)
		}

		return s
	})

	b.changeFilesOwnership(w, info, info.Build.RootDir)

	b.writeClearGitCredentials(w, info.Build)

	return nil
}

const (
	// Short probe timeouts so a blackholed route fails fast instead of eating
	// the whole canary window.
	bootVerifyProbeTimeout        = 15 * time.Second
	bootVerifyCacheTimeoutMinutes = 1

	// The git HTTP endpoint probed under the server URL. GitLab answers 401
	// for unauthenticated git requests before any existence check, so no real
	// project is needed. Probing the git path instead of / catches gateways
	// that serve / but misroute git traffic.
	bootVerifyProbePath = "/boot-verify/this-does-not-exist.git/info/refs?service=git-upload-pack"
)

// writeBootVerifyProbesScript emits the boot-verify network probes. They run
// as their own build stage in the helper environment, the network location
// real checkouts and cache transfers use, and a failing command there fails
// the build.
func (b *AbstractShell) writeBootVerifyProbesScript(ctx context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	if !info.Build.Synthetic {
		return common.ErrSkipBuildStage
	}
	bootVerify := info.Build.Runner.GetBootVerify()
	if bootVerify == nil ||
		(!bootVerify.VerifyHelperVersion && !bootVerify.VerifyServerURL && !bootVerify.VerifyCache) {
		return common.ErrSkipBuildStage
	}

	b.writeExports(w, info)

	if bootVerify.VerifyHelperVersion {
		if info.RunnerCommand == "" {
			return errors.New("boot-verify helper version check: no runner helper binary available in this executor")
		}
		// First: the other probes run through the same binary, and a version
		// mismatch explains their failures.
		w.Noticef("boot-verify: verifying helper version matches %s...", common.AppVersion.Version)
		w.Command(info.RunnerCommand, "verify-version", "--expected", common.AppVersion.Version)
	}

	if bootVerify.VerifyServerURL {
		if err := b.writeBootVerifyServerURLProbe(w, info); err != nil {
			return err
		}
	}

	if bootVerify.VerifyCache {
		if err := b.writeBootVerifyCacheProbe(ctx, w, info); err != nil {
			return err
		}
	}

	return nil
}

func (b *AbstractShell) writeBootVerifyServerURLProbe(w ShellWriter, info common.ShellScriptInfo) error {
	target := info.Build.Runner.CloneURL
	if target == "" {
		target = info.Build.Runner.URL
	}
	if target == "" {
		return errors.New("boot-verify server URL probe: runner has neither clone_url nor url")
	}
	if info.RunnerCommand == "" {
		return errors.New("boot-verify server URL probe: no runner helper binary available in this executor")
	}

	probeURL := strings.TrimRight(target, "/") + bootVerifyProbePath
	args := []string{
		"probe-url",
		"--url", probeURL,
		"--timeout", strconv.Itoa(int(bootVerifyProbeTimeout.Seconds())),
	}
	switch {
	case info.Build.Runner.GetBootVerify().VerifyServerURLInsecure:
		args = append(args, "--insecure")
	case info.Build.GetCITLSVariables().Get(tls.VariableCAFile) != "":
		// writeExports wrote the file variable to disk earlier.
		args = append(args, "--ca-file", w.TmpFile(tls.VariableCAFile))
	}

	w.Noticef("boot-verify: probing server URL %s...", probeURL)
	w.Command(info.RunnerCommand, args...)

	return nil
}

// Unlike the real cache stages, cache probe failures are fatal. The canary
// key is unique per boot, so the download only succeeds if this canary's
// upload persisted, and concurrent canaries from manager replicas cannot
// interfere. The adapters have no delete; retention is left to the bucket's
// lifecycle policy, and each object is a few hundred bytes.
func (b *AbstractShell) writeBootVerifyCacheProbe(ctx context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	build := info.Build
	if build.Runner.Cache == nil {
		w.Noticef("boot-verify: no [runners.cache] configured, skipping cache probe")
		return nil
	}
	if info.RunnerCommand == "" {
		return errors.New("boot-verify cache probe: no runner helper binary available in this executor")
	}

	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return fmt.Errorf("boot-verify cache probe: generating canary key: %w", err)
	}
	unique := fmt.Sprintf("%d-%x", time.Now().Unix(), random)
	if id := build.Runner.SystemID; id != "" {
		unique = id + "-" + unique
	}
	key := "boot-verify/" + build.Runner.ShortDescription() + "/" + unique
	if build.IsFeatureFlagOn(featureflags.HashCacheKeys) {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	}

	uploadArgs, uploadEnv, err := getCacheUploadURLAndEnv(ctx, build, key, nil)
	if err != nil {
		return fmt.Errorf("boot-verify cache probe: generating upload URL: %w", err)
	}
	if len(uploadArgs) == 0 {
		return errors.New("boot-verify cache probe: cache is configured but no upload URL could be generated")
	}

	downloadArgs, downloadEnv, err := getCacheDownloadURLAndEnv(ctx, build, key)
	if err != nil {
		return fmt.Errorf("boot-verify cache probe: generating download URL: %w", err)
	}
	if len(downloadArgs) == 0 {
		return errors.New("boot-verify cache probe: cache is configured but no download URL could be generated")
	}

	w.Noticef("boot-verify: verifying cache access with key %s...", key)

	probeDir := w.MkTmpDir("boot-verify")
	canaryFile := w.DotEnvVariables("boot-verify/canary.env", map[string]string{"BOOT_VERIFY": "1"})
	// cache-archiver rejects paths outside its working directory, and
	// cache-extractor extracts into it.
	w.Cd(probeDir)

	timeoutArg := strconv.Itoa(bootVerifyCacheTimeoutMinutes)

	archiverArgs := append([]string{
		"cache-archiver",
		"--file", "canary-upload.zip",
		"--timeout", timeoutArg,
		"--path", canaryFile,
	}, uploadArgs...)
	if len(uploadEnv) > 0 {
		envFile := b.writeCacheExports(w, uploadEnv)
		archiverArgs = append(archiverArgs, "--env-file", envFile)
		defer w.RmFile(envFile)
	}
	w.Command(info.RunnerCommand, archiverArgs...)

	// The extractor recreates the canary file from the downloaded archive.
	// Deleting it first makes the check after extraction prove the round
	// trip, without depending on how the extractor treats a missing remote
	// object (today a 404 still exits non-zero, but only via its local
	// archive fallback).
	w.RmFile(canaryFile)

	// A different file name forces a real download instead of an up-to-date
	// check.
	extractorArgs := append([]string{
		"cache-extractor",
		"--file", "canary-download.zip",
		"--timeout", timeoutArg,
	}, downloadArgs...)
	if len(downloadEnv) > 0 {
		envFile := b.writeCacheExports(w, downloadEnv)
		extractorArgs = append(extractorArgs, "--env-file", envFile)
		defer w.RmFile(envFile)
	}
	w.Command(info.RunnerCommand, extractorArgs...)

	w.IfFile(canaryFile)
	w.Noticef("boot-verify: cache canary read back")
	w.Else()
	w.Errorf("boot-verify: cache canary missing after download")
	w.Line("exit 1")
	w.EndIf()

	return nil
}

// writeClearGitCredentials emits a `git credential reject` for the remote host so that any
// user-supplied credential helper (e.g. credential.helper=store) erases the gitlab-ci-token
// it cached during the job.
//
// The erase is best-effort: git refusing the URL, or git not being installed at all, must fail
// neither the job nor the rest of the cleanup.
func (b *AbstractShell) writeClearGitCredentials(w ShellWriter, build *common.Build) {
	remoteURL, err := build.GetRemoteURL()
	if err != nil {
		return
	}

	// Only remotes git can turn into a credential request: a repository reached through a
	// local path parses as a scheme without a host (`c:` on Windows), which git refuses.
	remote := url_helpers.OnlySchemeAndHost(remoteURL)
	if remote.Host == "" ||
		(remote.Scheme != "http" && remote.Scheme != "https" && remote.Scheme != "ssh") {
		return
	}

	w.CommandWithStdin(true, "url="+remote.String()+"\nusername=gitlab-ci-token", "git", "-c", "credential.interactive=never", "credential", "reject")
}

func (b *AbstractShell) writeClearWorktreeScript(_ context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	// Sometimes repos can get into a state where `git clean` isn't enough. A simple
	// example is if you have an untracked file in an uninitialised submodule.
	// In this case `git rm -rf .` will delete the entire submodule, allowing
	// a subsequent fetch to succeed.
	w.Noticef("Deleting tracked and untracked files...")

	projectDir := info.Build.FullProjectDir()

	w.IfDirectory(projectDir)
	w.Cd(projectDir)
	w.Command("git", "rm", "-rf", "--ignore-unmatch", "--quiet", ".")
	w.Command("git", "clean", "-ffdx", "-q")
	w.EndIf()

	return nil
}

func (b *AbstractShell) guardGetSourcesScriptHooks(
	w ShellWriter,
	info common.ShellScriptInfo,
	prefix string,
	script func() []string,
) {
	s := script()
	if len(s) == 0 || info.Build.GetGitStrategy() == common.GitNone || info.Build.GetGitStrategy() == common.GitEmpty {
		return
	}

	b.writeCommands(w, info, prefix, s...)
}

func (b *AbstractShell) writeExports(w ShellWriter, info common.ShellScriptInfo) {
	b.exportVariables(w, info, false)
}

func (b *AbstractShell) writeEnvExports(w ShellWriter, info common.ShellScriptInfo) {
	b.exportVariables(w, info, true)
}

// exportVariables exports the job environment. With envOnly, file-variable
// contents are not re-written to disk; their files were already written by
// the earlier stages of the same build, so file variables only get
// KEY=<path> exported.
func (b *AbstractShell) exportVariables(w ShellWriter, info common.ShellScriptInfo, envOnly bool) {
	for _, variable := range info.Build.GetAllVariables() {
		if envOnly && variable.File {
			w.Variable(spec.Variable{Key: variable.Key, Value: w.TmpFile(variable.Key)})
			continue
		}
		w.Variable(variable)
	}

	gitlabEnvFile := w.TmpFile(gitlabEnvFileName)

	w.Variable(spec.Variable{
		Key:   "GITLAB_ENV",
		Value: gitlabEnvFile,
	})

	w.SourceEnv(gitlabEnvFile)

	// Re-exported every stage (git reads the env var live) so the seed file
	// applies to every git invocation regardless of CWD. ExportRaw + TmpFile
	// resolves the path at script-runtime without the variable-quoting path
	// mangling it; emitted after SourceEnv so the job can't shadow it.
	if info.Build.IsFeatureFlagOn(featureflags.GitURLsWithoutTokens) {
		w.ExportRaw("GIT_CONFIG_GLOBAL", w.TmpFile(globalGitConfigSeedFile))
	}
}

func (b *AbstractShell) writeCacheExports(w ShellWriter, variables map[string]string) string {
	return w.DotEnvVariables(gitlabCacheEnvFileName, variables)
}

func (b *AbstractShell) writeGitSSLConfig(w ShellWriter, build *common.Build, where []string) {
	host, err := b.getRemoteHost(build)
	if err != nil {
		w.Warningf("git SSL config: Can't get repository host. %v", err)
		return
	}

	variables := build.GetCITLSVariables()
	args := append([]string{"config"}, where...)

	for variable, config := range map[string]string{
		tls.VariableCAFile:   "sslCAInfo",
		tls.VariableCertFile: "sslCert",
		tls.VariableKeyFile:  "sslKey",
	} {
		if variables.Get(variable) == "" {
			continue
		}

		key := fmt.Sprintf("http.%s.%s", host, config)
		w.CommandArgExpand("git", append(args, key, w.EnvVariableKey(variable))...)
	}
}

// getRemoteHost gets the remote URL of the build, but removes the path and auth data; Thus leaving us with only the
// host name and scheme.
func (b *AbstractShell) getRemoteHost(build *common.Build) (string, error) {
	remoteURL, err := build.GetRemoteURL()
	if err != nil {
		return "", fmt.Errorf("getting remote URL: %w", err)
	}

	return url_helpers.OnlySchemeAndHost(remoteURL).String(), nil
}

// proactiveAuthArgs returns `-c http.<remoteHost>.proactiveAuth=basic` when the
// FF_USE_GIT_PROACTIVE_AUTH feature flag is enabled. The config is URL-scoped
// to the remote host so it does not propagate (via GIT_CONFIG_PARAMETERS) to
// child processes that fetch bundle URIs from signed third-party URLs, which
// would otherwise fail with "insufficient capabilities" because the runner
// also sets credential.interactive=never.
//
// If the remote host can't be determined, we fall back to the unscoped form so
// proactive auth still works (matching the behavior prior to
// https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/39471). That
// re-introduces the bundle-URI failure mode for that edge case, but keeps auth
// working for public projects -- the original motivation for the feature flag.
// This also matches the fallback in functions/concrete/run/stages/get_sources.go.
func (b *AbstractShell) proactiveAuthArgs(w ShellWriter, build *common.Build) []string {
	if !build.IsFeatureFlagOn(featureflags.UseGitProactiveAuth) {
		return nil
	}

	arg := "http.proactiveAuth=basic"
	host, err := b.getRemoteHost(build)
	switch {
	case err != nil:
		w.Warningf("proactive auth: can't get repository host, using unscoped config. %v", err)
	case host == "":
		w.Warningf("proactive auth: repository host is empty, using unscoped config")
	default:
		arg = fmt.Sprintf("http.%s.proactiveAuth=basic", host)
	}

	return []string{"-c", arg}
}

func (b *AbstractShell) writeCloneFetchCmds(w ShellWriter, info common.ShellScriptInfo) error {
	build := info.Build

	// If LFS smudging was disabled by the user (by setting the GIT_LFS_SKIP_SMUDGE variable
	// when defining the job) we're skipping this step.
	//
	// In other case we're disabling smudging here to prevent us from memory
	// allocation failures.
	//
	// Please read https://gitlab.com/gitlab-org/gitlab-runner/issues/3366 and
	// https://github.com/git-lfs/git-lfs/issues/3524 for context.
	if !build.IsLFSSmudgeDisabled() {
		w.Variable(spec.Variable{Key: "GIT_LFS_SKIP_SMUDGE", Value: "1"})
	}

	err := b.handleGetSourcesStrategy(w, info)
	if err != nil {
		return err
	}

	if build.GetGitCheckout() {
		b.writeCheckoutCmd(w, build)

		// If LFS smudging was disabled by the user (by setting the GIT_LFS_SKIP_SMUDGE variable
		// when defining the job) we're skipping this step.
		//
		// In other case, because we've disabled LFS smudging above, we need now manually call
		// `git lfs pull` to fetch and checkout all LFS objects that may be present in
		// the repository.
		//
		// Repositories without LFS objects (and without any LFS metadata) will be not
		// affected by this command.
		//
		// Please read https://gitlab.com/gitlab-org/gitlab-runner/issues/3366 and
		// https://github.com/git-lfs/git-lfs/issues/3524 for context.
		if !build.IsLFSSmudgeDisabled() {
			b.writeLFSPullCmd(w, build)
		}
	} else {
		w.Noticef("Skipping Git checkout")
	}

	return nil
}

// writeLFSPullCmd writes `git lfs pull`, guarded by a check that Git LFS is installed.
// GIT_LFS_PULL_FLAGS can be used to limit which objects are pulled.
func (b *AbstractShell) writeLFSPullCmd(w ShellWriter, build *common.Build) {
	w.IfCmd("git", "lfs", "version")
	w.Command("git", append([]string{"lfs", "pull"}, build.GetGitLFSPullFlags()...)...)
	w.EmptyLine()
	w.EndIf()
}

func (b *AbstractShell) changeFilesOwnership(w ShellWriter, info common.ShellScriptInfo, dir ...string) {
	// The shell is not set the same way depending on the unit test
	// Some unit tests use info->Build->Runner->Shell while other use info->Shell
	shellName := info.Shell
	if shellName == "" {
		// GetDefaultShell will panic, if it can't find a default shell
		shellName = info.Build.Runner.Shell
	}

	// umask 0000 disabling is only support for UNIX-Like shells
	// We therefore don't do anything for PowerShell/pwsh
	if slices.Contains([]string{SNPowershell, SNPwsh}, shellName) {
		return
	}

	// ensure all parts are quoted with single quotes, so that whitespaces
	// and all don't trip us up and to ensure no unwanted variable expansion is happening
	unquotedUidGidFile := fmt.Sprintf(`%s/%s`, info.Build.RootDir, BuildUidGidFile)
	quotedUidGidFile := fmt.Sprintf(`'%s'`, unquotedUidGidFile)

	// unquotedUidGidFile file is only created when FF_DISABLE_UMASK_FOR_KUBERNETES_EXECUTOR is enabled
	w.IfFile(unquotedUidGidFile) // IfFIle does use `%q` internally
	// Non-root helpers (e.g. a non-root pod security context) can't chown, so only do it as root.
	w.IfCmdWithOutputArgExpand("test", "$(id -u)", "=", "0")
	for _, d := range dir {
		if strings.TrimSpace(d) == "" {
			continue
		}
		w.IfDirectory(d)
		w.Line(fmt.Sprintf(`chown -R "$(stat -c '%%u:%%g' %s)" '%s'`, quotedUidGidFile, d))
		if info.Build.IsDebugModeEnabled() {
			w.Line(fmt.Sprintf(`echo "Setting ownership for %s to $(stat -c '%%u:%%g' %s)"`, d, quotedUidGidFile))
		}
		w.EndIf()
	}
	w.EndIf()
	w.EndIf()
}

func (b *AbstractShell) handleGetSourcesStrategy(w ShellWriter, info common.ShellScriptInfo) error {
	build := info.Build
	projectDir := build.FullProjectDir()

	switch strategy := build.GetGitStrategy(); strategy {
	case common.GitFetch, common.GitClone:
		b.writeGitCleanup(w, build)

		templateDir, remoteURL, err := b.setupTemplateDir(w, build, projectDir)
		if err != nil {
			return err
		}

		getCmdWriter := b.writeRefspecFetchCmd
		if strategy == common.GitClone {
			getCmdWriter = b.writeCloneCmdIfPossible
		}

		getCmdWriter(w, info, templateDir, remoteURL)
		return nil
	case common.GitNone:
		w.Noticef("Skipping Git repository setup")
		w.MkDir(projectDir)
		return nil
	case common.GitEmpty:
		w.Noticef("Skipping Git repository setup and creating an empty build directory")
		w.RmDir(projectDir)
		w.MkDir(projectDir)
		return nil
	default:
		return errUnknownGitStrategy
	}
}

// deduplicateInsteadOfs removes duplicate insteadOf entries, keeping the first occurrence.
// This prevents redundant git config rules when the same URL rewrite appears multiple times.
func deduplicateInsteadOfs(insteadOfs [][2]string) [][2]string {
	seen := make(map[[2]string]bool)
	result := make([][2]string, 0, len(insteadOfs))
	for _, io := range insteadOfs {
		if !seen[io] {
			seen[io] = true
			result = append(result, io)
		}
	}
	return result
}

// setupExternalGitConfig sets up a git config file, holding the externalized config for the git repo.
// This file is meant to be "included" (either via CLI flag or via include from another git config).
// It holds some configuration specific to the main repo.
// It holds insteadOf stanzas, which allows git to replace a repo URL without credentials by one with credentials, on
// the fly. With this we can avoid dumping creds into the build directory.
// It also has the configuration for the git credential helper, if enabled.
func (b *AbstractShell) setupExternalGitConfig(w ShellWriter, build *common.Build, extConfigFile string) (remoteURL string, err error) {
	w.RmFile(extConfigFile)

	if build.IsFeatureFlagOn(featureflags.UseGitalyCorrelationId) {
		w.CommandArgExpand("git", "config", "-f", extConfigFile, "http.extraHeader", "X-Gitaly-Correlation-ID: "+build.JobRequestCorrelationID)
		w.Noticef("Gitaly correlation ID: %s", build.JobRequestCorrelationID)
	}

	if build.IsFeatureFlagOn(featureflags.UseGitBundleURIs) {
		w.CommandArgExpand("git", "config", "-f", extConfigFile, "transfer.bundleURI", "true")
	}

	// Keep in sync with the concrete path in
	// functions/concrete/run/stages/get_sources.go.
	// Packfile URIs: let the server hand back packfiles as URIs for the client to
	// download directly. Git ignores such an offer unless the protocol is allowlisted
	// here, so an empty fetch.uriProtocols (git's default) disables the feature.
	if build.Runner.IsGitPackfileURIsEnabled() {
		w.CommandArgExpand("git", "config", "-f", extConfigFile, "fetch.uriProtocols", "https")
	}

	if build.IsSharedEnv() {
		b.writeGitSSLConfig(w, build, []string{"-f", extConfigFile})
	}

	urlWithCreds, err := build.GetRemoteURL()
	if err != nil {
		return "", err
	}

	urlWithoutCreds := *urlWithCreds
	urlWithoutCreds.User = nil

	withCreds, withoutCreds := urlWithCreds.String(), urlWithoutCreds.String()
	insteadOfs := [][2]string{}

	if withoutCreds != withCreds {
		insteadOfs = append(insteadOfs, [2]string{withCreds, withoutCreds})
	}

	if ios, err := build.GetInsteadOfs(); err != nil {
		return "", err
	} else {
		insteadOfs = append(insteadOfs, ios...)
	}

	// De-duplicate insteadOfs entries to avoid redundant git config rules
	insteadOfs = deduplicateInsteadOfs(insteadOfs)

	for _, io := range insteadOfs {
		replaceStanza := "url." + io[0] + ".insteadOf"
		orgURL := io[1]
		pattern := "^" + regexp.QuoteMeta(orgURL) + "$"
		w.CommandArgExpand("git", "config", "--file", extConfigFile, "--replace-all", replaceStanza, orgURL, pattern)
	}

	if build.IsFeatureFlagOn(featureflags.GitURLsWithoutTokens) {
		remoteHost, err := b.getRemoteHost(build)
		if err != nil {
			return "", err
		}
		w.SetupGitCredHelper(extConfigFile, "credential."+remoteHost, "gitlab-ci-token")
	}

	return withoutCreds, nil
}

//nolint:funlen
func (b *AbstractShell) writeRefspecFetchCmd(w ShellWriter, info common.ShellScriptInfo, templateDir, remoteURL string) {
	build := info.Build
	projectDir := build.FullProjectDir()
	depth := build.GitInfo.Depth

	if depth > 0 {
		w.Noticef("Fetching changes with git depth set to %d...", depth)
	} else {
		w.Noticef("Fetching changes...")
	}

	objectFormat := build.GetRepositoryObjectFormat()

	// git probes core.symlinks, core.ignorecase and core.precomposeunicode only when HEAD is missing. Their values
	// were removed with the cleaned config, so we make git init treat the repository as new and probe them again.
	if shouldCleanGitConfig(build) {
		w.RmFile(w.Join(projectDir, gitDir, "HEAD"))
	}

	if objectFormat != common.DefaultObjectFormat {
		w.Command("git", "init", projectDir, "--template", templateDir, "--object-format", objectFormat)
	} else {
		w.Command("git", "init", projectDir, "--template", templateDir)
	}

	w.Cd(projectDir)

	// Add `git remote` or update existing
	w.IfCmd("git", "remote", "add", "origin", remoteURL)
	w.Noticef("Created fresh repository.")
	w.Else()
	w.Command("git", "remote", "set-url", "origin", remoteURL)
	// For existing repositories, the template isn't reapplied, so we need to explicitly
	// configure the repository to use the external git config
	b.setupExistingRepoConfig(w)
	w.EndIf()

	fetchArgs := b.refspecFetchArgs(w, build)

	if depth <= 0 {
		fetchUnshallowArgs := append(fetchArgs, "--unshallow") //nolint:gocritic

		w.IfFile(".git/shallow")
		w.Command("git", fetchUnshallowArgs...)
		w.Else()
		w.Command("git", fetchArgs...)
		w.EndIf()
	} else {
		w.Command("git", fetchArgs...)
	}
}

func (b *AbstractShell) refspecFetchArgs(w ShellWriter, build *common.Build) []string {
	v := common.AppVersion
	userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)

	args := []string{"-c", userAgent}
	// Force Git to send credentials proactively instead of waiting for a 401.
	// This ensures the username is propagated to Gitaly for public projects.
	args = append(args, b.proactiveAuthArgs(w, build)...)
	args = append(args, "fetch", "origin", "--no-recurse-submodules")
	args = append(args, build.GitInfo.Refspecs...)
	if build.GitInfo.Depth > 0 {
		args = append(args, "--depth", strconv.Itoa(build.GitInfo.Depth))
	}

	return append(args, build.GetGitFetchFlags()...)
}

func (b *AbstractShell) writeCloneCmdIfPossible(w ShellWriter, info common.ShellScriptInfo, templateDir, remoteURL string) {
	build := info.Build
	projectDir := build.FullProjectDir()

	// always ensure the old clone is gone
	w.RmDir(projectDir)

	if !build.IsFeatureFlagOn(featureflags.UseGitNativeClone) {
		b.writeRefspecFetchCmd(w, info, templateDir, remoteURL)
		return
	}

	w.IfGitVersionIsAtLeast(gitMinVersionCloneWithRef)
	b.writeCloneRevisionCmd(w, info, templateDir, remoteURL)
	w.Else()
	b.writeRefspecFetchCmd(w, info, templateDir, remoteURL)
	w.EndIf()
}

func (b *AbstractShell) writeCloneRevisionCmd(w ShellWriter, info common.ShellScriptInfo, templateDir, remoteURL string) {
	build := info.Build
	projectDir := build.FullProjectDir()
	depth := build.GitInfo.Depth

	revision := cloneRevision(build.GitInfo.Ref, build.GitInfo.Sha)

	cloneTarget := build.GitInfo.Ref
	if revision != "" {
		cloneTarget = revision
	}

	switch {
	case depth > 0:
		w.Noticef("Cloning repository for %s with git depth set to %d...", cloneTarget, depth)
	case cloneTarget != "":
		w.Noticef("Cloning repository for %s...", cloneTarget)
	default:
		w.Noticef("Cloning repository...")
	}

	v := common.AppVersion
	userAgent := fmt.Sprintf("http.userAgent=%s %s %s/%s", v.Name, v.Version, v.OS, v.Architecture)

	cloneArgs := []string{"-c", userAgent}
	// git parses --revision before it knows the remote's object format
	if objectFormat := build.GetRepositoryObjectFormat(); objectFormat != common.DefaultObjectFormat {
		cloneArgs = append(cloneArgs, "-c", "init.defaultObjectFormat="+objectFormat)
	}
	// Force Git to send credentials proactively instead of waiting for a 401.
	// This ensures the username is propagated to Gitaly for public projects.
	cloneArgs = append(cloneArgs, b.proactiveAuthArgs(w, build)...)
	cloneArgs = append(cloneArgs, "clone", "--no-checkout", remoteURL, projectDir, "--template", templateDir)

	if depth > 0 {
		cloneArgs = append(cloneArgs, "--depth", strconv.Itoa(depth))
	}

	extraFlags := build.GetGitCloneFlags()

	switch {
	case revision != "":
		if conflict := cloneRevisionConflict(extraFlags); conflict != "" {
			w.Warningf(
				"GIT_CLONE_EXTRA_FLAGS contains %s, which git clone does not accept together with --revision (used to clone %s)",
				conflict, cloneTarget,
			)
		}

		cloneArgs = append(cloneArgs, "--revision", revision)
	case build.GitInfo.Ref != "":
		cloneArgs = append(cloneArgs, "--branch", build.GitInfo.Ref)
	}

	cloneArgs = append(cloneArgs, extraFlags...)

	w.Command("git", cloneArgs...)

	w.Cd(projectDir)

	if build.GitInfo.Sha != "" {
		// a --revision clone writes no fetch refspec, git remote add would have
		w.Command("git", "config", "remote.origin.fetch", defaultFetchRefspec)
		w.Command("git", b.refspecFetchArgs(w, build)...)
	}
}

// The SHA is cloned, and the refs fetched afterwards, because the ref can move
// while the job is queued. A deleted branch still fails the fetch.
func cloneRevision(ref, sha string) string {
	if sha != "" {
		return sha
	}

	if strings.HasPrefix(ref, "refs/") {
		return ref
	}

	return ""
}

func cloneRevisionConflict(flags []string) string {
	for _, flag := range flags {
		if flag == "--branch" || flag == "--mirror" ||
			strings.HasPrefix(flag, "--branch=") || strings.HasPrefix(flag, "-b") {
			return flag
		}
	}

	return ""
}

// includeExternalGitConfig runs the git config command, to add a include.path setting to targetFile to include fileToInclude.
// The path to fileToInclude must be absolute, so that it does not matter where git is eventually called from.
// It will replace all existing include.path settings which point to the same base name. This ensures that we only have
// one include to the same file, do not mess with user-/pre-defined includes, and support the buildsDir to change.
// It also sets a env variable with the **absolute** path to the included file for later use.
func includeExternalGitConfig(w ShellWriter, targetFile, fileToInclude string) {
	baseName := path.Base(helpers.ToSlash(fileToInclude))
	pattern := regexp.QuoteMeta(baseName) + "$"
	w.CommandArgExpand("git", "config", "--file", targetFile, "--replace-all", "include.path", fileToInclude, pattern)
	w.ExportRaw(envVarExternalGitConfigFile, fileToInclude)
}

// setupExistingRepoConfig configures an existing Git repository to use the external Git config.
// This is needed because git init with a template doesn't re-apply the template to existing repositories.
// Note: This function relies on the GLR_EXT_GIT_CONFIG_PATH environment variable being set by setupTemplateDir().
func (b *AbstractShell) setupExistingRepoConfig(w ShellWriter) {
	// We're already in projectDir (after cd), so .git/config is relative to current directory
	gitConfigFile := w.Join(gitDir, "config")
	// Use the environment variable that was set in setupTemplateDir() to get the absolute path.
	// This ensures the path is correct even when BuildDir is relative and we've already changed directories.
	extConfigFile := w.EnvVariableKey(envVarExternalGitConfigFile)
	baseName := path.Base(helpers.ToSlash(externalGitConfigFile))
	pattern := regexp.QuoteMeta(baseName) + "$"
	w.CommandArgExpand("git", "config", "--file", gitConfigFile, "--replace-all", "include.path", extConfigFile, pattern)
}

func (b *AbstractShell) setupTemplateDir(w ShellWriter, build *common.Build, projectDir string) (string, string, error) {
	templateDir := w.MkTmpDir(gitTemplateDir)
	templateFile := w.Join(templateDir, "config")
	extConfigFile := w.TmpFile(externalGitConfigFile)

	if build.SafeDirectoryCheckout {
		// Solves problem with newer Git versions when files existing in the working directory
		// are owned by different system owners. This may happen for example with Docker executor,
		// a root-less image used in previous job and the working directory being persisted between
		// jobs. More details can be found at https://gitlab.com/gitlab-org/gitlab/-/issues/368133.
		w.Command("git", "config", "--global", "--add", "safe.directory", projectDir)
	}

	w.Command("git", "config", "-f", templateFile, "init.defaultBranch", "none")
	w.Command("git", "config", "-f", templateFile, "fetch.recurseSubmodules", "false")
	w.Command("git", "config", "-f", templateFile, "credential.interactive", "never")
	w.Command("git", "config", "-f", templateFile, "gc.autoDetach", "false")

	// for externalized configs & creds
	remoteURL, err := b.setupExternalGitConfig(w, build, extConfigFile)
	if err != nil {
		return "", "", fmt.Errorf("setting up external git config: %w", err)
	}

	// Note: We need to ensure that credConfigFile is rendered into the template with the absolute path!
	includeExternalGitConfig(w, templateFile, extConfigFile)

	return templateDir, remoteURL, nil
}

// setupGlobalGitConfigSeed writes the file GIT_CONFIG_GLOBAL points at,
// include-chaining the per-job extConfigFile so its credential helper reaches
// git everywhere (GIT_STRATEGY=none, clones outside the project tree, etc.),
// which the .git/config include cannot.
//
// Setting GIT_CONFIG_GLOBAL makes git ignore the user's usual global config
// ($HOME/.gitconfig and the default XDG $HOME/.config/git/config), so both are
// chained back in, each behind a readability guard. git skips an unreadable
// global config silently (ACCESS_EACCES_OK, since v1.8.3.1) but dies on an
// unreadable include.path target, so an unguarded include turns a supported
// environment, such as HOME=/root in a non-root container, into "fatal:
// unable to access '/root/.gitconfig'" on every git invocation, including
// the very next seed write below. The guard reproduces git's own probe at
// emission time. Trade-off: a global config file created mid-job by writing
// it directly is not picked up, the include set is frozen here.
//
// A non-default $XDG_CONFIG_HOME isn't covered: it can't be referenced
// portably across bash and PowerShell ($HOME can). CommandArgExpand expands
// $HOME at script-runtime (the executor's env, not the runner host's).
func setupGlobalGitConfigSeed(w ShellWriter, extConfigFile string) {
	seedFile := w.TmpFile(globalGitConfigSeedFile)
	w.RmFile(seedFile)
	for _, userConfig := range []string{"$HOME/.gitconfig", "$HOME/.config/git/config"} {
		w.IfFileReadable(userConfig)
		w.CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", userConfig)
		w.EndIf()
	}
	w.CommandArgExpand("git", "config", "--file", seedFile, "--add", "include.path", extConfigFile)
}

// setupTokenlessGitConfig writes the GIT_CONFIG_GLOBAL seed file when the
// feature flag is on, and additionally bootstraps a minimal extConfigFile
// (credential helper only) when GIT_STRATEGY is none or empty - those
// strategies bypass setupTemplateDir, which would otherwise write the full
// extConfigFile referenced by the seed file's include chain.
func (b *AbstractShell) setupTokenlessGitConfig(w ShellWriter, build *common.Build) error {
	if !build.IsFeatureFlagOn(featureflags.GitURLsWithoutTokens) {
		return nil
	}

	extConfigFile := w.TmpFile(externalGitConfigFile)
	setupGlobalGitConfigSeed(w, extConfigFile)

	strategy := build.GetGitStrategy()
	if strategy == common.GitNone || strategy == common.GitEmpty {
		return b.setupCredHelperOnly(w, build, extConfigFile)
	}
	return nil
}

// setupCredHelperOnly writes a minimal extConfigFile containing only the
// credential helper. Used when GIT_STRATEGY is none or empty, where the rest of
// the setupExternalGitConfig path does not apply because no git checkout is
// performed, but user-script git commands still need the helper reachable via
// the seed file's include chain.
func (b *AbstractShell) setupCredHelperOnly(w ShellWriter, build *common.Build, extConfigFile string) error {
	w.RmFile(extConfigFile)
	remoteHost, err := b.getRemoteHost(build)
	if err != nil {
		return err
	}
	w.SetupGitCredHelper(extConfigFile, "credential."+remoteHost, "gitlab-ci-token")
	return nil
}

func (b *AbstractShell) writeGitCleanup(w ShellWriter, build *common.Build) {
	projectDir := build.FullProjectDir()
	submoduleStrategy := build.GetSubmoduleStrategy()
	cleanForSubmodules := submoduleStrategy == common.SubmoduleNormal || submoduleStrategy == common.SubmoduleRecursive

	// Remove the post-checkout hook from .git, and from .git/modules/**/ if the git submodule
	// strategy is normal or recursive.
	postCheckoutHook := "hooks/post-checkout"
	w.RmFile(path.Join(projectDir, gitDir, postCheckoutHook))
	if cleanForSubmodules {
		w.RmFilesRecursive(path.Join(projectDir, gitDir, "modules"), path.Base(postCheckoutHook))
	}

	// Remove all *.lock files from .git, including .git/modules/**/. A lock file is left behind
	// when a previous build was terminated during a git operation. Depending on where it is,
	// it fails the fetch (index.lock, refs/**/*.lock) or every auto gc (logs/HEAD.lock).
	w.RmFilesRecursive(path.Join(projectDir, gitDir), "*.lock")

	b.writeGitCleanupAllConfigs(w, build, cleanForSubmodules)
}

// writeGitCleanupAllConfigs removes all git configs which are potentially open to malicious code injection:
// - the main git config & hooks
// - the template git config & hooks
// - any submodule's git config & hooks
// It's by default disabled for the shell executor or when the git strategy is "none", and enabled otherwise; explicit
// configuration however always has precedence.
func (b *AbstractShell) writeGitCleanupAllConfigs(sw ShellWriter, build *common.Build, cleanForSubmodules bool) {
	if !shouldCleanGitConfig(build) {
		return
	}

	projectDir := build.FullProjectDir()

	// clean out configs in the main git dir and in the template dir
	for _, dir := range []string{sw.TmpFile(gitTemplateDir), sw.Join(projectDir, gitDir)} {
		sw.RmFile(sw.Join(dir, "config"))
		sw.RmDir(sw.Join(dir, "hooks"))
	}

	// clean out configs in the modules' git dirs
	if cleanForSubmodules {
		modulesDir := sw.Join(projectDir, gitDir, "modules")
		sw.RmFilesRecursive(modulesDir, "config")
		sw.RmDirsRecursive(modulesDir, "hooks")
	}
}

func shouldCleanGitConfig(build *common.Build) bool {
	executor := build.Runner.Executor
	shouldCleanUp := (executor != "shell" && executor != "shell-integration-test" && build.GetGitStrategy() != common.GitNone)
	if config := build.Runner.CleanGitConfig; config != nil {
		shouldCleanUp = *config
	}

	return shouldCleanUp && !build.WillSuspend()
}

func (b *AbstractShell) writeCheckoutCmd(w ShellWriter, build *common.Build) {
	w.Noticef("Checking out %s as detached HEAD (ref is %s)...", build.GitInfo.Sha[0:8], build.GitInfo.Ref)

	checkoutArgs := []string{"-c", "submodule.recurse=false"}
	// Force Git to send credentials proactively instead of waiting for a 401.
	// This is needed because git checkout in partial-clone repositories can
	// trigger lazy fetches from the promisor remote to retrieve missing objects.
	checkoutArgs = append(checkoutArgs, b.proactiveAuthArgs(w, build)...)
	checkoutArgs = append(checkoutArgs, "checkout", "-f", "-q", build.GitInfo.Sha)
	w.Command("git", checkoutArgs...)

	cleanFlags := build.GetGitCleanFlags()
	if len(cleanFlags) > 0 {
		cleanArgs := append([]string{"clean"}, cleanFlags...)
		w.Command("git", cleanArgs...)
	}
}

func (b *AbstractShell) writeSubmoduleUpdateCmds(w ShellWriter, info common.ShellScriptInfo) error {
	build := info.Build

	switch build.GetSubmoduleStrategy() {
	case common.SubmoduleNormal:
		return b.writeSubmoduleUpdateCmd(w, build, false)

	case common.SubmoduleRecursive:
		return b.writeSubmoduleUpdateCmd(w, build, true)

	case common.SubmoduleNone:
		w.Noticef("Skipping Git submodules setup")

	default:
		return errors.New("unknown GIT_SUBMODULE_STRATEGY")
	}

	return nil
}

func (b *AbstractShell) writeSubmoduleUpdateCmd(w ShellWriter, build *common.Build, recursive bool) error {
	depth := build.GetSubmoduleDepth()

	b.writeSubmoduleUpdateNoticeMsg(w, recursive, depth)

	var pathArgs []string

	submodulePaths, err := build.GetSubmodulePaths()
	if err != nil {
		return err
	}

	if len(submodulePaths) != 0 {
		pathArgs = append(pathArgs, "--")
		pathArgs = append(pathArgs, submodulePaths...)
	}

	// Init submodules must occur prior to sync to ensure completeness of .git/config
	w.Command("git", "submodule", "init")

	// Sync .git/config to .gitmodules in case URL changes (e.g. new build token)
	syncArgs := []string{"submodule", "sync"}
	if recursive {
		syncArgs = append(syncArgs, "--recursive")
	}
	syncArgs = append(syncArgs, pathArgs...)
	w.Command("git", syncArgs...)

	updateArgs := []string{"submodule", "update", "--init"}
	foreachArgs := []string{"submodule", "foreach"}
	if recursive {
		updateArgs = append(updateArgs, "--recursive")
		foreachArgs = append(foreachArgs, "--recursive")
	}
	if depth > 0 {
		updateArgs = append(updateArgs, "--depth", strconv.Itoa(depth))
	}
	submoduleUpdateFlags := build.GetGitSubmoduleUpdateFlags()
	updateArgs = append(updateArgs, submoduleUpdateFlags...)
	updateArgs = append(updateArgs, pathArgs...)

	// Clean changed files in submodules
	cleanFlags := []string{"-ffdx"}
	if len(build.GetGitCleanFlags()) > 0 {
		cleanFlags = build.GetGitCleanFlags()
	}
	cleanCommand := append([]string{"git", "clean"}, cleanFlags...)

	// With GIT_STRATEGY=fetch, the submodules can still be checked out at the commits of a previous job. If such a
	// commit has a nested gitlink without a matching .gitmodules entry, `git submodule foreach` fails before
	// `git submodule update` gets the chance to move the submodule to the expected commit. In that case, we deinit the
	// submodules. Their git dirs in .git/modules are kept, so the update below re-creates the working trees from them.
	// `git submodule foreach` ignores GIT_SUBMODULE_PATHS, so the stale submodule can be outside of those paths. We
	// therefore deinit all submodules, not only the ones in GIT_SUBMODULE_PATHS.
	// See: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/38871
	w.IfCmdWithOutput("git", append(foreachArgs, cleanCommand...)...)
	w.Command("git", append(foreachArgs, "git", "reset", "--hard")...)
	w.Else()
	w.Warningf("Cleaning submodules failed. Deinitializing them...")
	w.Command("git", "submodule", "deinit", "--force", "--all")
	w.Command("git", "submodule", "init")
	w.Command("git", syncArgs...)
	w.EndIf()

	// The submodules' git dirs are reused, so git doesn't probe the settings that were removed with their cleaned
	// configs. They are on the same filesystem as their superproject's git dir, so we copy its probed values.
	copyProbedGitConfigs := func() {
		if !shouldCleanGitConfig(build) {
			return
		}
		for _, kv := range probedGitConfigs {
			w.IfCmd("git", "config", "--local", "--get", kv[0], "^"+kv[1]+"$")
			w.Command("git", slices.Concat(foreachArgs, []string{"git", "config", kv[0], kv[1]})...)
			w.EndIf()
		}
	}
	// Before the update, for the submodules that are still populated. After the guard, as foreach can fail before it.
	copyProbedGitConfigs()

	// Some submodule operations need creds configured, but don't pick up config from the main repo. For those, we
	// explicitly "include.path" the externalized git config. For the "include.path" value, we use an env var, thus we
	// need to ensure that those commands run with arg expansion.
	withExplicitSubmoduleCreds := func(orgArgs []string) []string {
		return slices.Concat(
			[]string{"-c", "include.path=" + w.EnvVariableKey(envVarExternalGitConfigFile)},
			orgArgs,
		)
	}

	w.IfCmdWithOutputArgExpand("git", withExplicitSubmoduleCreds(updateArgs)...)
	w.Noticef("Updated submodules")
	w.Command("git", syncArgs...)
	w.Else()
	// call sync and update again if the initial update fails
	w.Warningf("Updating submodules failed. Retrying...")

	hasSubmoduleRemoteFlag := slices.ContainsFunc(submoduleUpdateFlags, func(s string) bool {
		return strings.EqualFold(s, "--remote")
	})
	if hasSubmoduleRemoteFlag {
		// We've observed issues like
		//	fatal: Unable to find refs/remotes/origin/dev revision in submodule path 'subs-1'
		// when updating submodule with `--remote` and `branch` was set in `.gitmodules` (which is not the default branch). To
		// work around that, we explicitly pull in the remote heads.
		// We only do this as a fallback / on retry *and* when the `--remote` update flag is used, so that we don't
		// unnecessarily pull in a ton of remote heads.
		// This renders a command similar to:
		//	git submodule foreach git fetch origin +refs/heads/*:refs/remotes/origin/*
		w.CommandArgExpand("git", withExplicitSubmoduleCreds(slices.Concat(
			foreachArgs, []string{"git", "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*"},
		))...)
	}

	w.Command("git", syncArgs...)
	w.CommandArgExpand("git", withExplicitSubmoduleCreds(updateArgs)...)
	w.Command("git", append(foreachArgs, "git", "reset", "--hard")...)
	w.EndIf()

	w.Command("git", append(foreachArgs, cleanCommand...)...)

	// Again for the submodules that the update created.
	copyProbedGitConfigs()

	// Configure each submodule to include the external git config.
	// This allows git operations inside submodule directories (e.g., cd patches && git pull)
	// to authenticate properly using the parent repo's credentials.
	// This is done once at the end, after all submodule operations are complete.
	// See: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39133
	w.Noticef("Configuring submodules to use parent git credentials...")
	b.configureSubmoduleCredentials(w, foreachArgs, recursive)

	if !build.IsLFSSmudgeDisabled() {
		w.IfCmd("git", "lfs", "version")
		w.Noticef("Pulling LFS files...")
		w.CommandArgExpand("git", withExplicitSubmoduleCreds(slices.Concat(foreachArgs, []string{"git", "lfs", "pull"}, build.GetGitLFSPullFlags()))...)
		w.EndIf()
	}

	return nil
}

func (b *AbstractShell) writeSubmoduleUpdateNoticeMsg(w ShellWriter, recursive bool, depth int) {
	switch {
	case recursive && depth > 0:
		w.Noticef("Updating/initializing submodules recursively with git depth set to %d...", depth)
	case recursive && depth == 0:
		w.Noticef("Updating/initializing submodules recursively...")
	case depth > 0:
		w.Noticef("Updating/initializing submodules with git depth set to %d...", depth)
	default:
		w.Noticef("Updating/initializing submodules...")
	}
}

// configureSubmoduleCredentials configures each submodule to include the external git config
// from the parent repository. This allows git operations inside submodule directories
// (e.g., cd patches && git pull) to authenticate properly using the parent repo's credentials.
func (b *AbstractShell) configureSubmoduleCredentials(w ShellWriter, foreachArgs []string, recursive bool) {
	configArgs := []string{"git", "config", "--replace-all", "include.path", w.EnvVariableKey(envVarExternalGitConfigFile)}
	if recursive {
		w.CommandArgExpand("git", slices.Concat(foreachArgs, configArgs)...)
		return
	}

	// Even if `GIT_SUBMODULE_STRATEGY: normal` is used, we set up the credentials for nested submodules too, to
	// preserve existing workflows. They aren't checked out with this strategy, so an invalid one mustn't fail the job.
	w.IfCmdWithOutputArgExpand("git", slices.Concat(foreachArgs, []string{"--recursive"}, configArgs)...)
	w.Noticef("Configured nested submodules")
	w.Else()
	w.Warningf("Configuring nested submodules failed. Configuring only the top-level submodules...")
	w.CommandArgExpand("git", slices.Concat(foreachArgs, configArgs)...)
	w.EndIf()
}

func (b *AbstractShell) writeRestoreCacheScript(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	// Try to restore from main cache, if not found cache for default branch
	return b.cacheExtractor(ctx, w, info)
}

func (b *AbstractShell) writeDownloadArtifactsScript(
	_ context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	return b.downloadAllArtifacts(w, info)
}

// Write the given string of commands using the provided ShellWriter object.
func (b *AbstractShell) writeCommands(w ShellWriter, info common.ShellScriptInfo, prefix string, commands ...string) {
	writeCommand := func(i int, command string) {
		command = strings.TrimSpace(command)
		defer func() {
			w.Line(command)
			w.CheckForErrors()
		}()

		if command == "" {
			w.EmptyLine()
			return
		}

		firstLine, _, multiline := strings.Cut(command, "\n")
		if !multiline {
			w.Noticef("$ %s", command)
			return
		}

		if info.Build.IsFeatureFlagOn(featureflags.ScriptSections) &&
			info.Build.Job.Features.TraceSections {
			b.writeMultilineCommand(w, fmt.Sprintf("%s_%d", prefix, i), command)
		} else {
			w.Noticef("$ %s # collapsed multi-line command", firstLine)
		}
	}

	for i, command := range commands {
		writeCommand(i, command)
	}
}

func stringifySectionOptions(opts []string) string {
	if len(opts) == 0 {
		return ""
	}
	return fmt.Sprintf("[%s]", strings.Join(opts, ","))
}

func (b *AbstractShell) writeMultilineCommand(w ShellWriter, sectionName, command string) {
	w.SectionStart(sectionName, fmt.Sprintf("$ %s", command), []string{"hide_duration=true", "collapsed=true"})
	w.SectionEnd(sectionName)
}

func (b *AbstractShell) writeUserScript(
	w ShellWriter,
	info common.ShellScriptInfo,
	buildStage common.BuildStage,
) error {
	var scriptStep *spec.Step
	for _, step := range info.Build.Steps {
		if common.StepToBuildStage(step) == buildStage {
			scriptStep = &step
			break
		}
	}

	if scriptStep == nil {
		return common.ErrSkipBuildStage
	}

	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	if info.PreBuildScript != "" {
		b.writeCommands(w, info, "pre_build_script", info.PreBuildScript)
	}

	script := scriptStep.Script
	// handles the release yaml field that gets converted to a step by the backend
	if scriptStep.Name == "release" {
		for i, s := range scriptStep.Script {
			script[i] = info.Build.GetAllVariables().ExpandValue(s)
		}
	}

	b.writeCommands(w, info, "script_step", script...)

	if info.PostBuildScript != "" {
		b.writeCommands(w, info, "post_build_script", info.PostBuildScript)
	}

	return nil
}

func (b *AbstractShell) cacheArchiver(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
	onSuccess bool,
) error {
	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	skipArchiveCache, err := b.archiveCache(ctx, w, info, onSuccess)
	if err != nil {
		return err
	}

	if skipArchiveCache {
		return common.ErrSkipBuildStage
	}

	return nil
}

func (b *AbstractShell) archiveCache(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
	onSuccess bool,
) (bool, error) {
	skipArchiveCache := true

	for _, cacheOptions := range info.Build.Cache {
		if !cacheOptions.When.ShouldCache(onSuccess) {
			continue
		}

		// Create list of files to archive
		archiverArgs := b.getArchiverArgs(cacheOptions, info)

		if len(archiverArgs) < 1 {
			// Skip creating archive
			continue
		}

		skipArchiveCache = false

		cacheConfig, warning, err := newCacheConfig(info.Build, cacheOptions.Key)
		if warning != "" {
			w.Warningf("%s", warning)
		}
		// Skip archiving if no cache is defined
		if err != nil {
			w.Noticef("Skipping cache archiving due to %v", err)
			continue
		}

		cacheOptions.Policy = spec.CachePolicy(info.Build.GetAllVariables().ExpandValue(string(cacheOptions.Policy)))

		if ok, err := cacheOptions.CheckPolicy(spec.CachePolicyPush); err != nil {
			return false, fmt.Errorf("%w for %s", err, cacheConfig.HumanKey)
		} else if !ok {
			w.Noticef("Not uploading cache %s due to policy", cacheConfig.HumanKey)
			continue
		}

		b.addCacheUploadCommand(ctx, w, info, *cacheConfig, archiverArgs)
	}

	return skipArchiveCache, nil
}

func (b *AbstractShell) getArchiverArgs(cacheOptions spec.Cache, _ common.ShellScriptInfo) []string {
	var archiverArgs []string
	for _, path := range cacheOptions.Paths {
		archiverArgs = append(archiverArgs, "--path", path)
	}

	if cacheOptions.Untracked {
		archiverArgs = append(archiverArgs, "--untracked")
	}

	return archiverArgs
}

func (b *AbstractShell) addCacheUploadCommand(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
	cacheConfig cacheConfig,
	archiverArgs []string,
) {
	// add metadata to the local metadata file and for GoCloud uploads
	args := []string{
		"cache-archiver",
		"--file", cacheConfig.ArchiveFile,
		"--alternate-file", cacheConfig.AlternateArchiveFile,
		"--timeout", strconv.Itoa(info.Build.GetCacheRequestTimeout()),
	}

	if info.Build.Runner.Cache != nil && info.Build.Runner.Cache.RedactURL {
		args = append(args, "--redact-url")
	}

	metadata := map[string]string{
		"cachekey": cacheConfig.HumanKey,
	}

	if info.Build.Runner.Cache != nil && info.Build.Runner.Cache.MaxUploadedArchiveSize > 0 {
		args = append(
			args,
			"--max-uploaded-archive-size",
			strconv.FormatInt(info.Build.Runner.Cache.MaxUploadedArchiveSize, 10),
		)
	}

	env := map[string]string{}

	// We pass the metadata via environment rather than via CLI flags, so that we are backwards compatible, e.g. for
	// user who have pinned the helper image / helper binary to an older version.
	// Note: Marshaling map[string]string wont error ever, thus we ignore the error here.
	metaJsonBlob, _ := json.Marshal(metadata)
	env["CACHE_METADATA"] = string(metaJsonBlob)

	args = append(args, archiverArgs...)

	// Generate cache upload address
	extraArgs, extraEnv, err := getCacheUploadURLAndEnv(ctx, info.Build, cacheConfig.HashedKey, metadata)
	args = append(args, extraArgs...)
	maps.Copy(env, extraEnv)

	if err != nil {
		w.Warningf("Unable to generate cache upload environment: %v", err)
	}

	// Execute cache-archiver command. Failure is not fatal.
	b.guardRunnerCommand(w, info.RunnerCommand, "Creating cache", func() {
		w.Noticef("Creating cache %s...", cacheConfig.HumanKey)

		if env != nil {
			cacheEnvFilename := b.writeCacheExports(w, env)
			args = append(args, "--env-file", cacheEnvFilename)
			defer w.RmFile(cacheEnvFilename)
		}

		w.IfCmdWithOutput(info.RunnerCommand, args...)
		w.Noticef("Created cache")
		w.Else()
		w.Warningf("Failed to create cache")
		w.EndIf()
	})
}

// getCacheUploadURLAndEnv will first try to generate the GoCloud URL if it's
// available then fallback to a pre-signed URL.
func getCacheUploadURLAndEnv(ctx context.Context, build *common.Build, cacheKey string, metadata map[string]string) ([]string, map[string]string, error) {
	adapter := cache.GetAdapter(build.Runner.Cache, build.GetBuildTimeout(), build.Runner.ShortDescription(), fmt.Sprintf("%d", build.JobInfo.ProjectID), cacheKey, build.IsFeatureFlagOn(featureflags.HashCacheKeys))

	// Prefer Go Cloud URL if supported
	goCloudURL, err := adapter.GetGoCloudURL(ctx, true)
	if goCloudURL.URL != nil {
		uploadArgs := []string{"--gocloud-url", goCloudURL.URL.String()}
		return uploadArgs, goCloudURL.Environment, err
	}

	adapter.WithMetadata(metadata)
	uploadURL := adapter.GetUploadURL(ctx)
	if uploadURL.URL == nil {
		return []string{}, nil, nil
	}

	uploadArgs := []string{"--url", uploadURL.URL.String()}
	for key, values := range uploadURL.Headers {
		for _, value := range values {
			uploadArgs = append(uploadArgs, "--header", fmt.Sprintf("%s: %s", key, value))
		}
	}

	if headURL := adapter.GetHeadURL(ctx); headURL.URL != nil {
		uploadArgs = append(uploadArgs, "--check-url", headURL.URL.String())
	}

	return uploadArgs, nil, err
}

func (b *AbstractShell) writeUploadArtifact(w ShellWriter, info common.ShellScriptInfo, artifact spec.Artifact) bool {
	args := []string{
		"artifacts-uploader",
		"--url",
		info.Build.Runner.URL,
		"--token",
		info.Build.Token,
		"--id",
		strconv.FormatInt(info.Build.ID, 10),
		"--timeout",
		info.Build.Runner.Artifact.GetUploadTimeout().String(),
		"--response-header-timeout",
		info.Build.Runner.Artifact.GetResponseHeaderTimeout().String(),
	}

	if b.shouldGenerateArtifactsMetadata(info, artifact) {
		args = append(args, b.generateArtifactsMetadataArgs(info)...)
	}

	// Create list of files to archive
	var archiverArgs []string
	for _, path := range artifact.Paths {
		archiverArgs = append(archiverArgs, "--path", path)
	}

	// Create list of paths to be excluded from the archive
	for _, path := range artifact.Exclude {
		archiverArgs = append(archiverArgs, "--exclude", path)
	}

	if artifact.Untracked {
		archiverArgs = append(archiverArgs, "--untracked")
	}

	if len(archiverArgs) < 1 {
		// Skip creating archive
		return false
	}

	args = append(args, archiverArgs...)

	if artifact.Name != "" {
		args = append(args, "--name", artifact.Name)
	}

	if artifact.ExpireIn != "" {
		args = append(args, "--expire-in", artifact.ExpireIn)
	}

	if artifact.Format != "" {
		args = append(args, "--artifact-format", string(artifact.Format))
	}

	if artifact.Type != "" {
		args = append(args, "--artifact-type", artifact.Type)
	}

	b.guardRunnerCommand(w, info.RunnerCommand, "Uploading artifacts", func() {
		w.Noticef("Uploading artifacts...")
		w.Command(info.RunnerCommand, args...)
	})

	return true
}

func (b *AbstractShell) shouldGenerateArtifactsMetadata(info common.ShellScriptInfo, artifact spec.Artifact) bool {
	generateArtifactsMetadata := info.Build.Variables.Bool(common.GenerateArtifactsMetadataVariable)
	// Currently only zip artifacts are supported as artifact metadata effectively adds another file to the archive
	// https://gitlab.com/gitlab-org/gitlab/-/issues/367203#note_1059841610
	metadataArtifactsFormatSupported := artifact.Format == spec.ArtifactFormatZip
	return generateArtifactsMetadata && metadataArtifactsFormatSupported
}

func (b *AbstractShell) generateArtifactsMetadataArgs(info common.ShellScriptInfo) []string {
	schemaVersion := info.Build.Variables.Get("SLSA_PROVENANCE_SCHEMA_VERSION")
	if schemaVersion == "" {
		// specify a value so the CLI can parse the arguments correctly
		// avoid specifying a proper default here to avoid duplication
		// the artifact metadata command will handle that separately
		schemaVersion = "unknown"
	}

	args := []string{
		"--generate-artifacts-metadata",
		"--runner-id",
		info.Build.Variables.Value("CI_RUNNER_ID"),
		"--repo-url",
		strings.TrimSuffix(info.Build.RepoCleanURL(), ".git"),
		"--repo-digest",
		info.Build.GitInfo.Sha,
		"--job-name",
		info.Build.JobInfo.Name,
		"--executor-name",
		info.Build.Runner.Executor,
		"--runner-name",
		info.Build.Runner.Name,
		"--started-at",
		info.Build.StartedAt().Format(time.RFC3339),
		"--ended-at",
		time.Now().Format(time.RFC3339),
		"--schema-version",
		schemaVersion,
	}

	for _, variable := range info.Build.Variables {
		args = append(args, "--metadata-parameter", variable.Key)
	}

	return args
}

func (b *AbstractShell) writeUploadArtifacts(w ShellWriter, info common.ShellScriptInfo, onSuccess bool) error {
	if info.Build.Runner.URL == "" {
		return common.ErrSkipBuildStage
	}

	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	skipUploadArtifacts := true

	for _, artifact := range info.Build.Artifacts {
		if onSuccess && !artifact.When.OnSuccess() {
			continue
		}
		if !onSuccess && !artifact.When.OnFailure() {
			continue
		}

		if b.writeUploadArtifact(w, info, artifact) {
			skipUploadArtifacts = false
		}
	}

	if skipUploadArtifacts {
		return common.ErrSkipBuildStage
	}

	return nil
}

func (b *AbstractShell) writeAfterScript(_ context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	var afterScriptStep *spec.Step
	for _, step := range info.Build.Steps {
		if step.Name == spec.StepNameAfterScript {
			afterScriptStep = &step
			break
		}
	}

	if afterScriptStep == nil || len(afterScriptStep.Script) == 0 {
		return common.ErrSkipBuildStage
	}

	b.writeExports(w, info)
	b.writeCdBuildDir(w, info)

	w.Noticef("Running after script...")

	b.writeCommands(w, info, "after_script_step", afterScriptStep.Script...)

	return nil
}

func (b *AbstractShell) writeUploadArtifactsOnSuccessScript(
	_ context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	return b.writeUploadArtifacts(w, info, true)
}

func (b *AbstractShell) writeUploadArtifactsOnFailureScript(
	_ context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	return b.writeUploadArtifacts(w, info, false)
}

func (b *AbstractShell) writeArchiveCacheOnSuccessScript(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	return b.cacheArchiver(ctx, w, info, true)
}

func (b *AbstractShell) writeArchiveCacheOnFailureScript(
	ctx context.Context,
	w ShellWriter,
	info common.ShellScriptInfo,
) error {
	return b.cacheArchiver(ctx, w, info, false)
}

func (b *AbstractShell) writeCleanupScript(_ context.Context, w ShellWriter, info common.ShellScriptInfo) error {
	b.writeEnvExports(w, info)

	w.Variable(spec.Variable{Key: "GIT_TERMINAL_PROMPT", Value: "0"})
	w.Variable(spec.Variable{Key: "GCM_INTERACTIVE", Value: "Never"})

	b.writeClearGitCredentials(w, info.Build)

	w.RmFile(w.TmpFile(gitlabEnvFileName))
	w.RmFile(w.TmpFile("masking.db"))
	w.RmFile(w.TmpFile(externalGitConfigFile))
	w.RmFile(w.TmpFile(globalGitConfigSeedFile))

	for _, variable := range info.Build.GetAllVariables() {
		if !variable.File {
			continue
		}
		w.RmFile(w.TmpFile(variable.Key))
	}

	if info.Build.IsFeatureFlagOn(featureflags.EnableJobCleanup) {
		if err := b.writeCleanupBuildDirectoryScript(w, info); err != nil {
			return err
		}
	}

	b.writeGitCleanup(w, info.Build)

	w.RmFile(w.Join(info.Build.RootDir, BuildUidGidFile))

	return nil
}

func (b *AbstractShell) writeCleanupBuildDirectoryScript(w ShellWriter, info common.ShellScriptInfo) error {
	switch info.Build.GetGitStrategy() {
	case common.GitClone, common.GitEmpty:
		w.RmDir(info.Build.FullProjectDir())
	case common.GitFetch:
		b.writeCdBuildDir(w, info)

		var cleanArgs []string
		cleanFlags := info.Build.GetGitCleanFlags()
		if len(cleanFlags) > 0 {
			cleanArgs = append([]string{"clean"}, cleanFlags...)
			w.Command("git", cleanArgs...)
		}

		resetArgs := []string{"reset", "--hard"}
		w.Command("git", resetArgs...)

		if info.Build.GetSubmoduleStrategy() == common.SubmoduleNormal ||
			info.Build.GetSubmoduleStrategy() == common.SubmoduleRecursive {
			submoduleArgs := []string{"submodule", "foreach"}

			if info.Build.GetSubmoduleStrategy() == common.SubmoduleRecursive {
				submoduleArgs = append(submoduleArgs, "--recursive")
			}

			if len(cleanFlags) > 0 {
				submoduleCleanArgs := append(submoduleArgs, append([]string{"git"}, cleanArgs...)...) //nolint:gocritic
				w.Command("git", submoduleCleanArgs...)
			}

			submoduleResetArgs := append(submoduleArgs, append([]string{"git"}, resetArgs...)...) //nolint:gocritic
			w.Command("git", submoduleResetArgs...)
		}
	case common.GitNone:
		w.Noticef("Skipping build directory cleanup step")

	default:
		return errUnknownGitStrategy
	}

	return nil
}

func (b *AbstractShell) writeScript(
	ctx context.Context,
	w ShellWriter,
	buildStage common.BuildStage,
	info common.ShellScriptInfo,
) error {
	methods := map[common.BuildStage]func(context.Context, ShellWriter, common.ShellScriptInfo) error{
		common.BuildStagePrepare:                  b.writePrepareScript,
		common.BuildStageGetSources:               b.writeGetSourcesScript,
		common.BuildStageBootVerifyProbes:         b.writeBootVerifyProbesScript,
		common.BuildStageClearWorktree:            b.writeClearWorktreeScript,
		common.BuildStageRestoreCache:             b.writeRestoreCacheScript,
		common.BuildStageDownloadArtifacts:        b.writeDownloadArtifactsScript,
		common.BuildStageAfterScript:              b.writeAfterScript,
		common.BuildStageArchiveOnSuccessCache:    b.writeArchiveCacheOnSuccessScript,
		common.BuildStageArchiveOnFailureCache:    b.writeArchiveCacheOnFailureScript,
		common.BuildStageUploadOnSuccessArtifacts: b.writeUploadArtifactsOnSuccessScript,
		common.BuildStageUploadOnFailureArtifacts: b.writeUploadArtifactsOnFailureScript,
		common.BuildStageCleanup:                  b.writeCleanupScript,
	}

	fn, ok := methods[buildStage]
	if !ok {
		return b.writeUserScript(w, info, buildStage)
	}
	return fn(ctx, w, info)
}
