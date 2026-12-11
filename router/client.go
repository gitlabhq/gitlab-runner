package router

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"gitlab.com/gitlab-org/labkit/v2/fields"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/circuitbreaker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/network"
	"gitlab.com/gitlab-org/gitlab-runner/router/rpc"
)

var (
	_ common.Network       = (*Client)(nil)
	_ prometheus.Collector = (*Client)(nil)
)

const (
	requestIDMetadataKey = "x-request-id" // lowercase version of X-Request-ID
	// lastUpdateMetadataKey carries the queue-version token GitLab Relay (KAS) relays
	// back from Rails. Echoing it as `last_update` on the next request is what lets
	// Workhorse coalesce Job Router long-polls. Lowercase form of X-GitLab-Last-Update.
	lastUpdateMetadataKey = "x-gitlab-last-update"
	// retryAfterMetadataKey carries GitLab's Retry-After header, relayed by GitLab
	// Relay (KAS) when the job request was rate limited. Lowercase form of Retry-After.
	retryAfterMetadataKey = "retry-after"
	// grpcCodeLogField carries the gRPC status code of a failed GetJob, the
	// counterpart of the "status" field on the direct HTTP path. Same key GitLab
	// Relay (KAS) logs it under; LabKit has no standard field for it.
	grpcCodeLogField = "grpc_code"
	// jobRouterURLLogField carries the router address a GetJob was sent to. Same
	// key as the job_router_url config option that can override that address.
	jobRouterURLLogField = "job_router_url"
	// discoveryTTL bounds how long a runner keeps polling GitLab directly after
	// a "no router" answer or a failed lookup, and how long a changed address
	// takes to reach it. Turning the router off does not wait for it.
	discoveryTTL = 5 * time.Minute

	// routerBreakerFailureThreshold is the number of consecutive router failures
	// that trips the breaker; fewer are treated as transient.
	routerBreakerFailureThreshold = 3
	// routerBreakerOpenTimeout is how long the breaker stays open before allowing
	// a trial request to test recovery.
	routerBreakerOpenTimeout = 30 * time.Second
	// routerBreakerFailureGrace requires failures to persist for at least this
	// long before tripping, so a burst of simultaneous failures (e.g. a shared
	// connection dropping during a router rollout) does not trip the breaker -
	// only a sustained outage does. Initial estimate, tunable via gitlab-runner#39407.
	routerBreakerFailureGrace = 5 * time.Second
)

// isRouterFailure reports whether a GetJob gRPC code means the router is
// unreachable and should count toward tripping the breaker. It covers only
// availability/transport failures, which the non-router path also treats as
// healthy. Server-side and request-level errors (Internal, InvalidArgument, etc.)
// fall through to the default handling (mark the runner unhealthy); Unimplemented
// is the deliberate-disable path, handled separately.
func isRouterFailure(code codes.Code) bool {
	switch code {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return true
	default:
		return false
	}
}

type Delegate interface {
	common.Network
	PrepareJobRequest(config common.RunnerConfig, sessionInfo *common.SessionInfo) common.JobRequest
	GetRouterDiscovery(ctx context.Context, config common.RunnerConfig) *common.RouterDiscovery
	SetLastUpdate(config common.RunnerConfig, lastUpdate string)
}

type Client struct {
	common.Network // delegate all the methods except RequestJob()
	delegate       Delegate
	factory        *ClientConnFactory
	breaker        *circuitbreaker.Breaker
	metrics        *clientMetrics
	mu             sync.Mutex
	disco          *common.RouterDiscovery
	discoExpiresAt time.Time
}

func NewClient(delegate Delegate, certDirectory, userAgent string) *Client {
	return &Client{
		Network:  delegate,
		delegate: delegate,
		factory:  NewClientConnFactory(certDirectory, userAgent),
		metrics:  newClientMetrics(),
		breaker: circuitbreaker.New(routerBreakerFailureThreshold, routerBreakerOpenTimeout,
			circuitbreaker.WithFailureGrace(routerBreakerFailureGrace),
			circuitbreaker.WithMetrics(metricsNamespace, metricsSubsystem+"_circuit_breaker")),
	}
}

func (c *Client) Describe(ch chan<- *prometheus.Desc) {
	c.breaker.Describe(ch)
	c.metrics.Describe(ch)
}

func (c *Client) Collect(ch chan<- prometheus.Metric) {
	c.breaker.Collect(ch)
	c.metrics.Collect(ch)
}

func (c *Client) Shutdown() {
	c.factory.Shutdown()
}

