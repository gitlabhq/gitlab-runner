//go:build !integration

package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/certificate"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/circuitbreaker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/network"
	"gitlab.com/gitlab-org/gitlab-runner/router/rpc"
	"gitlab.com/gitlab-org/labkit/v2/fields"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	fakeJobResponse   = `{"id":1223}`
	responseRequestID = "123-123-123"
)

func TestRequestJob_HappyPath(t *testing.T) {
	doTest := func(t *testing.T, withTLS bool) {
		rc, gitLabURL := setupWithRouter(t, withTLS)
		config := newConfig(gitLabURL)
		sessionInfo := &common.SessionInfo{}
		// Request 1
		job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
		require.True(t, healthy)
		require.NotNil(t, job)
		assert.EqualValues(t, 1223, job.ID) // just ensure we get what the server sent without testing the whole object as it may change.
		assert.Equal(t, responseRequestID, job.JobRequestCorrelationID)

		firstConn := rc.factory.currentConn
		assert.Zero(t, rc.factory.currentConn.numUsers)
		assert.Empty(t, rc.factory.closingConns)
		assert.Same(t, firstConn, rc.factory.currentConn)

		// Request 2 - should reuse the same connection without issues
		job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
		require.True(t, healthy)
		require.NotNil(t, job)
		assert.EqualValues(t, 1223, job.ID)
		assert.Equal(t, responseRequestID, job.JobRequestCorrelationID)

		assert.Zero(t, rc.factory.currentConn.numUsers)
		assert.Empty(t, rc.factory.closingConns)
		assert.Same(t, firstConn, rc.factory.currentConn)

		// Request 3 - should use a new connection since we have a new token
		config.Token = "glrt-new-token!"
		job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
		require.True(t, healthy)
		require.NotNil(t, job)
		assert.Zero(t, rc.factory.currentConn.numUsers)
		assert.Empty(t, rc.factory.closingConns)
		assert.NotSame(t, firstConn, rc.factory.currentConn) // we've used a new gRPC client connection
	}
	t.Run("no TLS", func(t *testing.T) {
		doTest(t, false)
	})
	t.Run("TLS", func(t *testing.T) {
		doTest(t, true)
	})
}

func TestRequestJob_StoresAndEchoesLastUpdate(t *testing.T) {
	routerSrv := &mockRouterServer{t: t, lastUpdateToReturn: "queue-v1"}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	r := grpc.NewServer()
	rpc.RegisterJobRouterServer(r, routerSrv)
	go func() { assert.NoError(t, r.Serve(l)) }()
	t.Cleanup(r.GracefulStop)

	discoveryJSON, err := json.Marshal(&common.RouterDiscovery{
		ServerURL: fmt.Sprintf("grpc://%s", l.Addr()),
	})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := w.Write(discoveryJSON)
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	certDir := t.TempDir()
	rc := NewClient(network.NewGitLabClient(network.WithCertificateDirectory(certDir)), certDir, "runner-test")
	t.Cleanup(rc.Shutdown)
	config := newConfig(server.URL)
	sessionInfo := &common.SessionInfo{}

	// Request 1: the router hands back a last_update token via response metadata.
	_, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)

	// Request 2: the runner must echo that token as last_update in the request body,
	// which is what lets Workhorse coalesce the long-poll.
	_, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)

	routerSrv.mu.Lock()
	defer routerSrv.mu.Unlock()
	require.Len(t, routerSrv.gotBodies, 2)
	// The first request has no last_update yet (nothing stored).
	var body1 map[string]any
	require.NoError(t, json.Unmarshal(routerSrv.gotBodies[0], &body1))
	assert.NotContains(t, body1, "last_update")
	// The second request echoes the token returned by the first response.
	var body2 map[string]any
	require.NoError(t, json.Unmarshal(routerSrv.gotBodies[1], &body2))
	assert.Equal(t, "queue-v1", body2["last_update"])
}

