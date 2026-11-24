package builder

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"gitlab.com/gitlab-org/gitlab-runner/cache/cachekey"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/builder/variables"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run/cacheprovider"
	"gitlab.com/gitlab-org/gitlab-runner/functions/concrete/run/stages"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	url_helpers "gitlab.com/gitlab-org/gitlab-runner/helpers/url"
)

var (
	gitCleanFlagsDefault = []string{"-ffdx"}
	gitFetchFlagsDefault = []string{"--prune", "--quiet"}
)

func Build(job spec.Job, vars variables.Provider, options ...Option) ([]byte, error) {
	opts, err := newOptions(options)
	if err != nil {
		return nil, err
	}

	b := builder{opts: opts, meta: job, variables: vars}

	config := run.Config{
		CacheDir:           opts.cacheDir,
		ArchiverStagingDir: opts.archiverStagingDir,
		Shell:              opts.shell,
		LoginShell:         opts.loginShell,
		Timeout:            time.Duration(b.meta.RunnerInfo.Timeout) * time.Second,
		ID:                 job.ID,
		Token:              job.Token,
		BaseURL:            vars.Get("CI_SERVER_URL"),
	}

	config.GetSources, err = b.buildGetSources()
	if err != nil {
		return nil, err
	}

	config.CacheExtract, err = b.buildCacheExtract()
	if err != nil {
		return nil, err
	}

	config.ArtifactExtract = b.buildArtifactDownloads()
	config.Steps = b.buildSteps()
	config.RunSteps = job.Run
	config.ScriptTimeout = b.buildScriptTimeout()
	config.AfterScriptTimeout = b.buildAfterScriptTimeout()
	config.AfterScriptIgnoreErrors = variables.DefaultBool(
		b.variables, "AFTER_SCRIPT_IGNORE_ERRORS", true,
	)
	config.TraceSections = b.meta.Features.TraceSections

	config.CacheArchive, err = b.buildCacheArchive()
	if err != nil {
		return nil, err
	}

	config.ArtifactsArchive = b.buildArtifactUploads()

	config.Cleanup = b.buildCleanup(config.GetSources)

	return json.Marshal(config)
}

type builder struct {
	opts      options
	variables variables.Provider
	meta      spec.Job
}

