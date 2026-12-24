package common

import (
	"os"
	"time"

	"github.com/go-http-utils/headers"
)

const DefaultTimeout = 7200
const DefaultExecTimeout = 1800
const DefaultCICDConfigFile = ".gitlab-ci.yml"
const CheckInterval = 3 * time.Second
const NotHealthyCheckInterval = 300
const ReloadConfigInterval = 3 * time.Second
const DefaultUnhealthyRequestsLimit = 3
const DefaultUnhealthyInterval = 60 * time.Minute
const DefaultUnhealthyBackoffInitial = 30 * time.Second
const DefaultfinalUpdateBackoffMax = 60 * time.Minute
const DefaultFinalUpdateRetryLimit = 10
const DefaultWaitForServicesTimeout = 30
const DefaultShutdownTimeout = 30 * time.Second
const PreparationRetries = 3
const DefaultGetSourcesAttempts = 1
const DefaultArtifactDownloadAttempts = 1
const DefaultRestoreCacheAttempts = 1
const DefaultExecutorStageAttempts = 1
const DefaultSecretsRetrievalAttempts = 1
const DefaultWindowsNetworkAttachAttempts = 1
const DefaultAfterScriptIgnoreErrors = true
const KubernetesPollInterval = 3
const KubernetesPollTimeout = 180
const KubernetesCleanupResourcesTimeout = 5 * time.Minute
const KubernetesResourceAvailabilityCheckMaxAttempts = 5
const AfterScriptTimeout = 5 * time.Minute
const DefaultMetricsServerPort = 9252
const DefaultCacheRequestTimeout = 10
const DefaultNetworkClientTimeout = 60 * time.Minute
const DefaultArtifactUploadTimeout = time.Hour
const DefaultArtifactResponseHeaderTimeout = 10 * time.Minute
const DefaultSessionTimeout = 30 * time.Minute
const WaitForBuildFinishTimeout = 5 * time.Minute
const SecretVariableDefaultsToFile = true
const TokenResetIntervalFactor = 0.75
const DefaultRequestRetryLimit = 5
const RequestRetryBackoffMin = 500 * time.Millisecond
const DefaultRequestRetryBackoffMax = 2000 * time.Millisecond
const DefaultStageRetryBackoffMin = 5 * time.Second
const DefaultStageRetryBackoffMax = 5 * time.Minute

const (
	DefaultTraceOutputLimit = 4 * 1024 * 1024 // in bytes
	DefaultTracePatchLimit  = 1024 * 1024     // in bytes

	DefaultUpdateInterval = 3 * time.Second
	MaxUpdateInterval     = 15 * time.Minute

	MinTraceForceSendInterval              = 30 * time.Second
	MaxTraceForceSendInterval              = 30 * time.Minute
	TraceForceSendUpdateIntervalMultiplier = 4

	// DefaultReaderBufferSize is the size of the line buffer.
	// Docker/Kubernetes use the same size to split lines
	DefaultReaderBufferSize = 16 * 1024
)

const (
	ExecutorKubernetes = "kubernetes"

	DefaultKubernetesIntegrationTestNamespace = "k8s-runner-integration-tests"
)

var PreparationRetryInterval = 3 * time.Second

const (
	TestAlpineImage     = "alpine:3.14.2"
	TestWindowsImage    = "mcr.microsoft.com/windows/servercore:%s"
	TestPwshImage       = "mcr.microsoft.com/powershell:7.1.1-alpine-3.12-20210125"
	TestDockerDindImage = "docker:27-dind"
	TestDockerGitImage  = "docker:25-git"
)

var (
	TestAlpineNoRootImage                = testFixtureImage("alpine-no-root")
	TestAlpineEntrypointImage            = testFixtureImage("alpine-entrypoint")
	TestAlpineEntrypointStderrImage      = testFixtureImage("alpine-entrypoint-stderr")
	TestAlpineEntrypointPrePostTrapImage = testFixtureImage("alpine-entrypoint-pre-post-trap")
	TestPwshEntrypointPrePostTrapImage   = testFixtureImage("powershell-entrypoint-pre-post-trap")
	TestHelperEntrypointImage            = testFixtureImage("helper-entrypoint")
	TestAlpineIDOverflowImage            = testFixtureImage("alpine-id-overflow")
)

// CI supplies both values when the pipeline has published its own fixture images.
func testFixtureImage(name string) string {
	prefix := os.Getenv("RUNNER_TEST_FIXTURE_IMAGE_PREFIX")
	tag := os.Getenv("RUNNER_TEST_FIXTURE_IMAGE_TAG")
	if prefix == "" || tag == "" {
		prefix = "registry.gitlab.com/gitlab-org/gitlab-runner"
		tag = "latest"
	}
	return prefix + "/" + name + ":" + tag
}