func TestRequestJob_FeatureFlagOff(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, err := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, err)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	defer server.Close()

	certDir := t.TempDir()
	rc := NewClient(
		network.NewGitLabClient(
			network.WithCertificateDirectory(certDir),
		),
		certDir,
		"runner-test",
	)
	defer rc.Shutdown()
	config := newConfig(server.URL)
	config.RunnerSettings.FeatureFlags = nil
	sessionInfo := &common.SessionInfo{}
	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
}

func TestRequestJob_NoRouter(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	})
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, err := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, err)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { // matches everything else
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	defer server.Close()

	certDir := t.TempDir()
	rc := NewClient(
		network.NewGitLabClient(
			network.WithCertificateDirectory(certDir),
		),
		certDir,
		"runner-test",
	)
	defer rc.Shutdown()
	config := newConfig(server.URL)
	sessionInfo := &common.SessionInfo{}
	// Request 1
	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID) // just ensure we get what the server sent without testing the whole object as it may change.
	// Request 2 - should reuse the same connection without issues
	job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
}

func TestRequestJob_JobRouterDisabled_FallsBackAndRediscovers(t *testing.T) {
	routerSrv := &mockRouterServer{t: t, disabled: true}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	r := grpc.NewServer()
	rpc.RegisterJobRouterServer(r, routerSrv)
	go func() { assert.NoError(t, r.Serve(l)) }()
	t.Cleanup(r.GracefulStop)

	discoveryJSON, err := json.Marshal(&common.RouterDiscovery{
		ServerURL: fmt.Sprintf("grpc://%s", l.Addr()),
	})
	require.NoError(t, err)

	var discoveryCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		// First discovery hands out the router; once it is disabled, discovery returns 501.
		if discoveryCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, writeErr := w.Write(discoveryJSON)
			assert.NoError(t, writeErr)
			return
		}
		w.WriteHeader(http.StatusNotImplemented)
	})
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, writeErr := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	certDir := t.TempDir()
	rc := NewClient(
		network.NewGitLabClient(network.WithCertificateDirectory(certDir)),
		certDir,
		"runner-test",
	)
	t.Cleanup(rc.Shutdown)
	config := newConfig(server.URL)
	sessionInfo := &common.SessionInfo{}

	// Request 1: routes through the router, gets Unimplemented, and falls back to a direct job request.
	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
	assert.EqualValues(t, 1, routerSrv.calls.Load())
	// The discovery cache was invalidated, so the next request will re-discover.
	assert.True(t, rc.discoExpiresAt.IsZero())

	// Request 2: re-discovers, finds the router gone (501), and polls GitLab directly.
	job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
	// The router was not used again.
	assert.EqualValues(t, 1, routerSrv.calls.Load())
	assert.EqualValues(t, 2, discoveryCalls.Load())
}

// startMockRouter serves srv on a loopback port and returns its grpc:// address.
func startMockRouter(t *testing.T, srv *mockRouterServer) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	r := grpc.NewServer()
	rpc.RegisterJobRouterServer(r, srv)
	go func() { assert.NoError(t, r.Serve(l)) }()
	t.Cleanup(r.GracefulStop)
	return fmt.Sprintf("grpc://%s", l.Addr())
}

// newGitLabStub serves discovery (501 when disabled) and the direct job request.
func newGitLabStub(t *testing.T, advertisedURL string, disabled bool, discoveryCalls *atomic.Int32) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		discoveryCalls.Add(1)
		if disabled {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		discoveryJSON, err := json.Marshal(&common.RouterDiscovery{ServerURL: advertisedURL})
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := w.Write(discoveryJSON)
		assert.NoError(t, writeErr)
	})
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, writeErr := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

// routerURLLogs returns the "Using job router at" messages recorded by hook, in order.
func routerURLLogs(hook *logrustest.Hook) []string {
	var msgs []string
	for _, e := range hook.AllEntries() {
		if strings.HasPrefix(e.Message, "Using job router at ") {
			msgs = append(msgs, e.Message)
		}
	}
	return msgs
}