func (b *builder) buildGetSources() (stages.GetSources, error) {
	gitAuthHelper := url_helpers.NewGitAuthHelper(url_helpers.GitAuthConfig{
		CloneURL:               b.opts.cloneURL,
		CredentialsURL:         b.variables.Get("CI_SERVER_URL"),
		RepoURL:                b.meta.GitInfo.RepoURL,
		GitSubmoduleForceHTTPS: variables.DefaultBool(b.variables, "GIT_SUBMODULE_FORCE_HTTPS", false),
		Token:                  b.meta.Token,
		ProjectPath:            b.variables.Get("CI_PROJECT_PATH"),
		Server: url_helpers.GitAuthServerConfig{
			Host:    b.variables.Get("CI_SERVER_HOST"),
			SSHHost: b.variables.Get("CI_SERVER_SHELL_SSH_HOST"),
			SSHPort: b.variables.Get("CI_SERVER_SHELL_SSH_PORT"),
		},
	}, !b.isFeatureFlagOn(featureflags.GitURLsWithoutTokens))

	remoteURL, err := gitAuthHelper.GetRemoteURL()
	if err != nil {
		return stages.GetSources{}, err
	}

	insteadOfs, err := gitAuthHelper.GetInsteadOfs()
	if err != nil {
		return stages.GetSources{}, err
	}

	// Strip user info: the API-supplied URL may embed the job token,
	// which would leak via stages/get_sources.go's insteadOf rewrite
	// into `git remote -v` and into the serialized config. Auth comes
	// from helper InsteadOfs + the per-job credential helper. Fail
	// loud on a parse error rather than silently fall through with the
	// raw URL, which would defeat the strip.
	parsedRepo, err := url.Parse(b.meta.GitInfo.RepoURL)
	if err != nil {
		return stages.GetSources{}, fmt.Errorf("parsing repo URL: %w", err)
	}
	parsedRepo.User = nil
	repoURL := parsedRepo.String()

	defaultGitStrategy := "clone"
	if b.meta.AllowGitFetch {
		defaultGitStrategy = "fetch"
	}

	return stages.GetSources{
		AllowGitFetch:                   b.meta.AllowGitFetch,
		Checkout:                        variables.DefaultBool(b.variables, "GIT_CHECKOUT", true),
		MaxAttempts:                     variables.DefaultIntClamp(b.variables, "GET_SOURCES_ATTEMPTS", 1, 1, 10),
		UseExponentialBackoffStageRetry: b.isFeatureFlagOn(featureflags.UseExponentialBackoffStageRetry),
		SubmoduleStrategy:               variables.Default(b.variables, "GIT_SUBMODULE_STRATEGY", "none", "none", "normal", "recursive"),
		LFSDisabled:                     variables.DefaultBool(b.variables, "GIT_LFS_SKIP_SMUDGE", false),
		LFSPullFlags:                    b.splitVarFlagsDefault("GIT_LFS_PULL_FLAGS", nil),
		Depth:                           b.meta.GitInfo.Depth,
		RepoURL:                         repoURL,
		Refspecs:                        b.meta.GitInfo.Refspecs,
		SHA:                             b.meta.GitInfo.Sha,
		Ref:                             b.meta.GitInfo.Ref,
		GitStrategy:                     variables.Default(b.variables, "GIT_STRATEGY", defaultGitStrategy, "empty", "none", "fetch", "clone"),
		GitCloneFlags:                   b.splitVarFlagsDefault("GIT_CLONE_EXTRA_FLAGS", nil),
		GitFetchFlags:                   b.splitVarFlagsDefault("GIT_FETCH_EXTRA_FLAGS", gitFetchFlagsDefault),
		GitCleanFlags:                   b.splitVarFlagsDefault("GIT_CLEAN_FLAGS", gitCleanFlagsDefault),
		ObjectFormat: func() string {
			if b.meta.GitInfo.RepoObjectFormat != "" {
				return b.meta.GitInfo.RepoObjectFormat
			}
			return "sha1"
		}(),

		SubmoduleDepth:       variables.DefaultIntClamp(b.variables, "GIT_SUBMODULE_DEPTH", b.meta.GitInfo.Depth, 0, 10000),
		SubmoduleUpdateFlags: b.splitVarFlagsDefault("GIT_SUBMODULE_UPDATE_FLAGS", nil),
		SubmodulePaths:       b.splitVarFlags("GIT_SUBMODULE_PATHS"),

		PreCloneStep: stages.Step{
			Step:              "pre_clone_script",
			Script:            b.opts.preCloneScript,
			OnSuccess:         true,
			BashExitCodeCheck: b.isFeatureFlagOn(featureflags.EnableBashExitCodeCheck),
			Debug:             b.opts.debug,
			ScriptSections:    b.isFeatureFlagOn(featureflags.ScriptSections) && b.meta.Features.TraceSections,
			UseLegacyBashEval: b.isFeatureFlagOn(featureflags.UseLegacyBashEval),
		},
		PostCloneStep: stages.Step{
			Step:              "post_clone_script",
			Script:            b.opts.postCloneScript,
			OnSuccess:         true,
			BashExitCodeCheck: b.isFeatureFlagOn(featureflags.EnableBashExitCodeCheck),
			Debug:             b.opts.debug,
			ScriptSections:    b.isFeatureFlagOn(featureflags.ScriptSections) && b.meta.Features.TraceSections,
			UseLegacyBashEval: b.isFeatureFlagOn(featureflags.UseLegacyBashEval),
		},

		ClearWorktreeOnRetry:  true,
		UseNativeClone:        b.isFeatureFlagOn(featureflags.UseGitNativeClone),
		UseBundleURIs:         b.isFeatureFlagOn(featureflags.UseGitBundleURIs),
		UsePackfileURIs:       b.opts.usePackfileURIs,
		SafeDirectoryCheckout: b.opts.safeDirectoryCheckout,
		CleanGitConfig:        b.opts.gitCleanConfig,
		UseProactiveAuth:      b.isFeatureFlagOn(featureflags.UseGitProactiveAuth),
		IsSharedEnv:           b.opts.isSharedEnv,
		UseCredentialHelper:   b.isFeatureFlagOn(featureflags.GitURLsWithoutTokens),
		RemoteHost:            url_helpers.OnlySchemeAndHost(remoteURL).String(),
		InsteadOfs:            insteadOfs,
		GitalyCorrelationID:   b.opts.gitalyCorrelationID,
		UserAgent:             b.opts.userAgent,
	}, nil
}