func (c *Client) RequestJob(ctx context.Context, config common.RunnerConfig, sessionInfo *common.SessionInfo) (*spec.Job, bool) {
	if !config.IsFeatureFlagOn(featureflags.UseJobRouter) {
		return c.delegate.RequestJob(ctx, config, sessionInfo)
	}

	disco := c.getRouterDiscovery(ctx, config)
	if disco == nil {
		return c.fallback(ctx, config, sessionInfo, fallbackNoDiscovery)
	}

	permit, ok := c.breaker.Acquire()
	if !ok {
		return c.fallback(ctx, config, sessionInfo, fallbackBreakerOpen)
	}

	jobRequest := c.delegate.PrepareJobRequest(config, sessionInfo)
	jobRequestJSON, err := json.Marshal(jobRequest)
	if err != nil {
		permit.Abort()
		config.Log().WithError(err).Error("json.Marshal()")
		return nil, false
	}

	client, err := c.factory.Dial(DialTarget{
		URL:         disco.ServerURL,
		Token:       config.Token,
		TLSCAFile:   config.TLSCAFile, // use the same TLS bits as for the main GitLab URL
		TLSCertFile: config.TLSCertFile,
		TLSKeyFile:  config.TLSKeyFile,
	})
	if err != nil {
		if permit.Failure() {
			config.Log().WithError(err).WithField(jobRouterURLLogField, disco.ServerURL).
				Warn("Job router circuit breaker tripped on dial failure, falling back to direct job requests")
		} else {
			config.Log().WithError(err).WithField(jobRouterURLLogField, disco.ServerURL).
				Warn("Job router dial failed, falling back to direct job requests")
		}
		return c.fallback(ctx, config, sessionInfo, fallbackDialFailed)
	}
	defer client.Done()

	var responseMD metadata.MD
	requestCorrelationID := network.NewCorrelationID()
	getJobStart := time.Now()
	job, err := rpc.NewJobRouterClient(client).GetJob(
		metadata.NewOutgoingContext(ctx, metadata.Pairs(
			requestIDMetadataKey, requestCorrelationID,
		)),
		&rpc.GetJobRequest{
			JobRequest: jobRequestJSON,
		},
		grpc.Header(&responseMD),
	)
	// Observed before the response is decoded, so the duration covers the RPC only
	// and stays comparable with the GitLab Relay (KAS)-side histogram. The result label therefore
	// classifies the RPC outcome, not the decode: a payload that later fails to
	// unmarshal still counts as a job.
	c.metrics.observeGetJob(
		config.RunnerCredentials.ShortDescription(),
		config.SystemID,
		classifyGetJob(job, err),
		time.Since(getJobStart).Seconds(),
	)
	c.metrics.recordGetJobRequest(config.RunnerCredentials.ShortDescription(), config.SystemID, status.Code(err))
	if err != nil {
		healthy, reason := c.handleRouterError(ctx, permit, err, responseMD, requestCorrelationID, disco, config)
		if reason != fallbackNone {
			return c.fallback(ctx, config, sessionInfo, reason)
		}
		return nil, healthy
	}

	if permit.Success() {
		config.Log().WithField(jobRouterURLLogField, disco.ServerURL).
			Info("Job router recovered, resuming routing")
	}

	// Feed the queue-version token back so the next PrepareJobRequest echoes it as
	// `last_update`, enabling Workhorse to coalesce the long-poll on this endpoint.
	if lu := responseMD[lastUpdateMetadataKey]; len(lu) > 0 {
		c.delegate.SetLastUpdate(config, lu[0])
	}

	return parseJobResponse(job, responseMD, disco, requestCorrelationID, config)
}

// classifyGetJob maps a GetJob RPC outcome onto the result label. An empty payload
// is the router saying "no job available", which is the common long-poll outcome
// rather than an error.
func classifyGetJob(job *rpc.GetJobResponse, err error) getJobResult {
	switch {
	case err != nil:
		return getJobResultError
	case len(job.JobResponse) == 0:
		return getJobResultNoJob
	default:
		return getJobResultJob
	}
}

// fallback records the fallback in metrics and serves the job request directly
// from GitLab. Every path in RequestJob that bypasses the router routes through
// here so the fallbacks_total counter stays in sync with the actual behaviour.
func (c *Client) fallback(ctx context.Context, config common.RunnerConfig, sessionInfo *common.SessionInfo, reason fallbackReason) (*spec.Job, bool) {
	c.metrics.recordFallback(reason)
	return c.delegate.RequestJob(ctx, config, sessionInfo)
}