func TestRequestJob_ConfiguredJobRouterURL(t *testing.T) {
	newClient := func(t *testing.T) *Client {
		certDir := t.TempDir()
		rc := NewClient(network.NewGitLabClient(network.WithCertificateDirectory(certDir)), certDir, "runner-test")
		t.Cleanup(rc.Shutdown)
		return rc
	}

	t.Run("connects to the configured address, not the advertised one", func(t *testing.T) {
		configured := &mockRouterServer{t: t}
		configuredURL := startMockRouter(t, configured)
		var discoveryCalls atomic.Int32
		// GitLab advertises an address nothing listens on; the configured one must win.
		gitLabURL := newGitLabStub(t, "grpc://127.0.0.1:1", false, &discoveryCalls)

		rc := newClient(t)
		config := newConfig(gitLabURL)
		logger, hook := logrustest.NewNullLogger()
		config.Logger = logger
		config.JobRouterURL = configuredURL

		job, healthy := rc.RequestJob(t.Context(), config, &common.SessionInfo{})
		require.True(t, healthy)
		require.NotNil(t, job)
		assert.EqualValues(t, 1223, job.ID)
		assert.EqualValues(t, 1, configured.calls.Load())
		assert.EqualValues(t, 1, discoveryCalls.Load(), "discovery is still consulted as the on/off switch")
		assert.Equal(t, []string{"Using job router at " + configuredURL}, routerURLLogs(hook),
			"the discovery refresh logs the address in use, not the advertised one")
	})

	t.Run("discovery still gates the router", func(t *testing.T) {
		configured := &mockRouterServer{t: t}
		configuredURL := startMockRouter(t, configured)
		var discoveryCalls atomic.Int32
		gitLabURL := newGitLabStub(t, "", true, &discoveryCalls)

		rc := newClient(t)
		config := newConfig(gitLabURL)
		config.JobRouterURL = configuredURL

		// Discovery says the router is disabled, so the configured address is not dialed.
		job, healthy := rc.RequestJob(t.Context(), config, &common.SessionInfo{})
		require.True(t, healthy)
		require.NotNil(t, job)
		assert.EqualValues(t, 1223, job.ID)
		assert.EqualValues(t, 0, configured.calls.Load())
		assert.EqualValues(t, 1, discoveryCalls.Load())
	})

	t.Run("a changed address applies on the next request", func(t *testing.T) {
		first := &mockRouterServer{t: t}
		second := &mockRouterServer{t: t}
		firstURL := startMockRouter(t, first)
		secondURL := startMockRouter(t, second)
		var discoveryCalls atomic.Int32
		gitLabURL := newGitLabStub(t, "grpc://127.0.0.1:1", false, &discoveryCalls)

		rc := newClient(t)
		config := newConfig(gitLabURL)
		config.JobRouterURL = firstURL
		_, healthy := rc.RequestJob(t.Context(), config, &common.SessionInfo{})
		require.True(t, healthy)
		assert.EqualValues(t, 1, first.calls.Load())

		// Config reload while the discovery cache is still warm.
		config.JobRouterURL = secondURL
		_, healthy = rc.RequestJob(t.Context(), config, &common.SessionInfo{})
		require.True(t, healthy)
		assert.EqualValues(t, 1, first.calls.Load())
		assert.EqualValues(t, 1, second.calls.Load())
		assert.EqualValues(t, 1, discoveryCalls.Load())
	})
}

// installTestBreaker replaces the client's breaker with one matching production
// (threshold, open timeout, failure grace) but driven by a controllable clock,
// so tests can advance time to cross the grace and cooldown windows.
func installTestBreaker(rc *Client, now *time.Time) {
	rc.breaker = circuitbreaker.New(
		routerBreakerFailureThreshold,
		routerBreakerOpenTimeout,
		circuitbreaker.WithFailureGrace(routerBreakerFailureGrace),
		circuitbreaker.WithClock(func() time.Time { return *now }),
	)
}