func (b *builder) buildCacheExtract() ([]stages.CacheExtract, error) {
	var extracts []stages.CacheExtract

	for _, cache := range b.meta.Cache {
		if len(cache.Paths) == 0 && !cache.Untracked {
			continue
		}

		// Expand $VAR before classifying — without this, cache.policy: $MY_POLICY
		// would fall into the default arm and the cache stage would be skipped.
		policy := spec.CachePolicy(b.variables.ExpandValue(string(cache.Policy)))
		switch policy {
		case spec.CachePolicyUndefined, spec.CachePolicyPullPush, spec.CachePolicyPull:
		case spec.CachePolicyPush:
			continue
		default:
			// Surface unknown policy values as a hard error so a typo in
			// $CACHE_POLICY doesn't silently disable caching.
			humanKey, _, _, keyErr := b.cacheKey(cache.Key)
			if keyErr != nil || humanKey == "" {
				humanKey = cache.Key
			}
			return nil, fmt.Errorf("unknown cache policy %s for %s", policy, humanKey)
		}

		sources, warnings, err := b.buildCacheSources(cache)
		if err != nil {
			return nil, err
		}
		if len(sources) == 0 {
			continue
		}

		extracts = append(extracts, stages.CacheExtract{
			Sources:                         sources,
			Warnings:                        warnings,
			Timeout:                         variables.DefaultIntClamp(b.variables, "CACHE_REQUEST_TIMEOUT", 10, 1, 120),
			Concurrency:                     variables.DefaultIntClamp(b.variables, "FASTZIP_EXTRACTOR_CONCURRENCY", 0, 0, 128),
			Paths:                           cache.Paths,
			MaxAttempts:                     variables.DefaultIntClamp(b.variables, "RESTORE_CACHE_ATTEMPTS", 1, 1, 10),
			RedactURL:                       b.opts.cacheRedactURL,
			UseExponentialBackoffStageRetry: b.isFeatureFlagOn(featureflags.UseExponentialBackoffStageRetry),
		})
	}

	return extracts, nil
}

//nolint:gocognit,nestif
func (b *builder) buildCacheSources(cache spec.Cache) ([]stages.CacheSource, []string, error) {
	var sources []stages.CacheSource
	var warnings []string

	addSourceWithKey := func(humanKey, resolvedKey string, keyWarnings []string) error {
		var desc cacheprovider.Descriptor
		if b.opts.cacheDownloadDescriptor != nil {
			var err error
			desc, err = b.opts.cacheDownloadDescriptor(resolvedKey)
			if err != nil {
				return err
			}
		}

		sources = append(sources, stages.CacheSource{
			Name:       humanKey,
			Key:        resolvedKey,
			Descriptor: desc,
			Warnings:   keyWarnings,
		})
		return nil
	}

	addSource := func(key string, checks ...func(humanKey string) bool) error {
		humanKey, resolvedKey, keyWarnings, err := b.cacheKey(key)
		if err != nil {
			warnings = append(warnings, keyWarnings...)
			warnings = append(warnings, fmt.Sprintf("Skipping cache extraction due to %v", err))
			return nil // non-fatal: skip this source
		}
		for _, check := range checks {
			if !check(humanKey) {
				return nil
			}
		}
		return addSourceWithKey(humanKey, resolvedKey, keyWarnings)
	}

	primaryHuman, primaryResolved, primaryWarnings, err := b.cacheKey(cache.Key)
	if err != nil {
		warnings = append(warnings, primaryWarnings...)
		warnings = append(warnings, fmt.Sprintf("Skipping cache extraction due to %v", err))
		// fall through: still try fallback keys below
	} else {
		var desc cacheprovider.Descriptor
		if b.opts.cacheDownloadDescriptor != nil {
			desc, err = b.opts.cacheDownloadDescriptor(primaryResolved)
			if err != nil {
				return nil, nil, err
			}
		}

		// Alternate key is the FF_HASH_CACHE_KEYS-opposite form so toggling the flag doesn't silently drop existing caches.
		alternateResolved := b.cacheAlternateKey(primaryHuman, primaryResolved)

		var altDesc cacheprovider.Descriptor
		var altKey string
		if alternateResolved != primaryResolved {
			altKey = alternateResolved
			if b.opts.alternateCacheDownloadDescriptor != nil {
				altDesc, err = b.opts.alternateCacheDownloadDescriptor(alternateResolved)
				if err != nil {
					return nil, nil, err
				}
			}
		}

		sources = append(sources, stages.CacheSource{
			Name:                primaryHuman,
			Key:                 primaryResolved,
			Descriptor:          desc,
			AlternateKey:        altKey,
			AlternateDescriptor: altDesc,
			Warnings:            primaryWarnings,
		})
	}

	for _, fk := range cache.FallbackKeys {
		_ = addSource(fk)
	}

	if fk := b.variables.Get("CACHE_FALLBACK_KEY"); fk != "" {
		// Check against humanKey (post-expansion), not the raw value, to prevent bypass via CACHE_FALLBACK_KEY=$VAR.
		_ = addSource(fk, func(humanKey string) bool {
			const blockedSuffix = "-protected"
			// Local cache directories can be on a case-insensitive file system, where a key such as
			// `MAIN-PROTECTED` resolves to the archive of `main-protected`.
			if strings.HasSuffix(strings.ToLower(strings.TrimRight(humanKey, ". ")), blockedSuffix) {
				warnings = append(warnings,
					fmt.Sprintf("CACHE_FALLBACK_KEY %q not allowed to end in %q", humanKey, blockedSuffix),
				)
				return false
			}
			// Used unhashed, a key shaped like a hashed object name resolves to the cache of a protected key that
			// hashes to it, which the suffix check cannot see.
			if cachekey.IsHashedObjectName(humanKey) {
				warnings = append(warnings,
					fmt.Sprintf("CACHE_FALLBACK_KEY %q not allowed to have the shape of a hashed cache key", humanKey),
				)
				return false
			}
			return true
		})
	}

	return sources, warnings, nil
}