// handleRouterError records a breaker outcome for a failed GetJob and tells the
// caller what to do next via two mutually exclusive outputs:
//   - reason != fallbackNone: bypass the router and poll GitLab directly; reason
//     is also the label for the fallbacks metric. healthy is unused.
//   - reason == fallbackNone: no job this poll; return (nil, healthy), where healthy
//     reports whether the runner should stay healthy and keep polling the router.
func (c *Client) handleRouterError(
	ctx context.Context,
	permit *circuitbreaker.Permit,
	err error,
	responseMD metadata.MD,
	requestCorrelationID string,
	disco *common.RouterDiscovery,
	config common.RunnerConfig,
) (healthy bool, reason fallbackReason) {
	// Every branch logs the same three fields so one line is enough to find the
	// matching GitLab Relay (KAS) entry and tell routers apart.
	code := status.Code(err)
	logger := config.Log().WithFields(logrus.Fields{
		fields.CorrelationID: metadataValue(responseMD, requestIDMetadataKey, requestCorrelationID),
		jobRouterURLLogField: disco.ServerURL,
		grpcCodeLogField:     code.String(),
	})

	switch {
	case code == codes.Unimplemented:
		// Job router deliberately disabled. The router answered, so the breaker is
		// fine; drop the cached router to force re-discovery, then fall back to Rails.
		permit.Success()
		c.invalidateRouterDiscovery()
		logger.Info("Job router is disabled, falling back to direct job requests")
		return false, fallbackRouterDisabled
	case isRouterFailure(code):
		// The router is unreachable: count it toward the breaker. On trip, fall back;
		// below the threshold, treat it as transient and keep polling the router.
		if permit.Failure() {
			logger.WithError(err).Warn("Job router circuit breaker tripped, falling back to direct job requests")
			return false, fallbackBreakerTripped
		}
		logger.WithError(err).Error("Error requesting a job")
		return true, fallbackNone
	case code == codes.PermissionDenied:
		// The runner is forbidden (403). The router responded, so the breaker is
		// satisfied, but the runner is unhealthy — same as the direct HTTP path.
		permit.Success()
		logger.WithError(err).Error("Error requesting a job")
		return false, fallbackNone
	case code == codes.ResourceExhausted:
		// GitLab rate limited the job request (429). Same as the direct HTTP path:
		// warn with the Retry-After GitLab Relay (KAS) forwards, report no job with the
		// runner healthy so its request_concurrency slot is released, and flag the
		// push-back for adaptive request concurrency as the HTTP retry layer does.
		permit.Success()
		network.MarkRetryAttempted(ctx)
		logger.WithField("retry_after", metadataValue(responseMD, retryAfterMetadataKey, "")).
			Warningln("Checking for jobs...", "rate limited")
		return true, fallbackNone
	default:
		// The router responded (it is reachable), so the breaker is satisfied even
		// though the request itself failed. All other errors (e.g. FailedPrecondition
		// for a 409 when another runner took the build) are transient and must not
		// count towards unhealthy_requests_limit.
		permit.Success()
		logger.WithError(err).Error("Error requesting a job")
		return true, fallbackNone
	}
}

// parseJobResponse decodes a successful GetJob response into a job. A response
// with no payload means no job was available (healthy, keep polling).
func parseJobResponse(job *rpc.GetJobResponse, responseMD metadata.MD, disco *common.RouterDiscovery, requestCorrelationID string, config common.RunnerConfig) (*spec.Job, bool) {
	if len(job.JobResponse) == 0 {
		return nil, true
	}
	correlationID := metadataValue(responseMD, requestIDMetadataKey, requestCorrelationID)
	var response network.JobRequestResponse
	if err := json.Unmarshal(job.JobResponse, &response); err != nil {
		config.Log().WithError(err).WithFields(logrus.Fields{
			fields.CorrelationID: correlationID,
			jobRouterURLLogField: disco.ServerURL,
		}).Error("json.Unmarshal()")
		return nil, false
	}
	response.TLSData = disco.TLSData
	response.JobRequestCorrelationID = correlationID
	return response.ToJob(), true
}

// metadataValue returns the first value for key in md, or fallback if there is none.
func metadataValue(md metadata.MD, key, fallback string) string {
	if values := md[key]; len(values) > 0 {
		return values[0]
	}
	return fallback
}

func (c *Client) getRouterDiscovery(ctx context.Context, config common.RunnerConfig) *common.RouterDiscovery {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.discoExpiresAt.After(time.Now()) {
		c.metrics.recordCacheEvent(cacheHit)
		return routerTarget(c.disco, config)
	}
	c.metrics.recordCacheEvent(cacheMiss)
	previous := routerTarget(c.disco, config)
	c.disco = c.delegate.GetRouterDiscovery(ctx, config)
	c.discoExpiresAt = time.Now().Add(discoveryTTL)
	disco := routerTarget(c.disco, config)
	if disco != nil && (previous == nil || previous.ServerURL != disco.ServerURL) {
		config.Log().Info("Using job router at " + disco.ServerURL)
	}
	return disco
}

// routerTarget applies job_router_url, if set, on top of the cached discovery.
// Discovery still decides whether the router is used and supplies the job's
// TLS data. Applying the override per lookup lets a config reload take effect
// on the next poll.
func routerTarget(disco *common.RouterDiscovery, config common.RunnerConfig) *common.RouterDiscovery {
	if disco == nil || config.JobRouterURL == "" {
		return disco
	}
	target := *disco
	target.ServerURL = config.JobRouterURL
	return &target
}

func (c *Client) invalidateRouterDiscovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disco = nil
	c.discoExpiresAt = time.Time{}
}