func TestRequestJob_SustainedRouterFailure_TripsAndFallsBack(t *testing.T) {
	rc, config, routerSrv, railsCalls := setupRouterWithRailsFallback(t)
	now := time.Now()
	installTestBreaker(rc, &now)
	routerSrv.failCode.Store(int32(codes.Unavailable))
	sessionInfo := &common.SessionInfo{}
	logger, hook := logrustest.NewNullLogger()
	config.Logger = logger

	// Failures within the grace window are transient: the runner stays healthy,
	// keeps polling the router, and does not fall back to Rails - even once the
	// failure count has passed the threshold.
	for range routerBreakerFailureThreshold + 1 {
		job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
		assert.Nil(t, job)
		assert.True(t, healthy)
	}
	assert.EqualValues(t, 0, railsCalls.Load(), "no fallback within the grace window")

	// Once the failures span the grace window, the next poll trips and falls back.
	now = now.Add(routerBreakerFailureGrace + time.Second)
	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
	assert.EqualValues(t, 1, railsCalls.Load())
	tripped := logEntries(hook, "Job router circuit breaker tripped, falling back to direct job requests")
	require.Len(t, tripped, 1)
	assertRouterErrorFields(t, tripped[0], codes.Unavailable, rc.disco.ServerURL)

	// While open, further polls go straight to Rails without contacting the router.
	callsWhileOpen := routerSrv.calls.Load()
	job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, callsWhileOpen, routerSrv.calls.Load(), "the router is not contacted while the breaker is open")
	assert.EqualValues(t, 2, railsCalls.Load())
}

func TestRequestJob_CircuitBreakerRecoversAfterCooldown(t *testing.T) {
	rc, config, routerSrv, railsCalls := setupRouterWithRailsFallback(t)
	now := time.Now()
	installTestBreaker(rc, &now)
	routerSrv.failCode.Store(int32(codes.Unavailable))
	sessionInfo := &common.SessionInfo{}

	// Trip the breaker: drive failures past the grace window.
	for range routerBreakerFailureThreshold {
		rc.RequestJob(t.Context(), config, sessionInfo)
	}
	now = now.Add(routerBreakerFailureGrace + time.Second)
	rc.RequestJob(t.Context(), config, sessionInfo)
	routerCallsAtTrip := routerSrv.calls.Load()

	// Open: the next poll serves from Rails and leaves the router alone.
	rc.RequestJob(t.Context(), config, sessionInfo)
	assert.EqualValues(t, routerCallsAtTrip, routerSrv.calls.Load())

	// the router recovers and the open timeout elapses, so the next poll probes the router.
	routerSrv.failCode.Store(int32(codes.OK))
	now = now.Add(routerBreakerOpenTimeout + time.Second)
	railsBefore := railsCalls.Load()

	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, 1223, job.ID)
	assert.EqualValues(t, routerCallsAtTrip+1, routerSrv.calls.Load(), "the half-open probe reaches the router")
	assert.EqualValues(t, railsBefore, railsCalls.Load(), "a successful probe is served by the router, not Rails")

	// The breaker is closed again, so subsequent polls route through the router.
	rc.RequestJob(t.Context(), config, sessionInfo)
	assert.EqualValues(t, routerCallsAtTrip+2, routerSrv.calls.Load())
}