//nolint:gocognit
func (b *builder) buildCacheArchive() ([]stages.CacheArchive, error) {
	var archives []stages.CacheArchive

	for _, cache := range b.meta.Cache {
		if len(cache.Paths) == 0 && !cache.Untracked {
			continue
		}

		humanKey, resolvedKey, warnings, err := b.cacheKey(cache.Key)
		if err != nil {
			continue
		}

		policy := spec.CachePolicy(b.variables.ExpandValue(string(cache.Policy)))
		switch policy {
		case spec.CachePolicyUndefined, spec.CachePolicyPullPush, spec.CachePolicyPush:
		case spec.CachePolicyPull:
			continue
		default:
			return nil, fmt.Errorf("unknown cache policy %s for %s", policy, humanKey)
		}

		// AlternateKey is the FF-opposite local cache path so
		// cache-archiver can rename the previous-FF archive into the
		// current-FF path (commands/helpers/cache_archiver.go:251).
		alternateResolved := b.cacheAlternateKey(humanKey, resolvedKey)
		if alternateResolved == resolvedKey {
			alternateResolved = ""
		}

		archive := stages.CacheArchive{
			Name:                   humanKey,
			Key:                    resolvedKey,
			AlternateKey:           alternateResolved,
			Warnings:               warnings,
			Untracked:              cache.Untracked,
			Paths:                  cache.Paths,
			ArchiverFormat:         variables.Default(b.variables, "CACHE_COMPRESSION_FORMAT", b.opts.cacheArchiveFormat),
			CompressionLevel:       variables.Default(b.variables, "CACHE_COMPRESSION_LEVEL", "default"),
			Timeout:                variables.DefaultIntClamp(b.variables, "CACHE_REQUEST_TIMEOUT", 10, 1, 120),
			MaxUploadedArchiveSize: b.opts.cacheMaxUploadArchiveSize,
			RedactURL:              b.opts.cacheRedactURL,
			OnSuccess:              cache.When.OnSuccess(),
			OnFailure:              cache.When.OnFailure(),
		}

		if b.opts.cacheUploadDescriptor != nil {
			archive.Descriptor, err = b.opts.cacheUploadDescriptor(resolvedKey)
			if err != nil {
				return nil, err
			}
		}

		archives = append(archives, archive)
	}

	return archives, nil
}

func (b *builder) buildArtifactDownloads() []stages.ArtifactDownload {
	var downloads []stages.ArtifactDownload

	for _, dep := range b.meta.Dependencies {
		if dep.ArtifactsFile.Filename == "" {
			continue
		}

		downloads = append(downloads, stages.ArtifactDownload{
			ID:                              dep.ID,
			Token:                           dep.Token,
			ArtifactName:                    dep.Name,
			Filename:                        dep.ArtifactsFile.Filename,
			DownloadAttempts:                variables.DefaultIntClamp(b.variables, "ARTIFACT_DOWNLOAD_ATTEMPTS", 1, 1, 10),
			Concurrency:                     variables.DefaultIntClamp(b.variables, "FASTZIP_EXTRACTOR_CONCURRENCY", 0, 0, 128),
			UseExponentialBackoffStageRetry: b.isFeatureFlagOn(featureflags.UseExponentialBackoffStageRetry),
			DirectDownload:                  b.opts.artifactDirectDownload,
		})
	}

	return downloads
}