// The liveness test service builds in base-images (dockerfiles/tests) and
// is tagged with that project's release version. CI passes the release it
// pins as RUNNER_IMAGES_VERSION. Without it, as on a developer machine, the
// development tag is used, which base-images points at its newest release;
// CI should never rely on it. The Windows variant takes the nanoserver tag
// suffix.
var (
	TestLivenessImage        = "registry.gitlab.com/gitlab-org/ci-cd/runner-tools/base-images/liveness:" + testImagesVersion(os.Getenv("RUNNER_IMAGES_VERSION"))
	TestLivenessWindowsImage = TestLivenessImage + "-nanoserver-%s"
)

func testImagesVersion(fromEnv string) string {
	if fromEnv == "" {
		return "development"
	}
	return fromEnv
}

// HTTP related constants
const (
	Accept                        = headers.Accept
	AcceptCharset                 = headers.AcceptCharset
	AcceptEncoding                = headers.AcceptEncoding
	AcceptLanguage                = headers.AcceptLanguage
	Authorization                 = headers.Authorization
	CacheControl                  = headers.CacheControl
	ContentLength                 = headers.ContentLength
	ContentMD5                    = headers.ContentMD5
	ContentType                   = headers.ContentType
	DoNotTrack                    = headers.DoNotTrack
	IfMatch                       = headers.IfMatch
	IfModifiedSince               = headers.IfModifiedSince
	IfNoneMatch                   = headers.IfNoneMatch
	IfRange                       = headers.IfRange
	IfUnmodifiedSince             = headers.IfUnmodifiedSince
	MaxForwards                   = headers.MaxForwards
	ProxyAuthorization            = headers.ProxyAuthorization
	Pragma                        = headers.Pragma
	Range                         = headers.Range
	Referer                       = headers.Referer
	UserAgent                     = headers.UserAgent
	TE                            = headers.TE
	Via                           = headers.Via
	Warning                       = headers.Warning
	Cookie                        = headers.Cookie
	Origin                        = headers.Origin
	AcceptDatetime                = headers.AcceptDatetime
	XRequestedWith                = headers.XRequestedWith
	AccessControlAllowOrigin      = headers.AccessControlAllowOrigin
	AccessControlAllowMethods     = headers.AccessControlAllowMethods
	AccessControlAllowHeaders     = headers.AccessControlAllowHeaders
	AccessControlAllowCredentials = headers.AccessControlAllowCredentials
	AccessControlExposeHeaders    = headers.AccessControlExposeHeaders
	AccessControlMaxAge           = headers.AccessControlMaxAge
	AccessControlRequestMethod    = headers.AccessControlRequestMethod
	AccessControlRequestHeaders   = headers.AccessControlRequestHeaders
	AcceptPatch                   = headers.AcceptPatch
	AcceptRanges                  = headers.AcceptRanges
	Allow                         = headers.Allow
	ContentEncoding               = headers.ContentEncoding
	ContentLanguage               = headers.ContentLanguage
	ContentLocation               = headers.ContentLocation
	ContentDisposition            = headers.ContentDisposition
	ContentRange                  = headers.ContentRange
	ETag                          = headers.ETag
	Expires                       = headers.Expires
	LastModified                  = headers.LastModified
	Link                          = headers.Link
	Location                      = headers.Location
	P3P                           = headers.P3P
	ProxyAuthenticate             = headers.ProxyAuthenticate
	Refresh                       = headers.Refresh
	RetryAfter                    = headers.RetryAfter
	Server                        = headers.Server
	SetCookie                     = headers.SetCookie
	StrictTransportSecurity       = headers.StrictTransportSecurity
	TransferEncoding              = headers.TransferEncoding
	Upgrade                       = headers.Upgrade
	Vary                          = headers.Vary
	WWWAuthenticate               = headers.WWWAuthenticate

	// Non-Standard
	XFrameOptions          = headers.XFrameOptions
	XXSSProtection         = headers.XXSSProtection
	ContentSecurityPolicy  = headers.ContentSecurityPolicy
	XContentSecurityPolicy = headers.XContentSecurityPolicy
	XWebKitCSP             = headers.XWebKitCSP
	XContentTypeOptions    = headers.XContentTypeOptions
	XPoweredBy             = headers.XPoweredBy
	XUACompatible          = headers.XUACompatible
	XForwardedProto        = headers.XForwardedProto
	XHTTPMethodOverride    = headers.XHTTPMethodOverride
	XForwardedFor          = headers.XForwardedFor
	XRealIP                = headers.XRealIP
	XCSRFToken             = headers.XCSRFToken
	XRatelimitLimit        = headers.XRatelimitLimit
	XRatelimitRemaining    = headers.XRatelimitRemaining
	XRatelimitReset        = headers.XRatelimitReset

	PrivateToken         = "PRIVATE-TOKEN"
	JobToken             = "JOB-TOKEN"
	RunnerToken          = "RUNNER-TOKEN"
	JobScopedRunnerToken = "JOB-SCOPED-RUNNER-TOKEN"
)