func TestRequestJob_CircuitBreakerRecoversDespiteEmptyDiscovery(t *testing.T) {
	routerSrv := &mockRouterServer{t: t}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	r := grpc.NewServer()
	rpc.RegisterJobRouterServer(r, routerSrv)
	go func() { assert.NoError(t, r.Serve(l)) }()
	t.Cleanup(r.GracefulStop)

	discoveryJSON, err := json.Marshal(&common.RouterDiscovery{ServerURL: fmt.Sprintf("grpc://%s", l.Addr())})
	require.NoError(t, err)

	var routerAvailable atomic.Bool
	routerAvailable.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		if !routerAvailable.Load() {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := w.Write(discoveryJSON)
		assert.NoError(t, writeErr)
	})
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, writeErr := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	certDir := t.TempDir()
	rc := NewClient(network.NewGitLabClient(network.WithCertificateDirectory(certDir)), certDir, "runner-test")
	t.Cleanup(rc.Shutdown)
	now := time.Now()
	installTestBreaker(rc, &now)
	config := newConfig(server.URL)
	sessionInfo := &common.SessionInfo{}

	// Trip the breaker: drive failures past the grace window.
	routerSrv.failCode.Store(int32(codes.Unavailable))
	for range routerBreakerFailureThreshold {
		rc.RequestJob(t.Context(), config, sessionInfo)
	}
	now = now.Add(routerBreakerFailureGrace + time.Second)
	rc.RequestJob(t.Context(), config, sessionInfo)
	callsAfterTrip := routerSrv.calls.Load()

	// Cooldown elapses, but discovery now returns no router for the recovery poll.
	now = now.Add(routerBreakerOpenTimeout + time.Second)
	rc.invalidateRouterDiscovery()
	routerAvailable.Store(false)
	job, healthy := rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job) // served from Rails
	assert.EqualValues(t, callsAfterTrip, routerSrv.calls.Load(), "the router is not dialed when discovery is empty")

	// Router and discovery recover: the breaker must still be able to probe and
	// resume routing (it would be stuck half-open if the empty-discovery poll had
	// consumed the trial request).
	routerAvailable.Store(true)
	routerSrv.failCode.Store(int32(codes.OK))
	rc.invalidateRouterDiscovery()
	job, healthy = rc.RequestJob(t.Context(), config, sessionInfo)
	require.True(t, healthy)
	require.NotNil(t, job)
	assert.EqualValues(t, callsAfterTrip+1, routerSrv.calls.Load(), "breaker recovered and routed through the router")
}

func TestRequestJob_RequestErrorHealth(t *testing.T) {
	tests := map[codes.Code]struct {
		healthy bool
		retried bool // adaptive request concurrency signal; only a 429 is server push-back
	}{
		codes.FailedPrecondition: {healthy: true},                // 409/422 from Rails
		codes.ResourceExhausted:  {healthy: true, retried: true}, // 429
		codes.Unauthenticated:    {healthy: true},                // 401, healthy on the direct path too
		codes.Internal:           {healthy: true},
		codes.Unknown:            {healthy: true},
		codes.PermissionDenied:   {healthy: false}, // 403
	}

	for code, want := range tests {
		t.Run(code.String(), func(t *testing.T) {
			rc, config, routerSrv, railsCalls := setupRouterWithRailsFallback(t)
			routerSrv.failCode.Store(int32(code))

			ctx, retried := network.WithRetryTracker(t.Context())
			job, healthy := rc.RequestJob(ctx, config, &common.SessionInfo{})
			assert.Nil(t, job)
			assert.Equal(t, want.healthy, healthy)
			assert.Equal(t, want.retried, retried.Load())
			assert.EqualValues(t, 0, railsCalls.Load(), "request errors do not fall back to Rails")
		})
	}
}

// A rate limited job request is handled like a 429 on the direct path: one warning
// with the forwarded Retry-After, no job, runner healthy, no retry or fallback.
func TestRequestJob_RateLimited(t *testing.T) {
	rc, config, routerSrv, railsCalls := setupRouterWithRailsFallback(t)
	routerSrv.failCode.Store(int32(codes.ResourceExhausted))
	routerSrv.retryAfterToReturn = "60"

	logger, hook := logrustest.NewNullLogger()
	config.Logger = logger

	ctx, retried := network.WithRetryTracker(t.Context())
	job, healthy := rc.RequestJob(ctx, config, &common.SessionInfo{})

	assert.Nil(t, job)
	assert.True(t, healthy)
	assert.True(t, retried.Load(), "a 429 must feed adaptive request concurrency as on the direct path")
	assert.EqualValues(t, 1, routerSrv.calls.Load(), "a rate limited job request is not retried in place")
	assert.EqualValues(t, 0, railsCalls.Load(), "a rate limited job request does not fall back to Rails")

	var rateLimited []*logrus.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == "Checking for jobs... rate limited" {
			rateLimited = append(rateLimited, entry)
		}
	}
	require.Len(t, rateLimited, 1)
	entry := rateLimited[0]
	assert.Equal(t, logrus.WarnLevel, entry.Level)
	assert.Equal(t, codes.ResourceExhausted.String(), entry.Data[grpcCodeLogField])
	assert.Equal(t, "60", entry.Data["retry_after"])
	assert.Equal(t, responseRequestID, entry.Data[fields.CorrelationID])
	for _, other := range hook.AllEntries() {
		assert.NotEqual(t, "Error requesting a job", other.Message, "a 429 is not an error on the direct path either")
	}
}