func (b *builder) buildSteps() []stages.Step {
	var steps []stages.Step
	var afterScript []stages.Step

	configure := func(step stages.Step) stages.Step {
		step.BashExitCodeCheck = b.isFeatureFlagOn(featureflags.EnableBashExitCodeCheck)
		step.Debug = b.opts.debug
		step.ScriptSections = b.isFeatureFlagOn(featureflags.ScriptSections) && b.meta.Features.TraceSections
		step.UseLegacyBashEval = b.isFeatureFlagOn(featureflags.UseLegacyBashEval)
		return step
	}

	for _, step := range b.meta.Steps {
		script := step.Script

		// release step has special handling: expand values
		if step.Name == "release" {
			script = slices.Clone(script)
			for i, s := range script {
				script[i] = b.variables.ExpandValue(s)
			}
		}

		s := configure(stages.Step{
			Step:         string(step.Name),
			Script:       script,
			AllowFailure: step.AllowFailure,
			OnSuccess:    step.When.OnSuccess(),
			OnFailure:    step.When.OnFailure(),
		})

		if step.Name == spec.StepNameAfterScript {
			s.OnSuccess = true
			s.OnFailure = true
			afterScript = append(afterScript, s)
			continue
		}

		// pre_build_script and post_build_script run inside the user step's shell so
		// shell-only state (exports, set options, function defs, cd) carries over.
		s.Script = slices.Concat(b.opts.preBuildScript, s.Script, b.opts.postBuildScript)

		steps = append(steps, s)
	}

	steps = append(steps, afterScript...)

	return steps
}

// buildScriptTimeout returns the script-phase timeout.
// Zero means "use the job-level timeout" (Config.Timeout).
func (b *builder) buildScriptTimeout() time.Duration {
	return parseStageTimeout(b.variables.Get("RUNNER_SCRIPT_TIMEOUT"), 0)
}

func (b *builder) buildAfterScriptTimeout() time.Duration {
	return parseStageTimeout(b.variables.Get("RUNNER_AFTER_SCRIPT_TIMEOUT"), 5*time.Minute)
}

// parseStageTimeout parses a stage timeout string, falling back to the given default for empty, unparseable, or negative values.
func parseStageTimeout(raw string, fallback time.Duration) time.Duration {
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	if d < 0 {
		return fallback
	}
	return d
}

func (b *builder) buildArtifactUploads() []stages.ArtifactUpload {
	var uploads []stages.ArtifactUpload

	for _, artifact := range b.meta.Artifacts {
		if len(artifact.Paths) == 0 && !artifact.Untracked {
			continue
		}

		upload := stages.ArtifactUpload{
			Untracked:             artifact.Untracked,
			Paths:                 artifact.Paths,
			Exclude:               artifact.Exclude,
			ArtifactName:          artifact.Name,
			ExpireIn:              artifact.ExpireIn,
			Format:                string(artifact.Format),
			CompressionLevel:      variables.Default(b.variables, "ARTIFACT_COMPRESSION_LEVEL", "default"),
			Type:                  artifact.Type,
			Timeout:               b.opts.artifactUploadTimeout,
			ResponseHeaderTimeout: b.opts.artifactResponseHeaderTimeout,
			OnSuccess:             artifact.When.OnSuccess(),
			OnFailure:             artifact.When.OnFailure(),
		}

		if b.shouldGenerateArtifactMetadata(artifact) {
			upload.Metadata = b.buildArtifactMetadata()
		}

		uploads = append(uploads, upload)
	}

	return uploads
}

func (b *builder) shouldGenerateArtifactMetadata(artifact spec.Artifact) bool {
	enabled := variables.DefaultBool(b.variables, "RUNNER_GENERATE_ARTIFACTS_METADATA", false)
	// Currently only zip artifacts are supported as artifact metadata effectively
	// adds another file to the archive.
	// https://gitlab.com/gitlab-org/gitlab/-/issues/367203#note_1059841610
	return enabled && artifact.Format == spec.ArtifactFormatZip
}