// Every failed GetJob is logged with the gRPC code, the router it was sent to and
// the correlation ID, whichever branch handles it, so one log line is enough to
// find the matching GitLab Relay (KAS) entry and tell routers apart.
func TestRequestJob_ErrorLogFields(t *testing.T) {
	tests := map[codes.Code]struct {
		message string
		level   logrus.Level
	}{
		codes.Unavailable:       {message: "Error requesting a job", level: logrus.ErrorLevel},
		codes.PermissionDenied:  {message: "Error requesting a job", level: logrus.ErrorLevel},
		codes.Internal:          {message: "Error requesting a job", level: logrus.ErrorLevel},
		codes.ResourceExhausted: {message: "Checking for jobs... rate limited", level: logrus.WarnLevel},
		codes.Unimplemented:     {message: "Job router is disabled, falling back to direct job requests", level: logrus.InfoLevel},
	}

	for code, want := range tests {
		t.Run(code.String(), func(t *testing.T) {
			rc, config, routerSrv, _ := setupRouterWithRailsFallback(t)
			routerSrv.failCode.Store(int32(code))
			logger, hook := logrustest.NewNullLogger()
			config.Logger = logger
			// Unimplemented drops the cached discovery, so capture the URL up front.
			routerURL := rc.getRouterDiscovery(t.Context(), config).ServerURL

			rc.RequestJob(t.Context(), config, &common.SessionInfo{})

			entries := logEntries(hook, want.message)
			require.Len(t, entries, 1)
			assert.Equal(t, want.level, entries[0].Level)
			assertRouterErrorFields(t, entries[0], code, routerURL)
		})
	}
}

// A job payload that does not decode is logged with the same fields as a failed
// GetJob, so the response can be traced back to the router that sent it.
func TestRequestJob_UndecodableJobLogFields(t *testing.T) {
	rc, config, routerSrv, _ := setupRouterWithRailsFallback(t)
	routerSrv.badJob.Store(true)
	logger, hook := logrustest.NewNullLogger()
	config.Logger = logger

	job, healthy := rc.RequestJob(t.Context(), config, &common.SessionInfo{})
	assert.Nil(t, job)
	assert.False(t, healthy)

	entries := logEntries(hook, "json.Unmarshal()")
	require.Len(t, entries, 1)
	assert.Equal(t, logrus.ErrorLevel, entries[0].Level)
	assert.Equal(t, responseRequestID, entries[0].Data[fields.CorrelationID])
	assert.Equal(t, rc.disco.ServerURL, entries[0].Data[jobRouterURLLogField])
}

// logEntries returns the entries recorded by hook with the given message, in order.
func logEntries(hook *logrustest.Hook, message string) []*logrus.Entry {
	var entries []*logrus.Entry
	for _, e := range hook.AllEntries() {
		if e.Message == message {
			entries = append(entries, e)
		}
	}
	return entries
}

// assertRouterErrorFields checks the fields every failed GetJob log line carries.
func assertRouterErrorFields(t *testing.T, entry *logrus.Entry, code codes.Code, routerURL string) {
	t.Helper()
	assert.Equal(t, code.String(), entry.Data[grpcCodeLogField])
	assert.Equal(t, routerURL, entry.Data[jobRouterURLLogField])
	assert.Equal(t, responseRequestID, entry.Data[fields.CorrelationID])
}