func (b *builder) buildArtifactMetadata() *stages.ArtifactMetadata {
	schemaVersion := variables.Default(b.variables, "SLSA_PROVENANCE_SCHEMA_VERSION", "unknown")

	meta := &stages.ArtifactMetadata{
		RunnerID: b.variables.Get("CI_RUNNER_ID"),
		// Strip userinfo (gitlab-ci-token) before the URL flows into SLSA provenance JSON.
		RepoURL:       strings.TrimSuffix(b.meta.RepoCleanURL(), ".git"),
		RepoDigest:    b.meta.GitInfo.Sha,
		JobName:       b.meta.JobInfo.Name,
		ExecutorName:  b.opts.executorName,
		RunnerName:    b.opts.runnerName,
		StartedAt:     b.opts.startedAt.Format(time.RFC3339),
		SchemaVersion: schemaVersion,
	}

	for _, v := range b.meta.Variables {
		meta.Parameters = append(meta.Parameters, v.Key)
	}

	return meta
}

func (b *builder) buildCleanup(getSources stages.GetSources) stages.Cleanup {
	return stages.Cleanup{
		GitStrategy:       getSources.GitStrategy,
		SubmoduleStrategy: getSources.SubmoduleStrategy,
		GitCleanFlags:     getSources.GitCleanFlags,
		EnableJobCleanup:  b.isFeatureFlagOn(featureflags.EnableJobCleanup),
		CleanGitConfig:    b.opts.gitCleanConfig,
	}
}

func (b *builder) cacheKey(name string) (string, string, []string, error) {
	// Virtual-root prefix prevents a leading / or .. in JobName/Ref from producing an unexpected key,
	// especially under FF_HASH_CACHE_KEYS=on where humanKey is used unsanitized.
	rawKey := path.Join("/", b.meta.JobInfo.Name, b.meta.GitInfo.Ref)[1:]
	if name != "" {
		rawKey = b.variables.ExpandValue(name)
	}

	var warnings []string
	var humanKey string
	if b.isFeatureFlagOn(featureflags.HashCacheKeys) {
		humanKey = rawKey
	} else {
		sanitized, err := cachekey.Sanitize(rawKey)
		switch {
		case err != nil:
			warnings = append(warnings, err.Error())
		case sanitized != rawKey:
			warnings = append(warnings, fmt.Sprintf("cache key %q sanitized to %q", rawKey, sanitized))
		}
		humanKey = sanitized
	}

	if humanKey == "" {
		return "", "", warnings, fmt.Errorf("empty cache key")
	}

	resolvedKey := humanKey
	if b.isFeatureFlagOn(featureflags.HashCacheKeys) {
		resolvedKey = fmt.Sprintf("%x", sha256.Sum256([]byte(humanKey)))
	}

	return humanKey, resolvedKey, warnings, nil
}

// cacheAlternateKey returns the FF_HASH_CACHE_KEYS-opposite form of a cache key. With hashing enabled, humanKey
// is unsanitized, so the alternate is the sanitized key (where runners with hashing disabled store the archive)
// rather than humanKey itself, which could resolve outside the cache directory. If the key cannot be sanitized,
// no unhashed archive can exist, and resolvedKey is returned so callers treat it as having no alternate.
func (b *builder) cacheAlternateKey(humanKey, resolvedKey string) string {
	if !b.isFeatureFlagOn(featureflags.HashCacheKeys) {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(humanKey)))
	}

	sanitized, err := cachekey.Sanitize(humanKey)
	if err != nil {
		return resolvedKey
	}
	return sanitized
}

func (b *builder) isFeatureFlagOn(flag string) bool {
	if b.opts.isFeatureFlagOn != nil {
		return b.opts.isFeatureFlagOn(flag)
	}
	return variables.DefaultBool(b.variables, flag, false)
}

func (b *builder) splitVarFlags(varName string) []string {
	v := b.variables.Get(varName)
	if v == "" {
		return nil
	}
	return strings.Fields(v)
}

// splitVarFlagsDefault returns the split flags for varName, falling back to
// def when the variable is unset. The literal value "none" yields an empty
// slice, allowing users to opt out of any default flags.
func (b *builder) splitVarFlagsDefault(varName string, def []string) []string {
	v := b.variables.Get(varName)
	if v == "" {
		return def
	}
	if v == "none" {
		return nil
	}
	return strings.Fields(v)
}