func TestIsRouterFailure(t *testing.T) {
	failures := []codes.Code{
		codes.Unavailable, codes.DeadlineExceeded, codes.Canceled,
	}
	for _, c := range failures {
		assert.True(t, isRouterFailure(c), c.String())
	}
	// Server-side and request-level errors are not breaker failures.
	ignored := []codes.Code{
		codes.OK, codes.Unimplemented, codes.Internal, codes.Unknown,
		codes.ResourceExhausted, codes.InvalidArgument, codes.NotFound,
		codes.PermissionDenied,
	}
	for _, c := range ignored {
		assert.False(t, isRouterFailure(c), c.String())
	}
}

// setupRouterWithRailsFallback starts a gRPC router server and a Rails server
// that serves both discovery and direct job requests, so tests can exercise the
// fallback path. The returned counter tracks direct Rails job requests.
func setupRouterWithRailsFallback(t *testing.T) (*Client, common.RunnerConfig, *mockRouterServer, *atomic.Int32) {
	routerSrv := &mockRouterServer{t: t}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	r := grpc.NewServer()
	rpc.RegisterJobRouterServer(r, routerSrv)
	go func() { assert.NoError(t, r.Serve(l)) }()
	t.Cleanup(r.GracefulStop)

	discoveryJSON, err := json.Marshal(&common.RouterDiscovery{
		ServerURL: fmt.Sprintf("grpc://%s", l.Addr()),
	})
	require.NoError(t, err)

	var railsCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := w.Write(discoveryJSON)
		assert.NoError(t, writeErr)
	})
	mux.HandleFunc("POST /api/v4/jobs/request", func(w http.ResponseWriter, req *http.Request) {
		railsCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, writeErr := w.Write([]byte(fakeJobResponse))
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	certDir := t.TempDir()
	rc := NewClient(
		network.NewGitLabClient(network.WithCertificateDirectory(certDir)),
		certDir,
		"runner-test",
	)
	t.Cleanup(rc.Shutdown)
	return rc, newConfig(server.URL), routerSrv, &railsCalls
}

func setupWithRouter(t *testing.T, withTLS bool) (*Client, string) {
	certDir := ""
	var l net.Listener
	var err error
	routerProtocol := "grpc"
	var serverOpts []grpc.ServerOption
	if withTLS {
		certDir = t.TempDir()
		routerProtocol = "grpcs"
		gen := certificate.X509Generator{}

		caCertPEM, _, certTyped, caPrivateKey, err := gen.GenerateCA()
		require.NoError(t, err)

		cert, _, err := gen.GenerateWithCA("127.0.0.1", certTyped, caPrivateKey)
		require.NoError(t, err)

		err = os.WriteFile(filepath.Join(certDir, "127.0.0.1.crt"), caCertPEM, 0600)
		require.NoError(t, err)

		serverOpts = append(serverOpts, grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	}
	l, err = net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })

	r := grpc.NewServer(serverOpts...)
	rpc.RegisterJobRouterServer(r, &mockRouterServer{t: t})
	go func() {
		assert.NoError(t, r.Serve(l))
	}()
	t.Cleanup(r.GracefulStop)

	discoveryJSON, err := json.Marshal(&common.RouterDiscovery{
		ServerURL: fmt.Sprintf("%s://%s", routerProtocol, l.Addr()),
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/runners/router/discovery", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := w.Write(discoveryJSON)
		assert.NoError(t, writeErr)
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { // matches everything else
		assert.Failf(t, "unexpected call", "%s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	rc := NewClient(
		network.NewGitLabClient(
			network.WithCertificateDirectory(certDir),
		),
		certDir,
		"runner-test",
	)
	t.Cleanup(rc.Shutdown)
	return rc, server.URL
}

func newConfig(serverURL string) common.RunnerConfig {
	return common.RunnerConfig{
		RunnerCredentials: common.RunnerCredentials{
			URL:             serverURL,
			ID:              42,
			Token:           "glrt-123123123",
			TokenObtainedAt: time.Now(),
			TokenExpiresAt:  time.Now().Add(time.Hour),
			TLSCAFile:       "",
			TLSCertFile:     "",
			TLSKeyFile:      "",
			Logger:          logrus.New(),
		},
		RunnerSettings: common.RunnerSettings{
			FeatureFlags: map[string]bool{
				featureflags.UseJobRouter: true,
			},
		},
		SystemID: "s_c2d22f638c25",
	}
}

type mockRouterServer struct {
	rpc.UnsafeJobRouterServer
	t        *testing.T
	disabled bool         // when true, reports the Job Router as disabled, mirroring the router when the job_router flag is off
	failCode atomic.Int32 // when non-zero, every GetJob fails with this gRPC code, simulating a router outage
	noJob    atomic.Bool  // when true, every GetJob succeeds with an empty payload, simulating a long-poll with no job
	badJob   atomic.Bool  // when true, every GetJob succeeds with a payload that is not a job
	calls    atomic.Int32

	lastUpdateToReturn string // when set, returned to the runner as the x-gitlab-last-update response metadata
	retryAfterToReturn string // when set with failCode ResourceExhausted, returned as the retry-after response metadata

	mu        sync.Mutex
	gotBodies [][]byte // request bodies received, in order, for assertions
}

func (s *mockRouterServer) GetJob(ctx context.Context, req *rpc.GetJobRequest) (*rpc.GetJobResponse, error) {
	s.calls.Add(1)

	if s.disabled {
		return nil, status.Error(codes.Unimplemented, "Job Router is not available. Please contact your administrator.")
	}

	if code := codes.Code(s.failCode.Load()); code != codes.OK {
		// As GitLab Relay does: the response metadata is set before the error is returned.
		md := metadata.Pairs(requestIDMetadataKey, responseRequestID)
		if code == codes.ResourceExhausted && s.retryAfterToReturn != "" {
			md.Append(retryAfterMetadataKey, s.retryAfterToReturn)
		}
		assert.NoError(s.t, grpc.SetHeader(ctx, md))
		return nil, status.Error(code, "simulated router failure")
	}

	s.mu.Lock()
	s.gotBodies = append(s.gotBodies, append([]byte(nil), req.JobRequest...))
	s.mu.Unlock()

	assert.NotEmpty(s.t, metadata.ValueFromIncomingContext(ctx, requestIDMetadataKey))
	md := metadata.Pairs(requestIDMetadataKey, responseRequestID)
	if s.lastUpdateToReturn != "" {
		md.Append(lastUpdateMetadataKey, s.lastUpdateToReturn)
	}
	assert.NoError(s.t, grpc.SetHeader(ctx, md))
	if s.noJob.Load() {
		return &rpc.GetJobResponse{}, nil
	}
	if s.badJob.Load() {
		return &rpc.GetJobResponse{JobResponse: []byte("not json")}, nil
	}
	return &rpc.GetJobResponse{
		JobResponse: []byte(fakeJobResponse),
	}, nil
}

func TestParseJobResponse_JobScopedRunnerToken(t *testing.T) {
	tests := map[string]struct {
		jobResponse   string
		expectedToken string
	}{
		"token issued": {
			jobResponse:   `{"id":1223,"job_scoped_runner_token":"gljsrt-test"}`,
			expectedToken: "gljsrt-test",
		},
		"token absent": {
			jobResponse: fakeJobResponse,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			job, healthy := parseJobResponse(
				&rpc.GetJobResponse{JobResponse: []byte(tc.jobResponse)},
				metadata.MD{},
				&common.RouterDiscovery{},
				responseRequestID,
				common.RunnerConfig{},
			)

			require.True(t, healthy)
			require.NotNil(t, job)
			assert.EqualValues(t, 1223, job.ID)
			assert.Equal(t, tc.expectedToken, job.JobScopedRunnerToken)
		})
	}
}

// run and run-single wait for the final job updates through the router
// client, so it must forward the wait to the client that sends them.
func TestClient_WaitForFinalUpdatesForwardsToDelegate(t *testing.T) {
	delegate := NewMockDelegate(t)
	delegate.EXPECT().WaitForFinalUpdates().Once()

	certDir := t.TempDir()
	rc := NewClient(delegate, certDir, "runner-test")
	t.Cleanup(rc.Shutdown)

	rc.WaitForFinalUpdates()
}
