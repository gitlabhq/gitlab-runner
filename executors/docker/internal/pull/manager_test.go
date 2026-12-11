//go:build !integration

package pull

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/moby/moby/api/types/image"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/buildlogger"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
)

func TestNewDefaultManager(t *testing.T) {
	m := NewManager(t.Context(), newLoggerMock(t), ManagerConfig{}, docker.NewMockClient(t), nil)
	assert.IsType(t, &manager{}, m)
}

func TestNewManagerWithContextProvider(t *testing.T) {
	c := docker.NewMockClient(t)

	ctx1, cancel1 := context.WithCancel(t.Context())
	cancel1() // already canceled

	currentCtx := ctx1
	cfg := ManagerConfig{
		DockerConfig: &common.DockerConfig{
			PullPolicy: []string{common.PullPolicyIfNotPresent},
		},
	}
	mgr := NewManager(ctx1, newLoggerMock(t), cfg, c, nil,
		WithContextProvider(func() context.Context { return currentCtx }),
	)

	c.On("ImageInspectWithRaw", ctx1, "test:image", mock.Anything).
		Return(image.InspectResponse{}, []byte{}, ctx1.Err()).
		Once()
	c.On("ImagePullBlocking", ctx1, "test:image", mock.Anything).
		Return(ctx1.Err()).
		Once()

	// With ctx1 canceled, GetDockerImage should fail with JobCanceled
	_, err := mgr.GetDockerImage("test:image", spec.ImageDockerOptions{}, []common.DockerPullPolicy{common.PullPolicyIfNotPresent})
	var buildErr *common.BuildError
	require.ErrorAs(t, err, &buildErr)
	assert.Equal(t, common.JobCanceled, buildErr.FailureReason)

	// Now update currentCtx to a fresh active context
	ctx2 := t.Context()
	currentCtx = ctx2

	c.On("ImageInspectWithRaw", ctx2, "test:image", mock.Anything).
		Return(image.InspectResponse{ID: "image-id-123"}, []byte{}, nil).
		Once()

	resp, err := mgr.GetDockerImage("test:image", spec.ImageDockerOptions{}, []common.DockerPullPolicy{common.PullPolicyIfNotPresent})
	require.NoError(t, err)
	assert.Equal(t, "image-id-123", resp.ID)
}

// TestNewManagerWithPullRetryConfigOption proves WithPullRetryConfig is
// actually wired into the retry loop NewManager builds, rather than only
// setting fields nothing reads: with the default 3-attempt budget this pull
// would exhaust its retries and fail, but overriding it to 5 attempts lets
// it succeed on the 5th. Unlike the other tests in this file, which reach
// into the unexported manager type directly, this one only uses the
// exported constructor and options.
func TestNewManagerWithPullRetryConfigOption(t *testing.T) {
	c := docker.NewMockClient(t)
	ctx := t.Context()

	mgr := NewManager(ctx, newLoggerMock(t), ManagerConfig{}, c, nil,
		WithPullRetryConfig(5, time.Millisecond, time.Millisecond))
	m, ok := mgr.(*manager)
	require.True(t, ok)

	// 4 failures then a success needs 5 attempts, which exceeds the
	// production default of 3 -- so this only passes if WithPullRetryConfig
	// actually reached the retry loop rather than being ignored.
	transientErr := errors.New(
		`Get "https://gitlab.com/jwt/auth": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
	)
	c.On("ImagePullBlocking", m.context, "flaky:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(transientErr).
		Times(4)
	c.On("ImagePullBlocking", m.context, "flaky:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()
	c.On("ImageInspectWithRaw", m.context, "flaky", mock.Anything).
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	img, err := m.pullDockerImage("flaky", spec.ImageDockerOptions{}, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, img)
	assert.Equal(t, "image-id", img.ID)
}

// TestNormalizeContainerOS guards against platforms.Parse resolving a bare
// architecture specifier (e.g. "arm64") to the runner host's own OS.
// Deliberately tested in isolation from runtime.GOOS/ParsePlatform, so it
// fails deterministically on any machine regardless of which OS actually
// runs it -- unlike testing via ParsePlatform("arm64") directly, whose
// result depends on the host OS the test happens to run on.
func TestNormalizeContainerOS(t *testing.T) {
	tests := map[string]string{
		"linux":   "linux",
		"windows": "windows",
		"darwin":  "linux",
		"freebsd": "linux",
		"":        "linux",
	}

	for os, expected := range tests {
		t.Run(os, func(t *testing.T) {
			assert.Equal(t, expected, normalizeContainerOS(os))
		})
	}
}

func TestParsePlatformNeverReturnsDarwin(t *testing.T) {
	// platforms.Parse fills in a bare architecture string's missing OS from
	// the host's own runtime.GOOS, so this legitimately resolves to "linux"
	// on a Linux CI host and "windows" on a Windows one -- both are valid
	// container OSes and normalizeContainerOS leaves them alone. What must
	// never happen, on any host, is falling through to something like
	// "darwin" that isn't a real container OS at all.
	platform, err := ParsePlatform("arm64", newLoggerMock(t))
	require.NoError(t, err)
	require.NotNil(t, platform)
	assert.Contains(t, []string{"linux", "windows"}, platform.OS)
}

func TestParsePlatformWarnsWhenNormalized(t *testing.T) {
	// "darwin/arm64" is fully-qualified, so normalization here is
	// deterministic regardless of the host OS running the test.
	logger := newMockPullLogger(t)
	logger.On("Warningln", mock.AnythingOfType("string")).Once()

	platform, err := ParsePlatform("darwin/arm64", logger)
	require.NoError(t, err)
	require.NotNil(t, platform)
	assert.Equal(t, "linux", platform.OS)
}

func TestParsePlatformNormalizesWithNilLogger(t *testing.T) {
	platform, err := ParsePlatform("darwin/arm64", nil)
	require.NoError(t, err)
	require.NotNil(t, platform)
	assert.Equal(t, "linux", platform.OS)
}

func TestParsePlatformDoesNotWarnWhenNotNormalized(t *testing.T) {
	logger := newMockPullLogger(t)

	platform, err := ParsePlatform("linux/amd64", logger)
	require.NoError(t, err)
	require.NotNil(t, platform)
	assert.Equal(t, "linux", platform.OS)
}

// The docker executor relies on an empty variant meaning "none requested" to
// accept the image's own variant (e.g. arm/v6 for "linux/arm"), so the
// default arm variant (v7) must not be filled in here.
func TestParsePlatformLeavesDefaultArmVariantEmpty(t *testing.T) {
	platform, err := ParsePlatform("linux/arm", newMockPullLogger(t))
	require.NoError(t, err)
	require.NotNil(t, platform)
	assert.Equal(t, "arm", platform.Architecture)
	assert.Empty(t, platform.Variant)
}

func TestPlatformMatchesImage(t *testing.T) {
	tests := map[string]struct {
		requested string
		image     image.InspectResponse
		expected  bool
	}{
		"no requested platform matches any image": {
			requested: "",
			image:     image.InspectResponse{Os: "linux", Architecture: "amd64"},
			expected:  true,
		},
		"arm64 without variant matches any image variant": {
			requested: "linux/arm64",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm64", Variant: "v8"},
			expected:  true,
		},
		"arm64/v8 matches an image that records no variant": {
			requested: "linux/arm64/v8",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm64"},
			expected:  true,
		},
		"arm64/v8 matches an image with variant v8": {
			requested: "linux/arm64/v8",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm64", Variant: "v8"},
			expected:  true,
		},
		"arm/v7 does not match an arm/v6 image": {
			requested: "linux/arm/v7",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm", Variant: "v6"},
			expected:  false,
		},
		"arm/v6 matches an arm/v6 image": {
			requested: "linux/arm/v6",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm", Variant: "v6"},
			expected:  true,
		},
		"amd64/v2 does not match an image that records no variant": {
			requested: "linux/amd64/v2",
			image:     image.InspectResponse{Os: "linux", Architecture: "amd64"},
			expected:  false,
		},
		"amd64/v1 matches an image that records no variant": {
			requested: "linux/amd64/v1",
			image:     image.InspectResponse{Os: "linux", Architecture: "amd64"},
			expected:  true,
		},
		"arm/v7 matches an image that records no variant": {
			requested: "linux/arm/v7",
			image:     image.InspectResponse{Os: "linux", Architecture: "arm"},
			expected:  true,
		},
		"OS mismatch": {
			requested: "windows/amd64",
			image:     image.InspectResponse{Os: "linux", Architecture: "amd64"},
			expected:  false,
		},
		"architecture mismatch": {
			requested: "linux/arm64",
			image:     image.InspectResponse{Os: "linux", Architecture: "amd64"},
			expected:  false,
		},
		"empty top-level architecture falls back to the descriptor platform": {
			requested: "linux/arm64/v8",
			image: image.InspectResponse{
				Os: "linux",
				Descriptor: &ocispec.Descriptor{
					Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"},
				},
			},
			expected: true,
		},
		"empty top-level variant falls back to the descriptor variant": {
			requested: "linux/arm/v7",
			image: image.InspectResponse{
				Os:           "linux",
				Architecture: "arm",
				Descriptor: &ocispec.Descriptor{
					Platform: &ocispec.Platform{OS: "linux", Architecture: "arm", Variant: "v6"},
				},
			},
			expected: false,
		},
		"top-level variant wins over the descriptor variant": {
			requested: "linux/arm/v7",
			image: image.InspectResponse{
				Os:           "linux",
				Architecture: "arm",
				Variant:      "v7",
				Descriptor: &ocispec.Descriptor{
					Platform: &ocispec.Platform{OS: "linux", Architecture: "arm", Variant: "v6"},
				},
			},
			expected: true,
		},
		"descriptor platform with another architecture does not match": {
			requested: "linux/arm64",
			image: image.InspectResponse{
				Os: "linux",
				Descriptor: &ocispec.Descriptor{
					Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"},
				},
			},
			expected: false,
		},
		"Windows OS version ignores the revision": {
			requested: "windows(10.0.17763)/amd64",
			image:     image.InspectResponse{Os: "windows", Architecture: "amd64", OsVersion: "10.0.17763.7314"},
			expected:  true,
		},
		"Windows OS version with another build does not match": {
			requested: "windows(10.0.17763)/amd64",
			image:     image.InspectResponse{Os: "windows", Architecture: "amd64", OsVersion: "10.0.20348.1"},
			expected:  false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			platform, err := ParsePlatform(tc.requested, newMockPullLogger(t))
			require.NoError(t, err)

			assert.Equal(t, tc.expected, PlatformMatchesImage(platform, &tc.image))
		})
	}
}

func TestDockerForNamedImage(t *testing.T) {
	c := docker.NewMockClient(t)
	validSHA := "real@sha256:b5bb9d8014a0f9b1d61e21e796d78dccdf1352f23cd32812f4850b878ae4944c"

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}

	m := newDefaultTestManager(t, c, dockerConfig)

	c.On("ImagePullBlocking", m.context, "test:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, "tagged:tag", mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, validSHA, mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Once()

	image, err := m.pullDockerImage("test", dockerOptions, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, image)

	image, err = m.pullDockerImage("tagged:tag", dockerOptions, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, image)

	image, err = m.pullDockerImage(validSHA, dockerOptions, nil, nil)
	assert.Error(t, err)
	assert.Nil(t, image)
}

func TestDockerForImagePullFailures(t *testing.T) {
	c := docker.NewMockClient(t)
	errTest := errors.New("this is a test")

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	tests := map[string]struct {
		imageName string
		initMock  func(c *docker.MockClient, imageName string)
		assert    func(t *testing.T, m *manager, imageName string)
	}{
		"ImagePullBlocking unwrapped system failure": {
			imageName: "unwrapped-system:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(errTest).
					Once()
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.ImagePullFailure)
			},
		},
		"ImagePullBlocking wrapped system failure": {
			imageName: "wrapped-system:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(fmt.Errorf("wrapped error: %w", errTest)).
					Once()
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.ImagePullFailure)
			},
		},
		"ImagePullBlocking two level wrapped system failure": {
			imageName: "two-level-wrapped-system:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(fmt.Errorf("wrapped error: %w", fmt.Errorf("wrapped error: %w", errTest))).
					Once()
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.ImagePullFailure)
			},
		},
		"ImagePullBlocking wrapped transient failure is retried then fails": {
			imageName: "wrapped-request-timeout:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(fmt.Errorf(
						"wrapped error: %w", errors.New("request canceled while waiting for connection"))).
					Times(defaultPullMaxAttempts)
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.RunnerExternalDependencyFailure)
			},
		},
		"ImagePullBlocking two level wrapped transient failure is retried then fails": {
			imageName: "lwo-level-wrapped-request-timeout:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(fmt.Errorf(
						"wrapped error: %w", fmt.Errorf(
							"wrapped error: %w", errors.New("request canceled while waiting for connection")))).
					Times(defaultPullMaxAttempts)
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.RunnerExternalDependencyFailure)
			},
		},
		"ImagePullBlocking unwrapped script failure": {
			imageName: "unwrapped-script:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(errTest).
					Once()
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.ImagePullFailure)
			},
		},
		"ImagePullBlocking wrapped script failure": {
			imageName: "wrapped-script:failure",
			initMock: func(c *docker.MockClient, imageName string) {
				c.On("ImagePullBlocking", m.context, imageName, mock.AnythingOfType("client.ImagePullOptions")).
					Return(fmt.Errorf("wrapped error: %w", errTest)).
					Once()
			},
			assert: func(t *testing.T, m *manager, imageName string) {
				var buildError *common.BuildError
				image, err := m.pullDockerImage(imageName, dockerOptions, nil, nil)
				assert.Nil(t, image)
				assert.Error(t, err)
				require.ErrorAs(t, err, &buildError)
				assert.Equal(t, buildError.FailureReason, common.ImagePullFailure)
			},
		},
	}

	for tn, tc := range tests {
		t.Run(tn, func(t *testing.T) {
			tc.initMock(c, tc.imageName)
			tc.assert(t, m, tc.imageName)
		})
	}
}

func TestDockerPullRetriesTransientFailureThenSucceeds(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	// First pull fails with a transient registry/auth timeout, second succeeds.
	c.On("ImagePullBlocking", m.context, "flaky:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(errors.New(
			`Get "https://gitlab.com/jwt/auth": context deadline exceeded ` +
				`(Client.Timeout exceeded while awaiting headers)`,
		)).
		Once()
	c.On("ImagePullBlocking", m.context, "flaky:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()
	c.On("ImageInspectWithRaw", m.context, "flaky").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	img, err := m.pullDockerImage("flaky", dockerOptions, nil, nil)
	assert.NoError(t, err)
	require.NotNil(t, img)
	assert.Equal(t, "image-id", img.ID)
}

func TestDockerPullDoesNotRetryNonTransientFailure(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	// Auth-denied is not transient and must not be retried (single call only).
	c.On("ImagePullBlocking", m.context, "denied:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(errors.New("pull access denied, repository does not exist or may require authorization")).
		Once()

	var buildError *common.BuildError
	img, err := m.pullDockerImage("denied", dockerOptions, nil, nil)
	assert.Nil(t, img)
	require.ErrorAs(t, err, &buildError)
	assert.Equal(t, common.ConfigurationError, buildError.FailureReason)
}

func TestDockerPullStopsRetryingWhenContextCancelled(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	ctx, cancel := context.WithCancel(m.context)
	m.context = ctx

	// A transient failure would normally be retried. Cancelling the build
	// context during the first attempt must stop the loop. The Once() is the
	// assertion: a second pull means cancellation was ignored.
	c.On("ImagePullBlocking", m.context, "flaky:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Run(func(mock.Arguments) { cancel() }).
		Return(errors.New(
			`Get "https://gitlab.com/jwt/auth": context deadline exceeded ` +
				`(Client.Timeout exceeded while awaiting headers)`,
		)).
		Once()

	img, err := m.pullDockerImage("flaky", dockerOptions, nil, nil)
	assert.Nil(t, img)

	// Cancellation during a pull attempt is classified as JobCanceled (not an
	// image-pull failure) and a JobCanceled reason is never retried, so the
	// loop stops after the single attempt asserted by Once() above.
	var buildError *common.BuildError
	require.ErrorAs(t, err, &buildError)
	assert.Equal(t, common.JobCanceled, buildError.FailureReason)
}

func TestDockerForExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	c.On("ImagePullBlocking", m.context, "existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	image, err := m.pullDockerImage("existing", dockerOptions, nil, nil)
	assert.NoError(t, err)
	assert.NotNil(t, image)
}

func TestDockerInspectAfterPullFailure(t *testing.T) {
	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}

	tests := map[string]struct {
		inspectErr            error
		expectedFailureReason spec.JobFailureReason
	}{
		"network-shaped error maps to RunnerExternalDependencyFailure": {
			inspectErr:            errors.New("dial tcp: lookup registry: no such host"),
			expectedFailureReason: common.RunnerExternalDependencyFailure,
		},
		"default error maps to ImagePullFailure": {
			inspectErr:            errors.New("daemon unavailable"),
			expectedFailureReason: common.ImagePullFailure,
		},
	}

	for tn, tc := range tests {
		t.Run(tn, func(t *testing.T) {
			c := docker.NewMockClient(t)
			m := newDefaultTestManager(t, c, dockerConfig)

			c.On("ImagePullBlocking", m.context, "post-pull-inspect:latest", mock.AnythingOfType("client.ImagePullOptions")).
				Return(nil).
				Once()
			c.On("ImageInspectWithRaw", m.context, "post-pull-inspect").
				Return(image.InspectResponse{}, nil, tc.inspectErr).
				Once()

			img, err := m.pullDockerImage("post-pull-inspect", dockerOptions, nil, nil)
			assert.Nil(t, img)
			assert.Error(t, err)

			var buildError *common.BuildError
			require.ErrorAs(t, err, &buildError)
			assert.Equal(t, tc.expectedFailureReason, buildError.FailureReason)
		})
	}
}

func TestDockerPullContextCancellation(t *testing.T) {
	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}

	tests := map[string]struct {
		setupContext          func(t *testing.T) context.Context
		expectedFailureReason spec.JobFailureReason
	}{
		"canceled context produces JobCanceled": {
			setupContext: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			expectedFailureReason: common.JobCanceled,
		},
		"deadline-exceeded context produces JobExecutionTimeout": {
			setupContext: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
				t.Cleanup(cancel)
				return ctx
			},
			expectedFailureReason: common.JobExecutionTimeout,
		},
		"WithDeadlineCause + non-DeadlineExceeded custom cause still maps to JobExecutionTimeout": {
			setupContext: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadlineCause(
					t.Context(),
					time.Unix(0, 0),
					errors.New("custom timeout cause that does not wrap context.DeadlineExceeded"),
				)
				t.Cleanup(cancel)
				return ctx
			},
			expectedFailureReason: common.JobExecutionTimeout,
		},
	}

	for tn, tc := range tests {
		t.Run("pull fails: "+tn, func(t *testing.T) {
			c := docker.NewMockClient(t)
			m := newDefaultTestManager(t, c, dockerConfig)
			m.context = tc.setupContext(t)

			c.On("ImagePullBlocking", m.context, "canceled-pull:latest", mock.AnythingOfType("client.ImagePullOptions")).
				Return(context.Canceled).
				Once()

			img, err := m.pullDockerImage("canceled-pull", dockerOptions, nil, nil)
			assert.Nil(t, img)
			assert.Error(t, err)

			var buildError *common.BuildError
			require.ErrorAs(t, err, &buildError)
			assert.Equal(t, tc.expectedFailureReason, buildError.FailureReason)
		})

		t.Run("inspect fails: "+tn, func(t *testing.T) {
			c := docker.NewMockClient(t)
			m := newDefaultTestManager(t, c, dockerConfig)
			m.context = tc.setupContext(t)

			c.On("ImagePullBlocking", m.context, "canceled-inspect:latest", mock.AnythingOfType("client.ImagePullOptions")).
				Return(nil).
				Once()
			c.On("ImageInspectWithRaw", m.context, "canceled-inspect").
				Return(image.InspectResponse{}, nil, context.Canceled).
				Once()

			img, err := m.pullDockerImage("canceled-inspect", dockerOptions, nil, nil)
			assert.Nil(t, img)
			assert.Error(t, err)

			var buildError *common.BuildError
			require.ErrorAs(t, err, &buildError)
			assert.Equal(t, tc.expectedFailureReason, buildError.FailureReason)
		})
	}
}

func TestDockerGetImageById(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}

	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	c.On("ImageInspectWithRaw", m.context, "ID").
		Return(image.InspectResponse{ID: "ID"}, nil, nil).
		Once()

	image, err := m.GetDockerImage("ID", dockerOptions, nil)
	assert.NoError(t, err)
	assert.NotNil(t, image)
	assert.Equal(t, "ID", image.ID)
}

func TestDockerUnknownPolicyMode(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{"unknown"}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	_, err := m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.Error(t, err)
}

func TestDockerPolicyModeNever(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyNever}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "existing"}, nil, nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.Equal(t, "existing", image.ID)

	_, err = m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.Error(t, err)
}

func TestDockerPolicyModeIfNotPresentForExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.NotNil(t, image)
}

func TestDockerPolicyModeIfNotPresentForNotExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	pullImageHookCalled := false
	m.onPullImageHookFunc = func() { pullImageHookCalled = true }

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, "not-existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	img, err := m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.NotNil(t, img)
	assert.True(t, pullImageHookCalled)

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	// It shouldn't execute the pull for second time
	img, err = m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.NotNil(t, img)
}

func TestDockerPolicyModeAlwaysForExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	pullImageHookCalled := false
	m.onPullImageHookFunc = func() { pullImageHookCalled = true }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", m.context, "existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.NotNil(t, image)
	assert.True(t, pullImageHookCalled)
}

func TestDockerPolicyModeAlwaysForLocalOnlyImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	pullImageHookCalled := false
	m.onPullImageHookFunc = func() { pullImageHookCalled = true }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", m.context, "existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(fmt.Errorf("not found")).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.Error(t, err)
	assert.Nil(t, image)
	assert.True(t, pullImageHookCalled)
}

func TestDockerGetExistingDockerImageIfPullFails(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	c.On("ImageInspectWithRaw", m.context, "to-pull").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", m.context, "to-pull:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Once()

	img, err := m.GetDockerImage("to-pull", dockerOptions, nil)
	assert.Error(t, err)
	assert.Nil(t, img, "Forces to authorize pulling")

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, "not-existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Once()

	img, err = m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.Error(t, err)
	assert.Nil(t, img, "No existing image")
}

func TestCombinedDockerPolicyModesAlwaysAndIfNotPresentForExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	logger, _ := logrustest.NewNullLogger()
	output := bytes.NewBufferString("")
	buildLogger := buildlogger.New(&common.Trace{Writer: output}, logger.WithField("test", t.Name()), buildlogger.Options{})

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways, common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.logger = &buildLogger

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", m.context, "existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(errors.New("received unexpected HTTP status: 502 Bad Gateway")).
		Once()

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "local-image-id"}, nil, nil).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.Contains(t, output.String(), `WARNING: Failed to pull image with policy "always": `+
		`received unexpected HTTP status: 502 Bad Gateway`)
	assert.Contains(t, output.String(), `Attempt #2: Trying "if-not-present" pull policy`)
	assert.Contains(t, output.String(), `Using locally found image version due to "if-not-present" pull policy`)
	require.NotNil(t, image)
	assert.Equal(t, "local-image-id", image.ID)
}

func TestGetDockerImageWarnsAboutNormalizedPlatformOnce(t *testing.T) {
	c := docker.NewMockClient(t)

	logger, _ := logrustest.NewNullLogger()
	output := bytes.NewBufferString("")
	buildLogger := buildlogger.New(&common.Trace{Writer: output}, logger.WithField("test", t.Name()), buildlogger.Options{})

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways, common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{Platform: "darwin/arm64"}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.logger = &buildLogger

	localImage := image.InspectResponse{ID: "local-image-id", Os: "linux", Architecture: "arm64"}
	c.On("ImageInspectWithRaw", m.context, "existing", mock.Anything).
		Return(localImage, nil, nil).
		Twice()
	c.On("ImagePullBlocking", m.context, "existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(errors.New("pull access denied, repository does not exist or may require authorization")).
		Once()

	img, err := m.GetDockerImage("existing", dockerOptions, nil)
	require.NoError(t, err)
	require.NotNil(t, img)
	assert.Contains(t, output.String(), `Attempt #2: Trying "if-not-present" pull policy`)
	assert.Equal(t, 1, strings.Count(output.String(), "is not a valid container OS"))
}

func TestGetDockerImageFailsOnUnparsablePlatformWithoutInspecting(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways, common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{Platform: "linux/amd64/v8/extra"}
	m := newDefaultTestManager(t, c, dockerConfig)

	var buildError *common.BuildError
	img, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.Nil(t, img)
	require.ErrorAs(t, err, &buildError)
	assert.Equal(t, common.ConfigurationError, buildError.FailureReason)
}

func TestCombinedDockerPolicyModeAlwaysAndIfNotPresentForNonExistingImage(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways, common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, "not-existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(os.ErrNotExist).
		Twice()

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	image, err := m.GetDockerImage("not-existing", dockerOptions, nil)
	assert.Error(t, err)
	assert.Nil(t, image, "No existing image")
}

func TestPullPolicyWhenAlwaysIsSet(t *testing.T) {
	remoteImage := "registry.domain.tld:5005/image/name:version"
	gitlabImage := "registry.gitlab.tld:1234/image/name:version"

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyAlways}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, nil, dockerConfig)

	testGetDockerImage(t, m, remoteImage, dockerOptions, addPullsRemoteImageExpectations)
	testDeniesDockerImage(t, m, remoteImage, dockerOptions, addDeniesPullExpectations)

	testGetDockerImage(t, m, gitlabImage, dockerOptions, addPullsRemoteImageExpectations)
	testDeniesDockerImage(t, m, gitlabImage, dockerOptions, addDeniesPullExpectations)
}

func TestPullPolicyWhenIfNotPresentIsSet(t *testing.T) {
	remoteImage := "registry.domain.tld:5005/image/name:version"
	gitlabImage := "registry.gitlab.tld:1234/image/name:version"

	dockerConfig := &common.DockerConfig{PullPolicy: []string{common.PullPolicyIfNotPresent}}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, nil, dockerConfig)

	testGetDockerImage(t, m, remoteImage, dockerOptions, addFindsLocalImageExpectations)
	testGetDockerImage(t, m, gitlabImage, dockerOptions, addFindsLocalImageExpectations)
}

func TestPullPolicyPassedAsIfNotPresentForExistingAndConfigAlways(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{common.PullPolicyAlways},
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyAlways, common.PullPolicyIfNotPresent},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	imagePullPolicies := []common.DockerPullPolicy{common.PullPolicyIfNotPresent}
	image, err := m.GetDockerImage("existing", dockerOptions, imagePullPolicies)
	assert.NoError(t, err)
	assert.NotNil(t, image)
}

func TestPullPolicyPassedAsIfNotPresentForNonExistingAndConfigAlways(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{common.PullPolicyAlways},
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyAlways, common.PullPolicyIfNotPresent},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)

	pullImageHookCalled := false
	m.onPullImageHookFunc = func() { pullImageHookCalled = true }

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{}, nil, os.ErrNotExist).
		Once()

	c.On("ImagePullBlocking", m.context, "not-existing:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "not-existing").
		Return(image.InspectResponse{ID: "image-id"}, nil, nil).
		Once()

	imagePullPolicies := []common.DockerPullPolicy{common.PullPolicyIfNotPresent}
	image, err := m.GetDockerImage("not-existing", dockerOptions, imagePullPolicies)
	assert.NoError(t, err)
	assert.NotNil(t, image)
	assert.True(t, pullImageHookCalled, "image should have been pulled")
}

func TestPullPolicyPassedAsIfNotPresentButNotAllowedDefault(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	imagePullPolicies := []common.DockerPullPolicy{common.PullPolicyIfNotPresent}
	_, err := m.GetDockerImage("existing", dockerOptions, imagePullPolicies)
	assert.Contains(
		t,
		err.Error(),
		`invalid pull policy for image "existing"`,
	)
	assert.Regexp(t, regexp.MustCompile(`if-not-present.* GitLab pipeline config .*always`), err.Error())
}

func TestPullPolicyPassedAsIfNotPresentButNotAllowed(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyNever},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	imagePullPolicies := []common.DockerPullPolicy{common.PullPolicyIfNotPresent}
	_, err := m.GetDockerImage("existing", dockerOptions, imagePullPolicies)
	assert.Contains(
		t,
		err.Error(),
		`invalid pull policy for image "existing"`,
	)
	assert.Regexp(t, regexp.MustCompile(`if-not-present.* GitLab pipeline config .*never`), err.Error())
}

func TestPullPolicyWhenConfigIsNotAllowed(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{common.PullPolicyNever, common.PullPolicyIfNotPresent},
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyAlways},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	_, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.Contains(
		t,
		err.Error(),
		`invalid pull policy for image "existing"`,
	)
	assert.Regexp(t, regexp.MustCompile(`never if-not-present.* Runner config .*always`), err.Error())
}

func TestPullPolicyWhenConfigIsAllowed(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{common.PullPolicyNever},
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent, common.PullPolicyNever},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	c.On("ImageInspectWithRaw", m.context, "existing").
		Return(image.InspectResponse{ID: "existing"}, nil, nil).
		Once()

	image, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.NoError(t, err)
	assert.Equal(t, "existing", image.ID)
}

func TestPullPolicyWhenConfigPullPolicyIsInvalid(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{"invalid"},
		AllowedPullPolicies: []common.DockerPullPolicy{common.PullPolicyAlways},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	_, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.EqualError(
		t,
		err,
		"unsupported pull_policy config: \"invalid\"",
	)
}

func TestPullPolicyWhenConfigAllowedPullPoliciesIsInvalid(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{
		PullPolicy:          []string{common.PullPolicyAlways},
		AllowedPullPolicies: []common.DockerPullPolicy{"invalid"},
	}
	dockerOptions := spec.ImageDockerOptions{}
	m := newDefaultTestManager(t, c, dockerConfig)
	m.onPullImageHookFunc = func() { assert.Fail(t, "image should not be pulled") }

	_, err := m.GetDockerImage("existing", dockerOptions, nil)
	assert.EqualError(
		t,
		err,
		"unsupported allowed_pull_policies config: \"invalid\"",
	)
}

func newLoggerMock(t *testing.T) *mockPullLogger {
	loggerMock := newMockPullLogger(t)
	allowLogging(loggerMock)

	return loggerMock
}

// allowLogging lets loggerMock take any log call. Expectations registered on
// loggerMock beforehand take precedence over it.
func allowLogging(loggerMock *mockPullLogger) {
	loggerMock.On("Debugln", mock.AnythingOfType("string")).Maybe()
	loggerMock.On(
		"Debugln",
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
	).Maybe()
	loggerMock.On("Infoln", mock.AnythingOfType("string")).Maybe()
	loggerMock.On("Warningln", mock.AnythingOfType("string")).Maybe()
	loggerMock.On("Println", mock.AnythingOfType("string"), mock.Anything).Maybe()
	loggerMock.On(
		"Println",
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
	).Maybe()
	loggerMock.On(
		"Println",
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
		mock.AnythingOfType("string"),
	).Maybe()
}

func newDefaultTestManager(t *testing.T, client *docker.MockClient, dockerConfig *common.DockerConfig) *manager {
	// Create a unique context value that can be later compared with to ensure
	// that the production code is passing it to the mocks
	ctx := context.WithValue(t.Context(), new(struct{}), "unique context")

	return &manager{
		context: ctx,
		logger:  newLoggerMock(t),
		config: ManagerConfig{
			DockerConfig: dockerConfig,
		},
		client: client,
		// Mirror the production retry behaviour but with a negligible backoff so
		// retry-exercising tests don't sleep.
		pullMaxAttempts:     defaultPullMaxAttempts,
		pullRetryMinBackoff: time.Millisecond,
		pullRetryMaxBackoff: time.Millisecond,
	}
}

func testGetDockerImage(
	t *testing.T,
	m *manager,
	imageName string,
	dockerOptions spec.ImageDockerOptions,
	setClientExpectations func(c *docker.MockClient, imageName string),
) {
	t.Run("get:"+imageName, func(t *testing.T) {
		c := docker.NewMockClient(t)

		m.client = c

		setClientExpectations(c, imageName)

		image, err := m.GetDockerImage(imageName, dockerOptions, nil)
		assert.NoError(t, err, "Should not generate error")
		assert.Equal(t, "this-image", image.ID, "Image ID")
	})
}

func testDeniesDockerImage(
	t *testing.T,
	m *manager,
	imageName string,
	dockerOptions spec.ImageDockerOptions,
	setClientExpectations func(c *docker.MockClient, imageName string),
) {
	t.Run("deny:"+imageName, func(t *testing.T) {
		c := docker.NewMockClient(t)

		m.client = c

		setClientExpectations(c, imageName)

		_, err := m.GetDockerImage(imageName, dockerOptions, nil)
		assert.Error(t, err, "Should generate error")
	})
}

func addFindsLocalImageExpectations(c *docker.MockClient, imageName string) {
	c.On("ImageInspectWithRaw", mock.Anything, imageName).
		Return(image.InspectResponse{ID: "this-image"}, nil, nil).
		Once()
}

func addPullsRemoteImageExpectations(c *docker.MockClient, imageName string) {
	c.On("ImageInspectWithRaw", mock.Anything, imageName).
		Return(image.InspectResponse{ID: "not-this-image"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", mock.Anything, imageName, mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", mock.Anything, imageName).
		Return(image.InspectResponse{ID: "this-image"}, nil, nil).
		Once()
}

// addPullsRemoteImageExpectationsWithPlatform is addPullsRemoteImageExpectations
// for callers expecting an extra inspect option argument.
func addPullsRemoteImageExpectationsWithPlatform(c *docker.MockClient, imageName string) {
	c.On("ImageInspectWithRaw", mock.Anything, imageName, mock.Anything).
		Return(image.InspectResponse{ID: "not-this-image"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", mock.Anything, imageName, mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", mock.Anything, imageName, mock.Anything).
		Return(image.InspectResponse{ID: "this-image"}, nil, nil).
		Once()
}

func addDeniesPullExpectations(c *docker.MockClient, imageName string) {
	c.On("ImageInspectWithRaw", mock.Anything, imageName).
		Return(image.InspectResponse{ID: "image"}, nil, nil).
		Once()

	c.On("ImagePullBlocking", mock.Anything, imageName, mock.AnythingOfType("client.ImagePullOptions")).
		Return(fmt.Errorf("deny pulling")).
		Once()
}

func Test_manager_getPullPolicies(t *testing.T) {
	m := manager{
		config: ManagerConfig{
			DockerConfig: &common.DockerConfig{},
		},
	}

	tests := map[string]struct {
		imagePullPolicies []common.DockerPullPolicy
		pullPolicy        common.StringOrArray
		want              []common.DockerPullPolicy
	}{
		"gitlab-ci.yaml only": {
			imagePullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			pullPolicy:        common.StringOrArray{},
			want:              []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
		},
		"config.toml only": {
			imagePullPolicies: []common.DockerPullPolicy{},
			pullPolicy:        common.StringOrArray{common.PullPolicyIfNotPresent},
			want:              []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
		},
		"both": {
			imagePullPolicies: []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
			pullPolicy:        common.StringOrArray{common.PullPolicyNever},
			want:              []common.DockerPullPolicy{common.PullPolicyIfNotPresent},
		},
		"not configured": {
			imagePullPolicies: []common.DockerPullPolicy{},
			pullPolicy:        common.StringOrArray{},
			want:              []common.DockerPullPolicy{common.PullPolicyAlways},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m.config.DockerConfig.PullPolicy = tt.pullPolicy
			got, err := m.getPullPolicies(tt.imagePullPolicies)

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDockerGetImagePlatformSuccess(t *testing.T) {
	c := docker.NewMockClient(t)

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{}
	dockerOptions.Platform = "arm64/v8"

	platform, err := ParsePlatform(dockerOptions.Platform, newLoggerMock(t))
	require.NoError(t, err)

	m := newDefaultTestManager(t, c, dockerConfig)

	c.On("ImagePullBlocking", m.context, "test:latest", mock.AnythingOfType("client.ImagePullOptions")).
		Return(nil).
		Once()

	c.On("ImageInspectWithRaw", m.context, "test", mock.Anything).
		Return(image.InspectResponse{Architecture: "arm64/v8"}, nil, nil).
		Once()

	image, err := m.pullDockerImage("test", dockerOptions, nil, platform)
	assert.NoError(t, err)
	assert.NotNil(t, image)
	assert.Equal(t, "arm64/v8", image.Architecture)
}

func TestGetDockerImageWithPlatform(t *testing.T) {
	remoteImage := "registry.domain.tld:5005/image/name:version"

	dockerConfig := &common.DockerConfig{}
	dockerOptions := spec.ImageDockerOptions{Platform: "foo/bar"}
	m := newDefaultTestManager(t, nil, dockerConfig)

	testGetDockerImage(t, m, remoteImage, dockerOptions, addPullsRemoteImageExpectationsWithPlatform)
}

func TestInspectOptionsNoPlatformRequested(t *testing.T) {
	m := &manager{logger: newLoggerMock(t)}
	assert.Nil(t, m.inspectOptions("test-image", nil))
}

// TestInspectOptionsUnknownAPIVersionAssumesSupport: a nil APIVersion (not
// yet known) still passes the platform through.
func TestInspectOptionsUnknownAPIVersionAssumesSupport(t *testing.T) {
	m := &manager{logger: newLoggerMock(t)}

	platform, err := ParsePlatform("linux/amd64", m.logger)
	require.NoError(t, err)

	assert.Len(t, m.inspectOptions("test-image", platform), 1)
}

// TestInspectOptionsSkipsPlatformBelowMinAPIVersion covers
// https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/39608.
func TestInspectOptionsSkipsPlatformBelowMinAPIVersion(t *testing.T) {
	loggerMock := newLoggerMock(t)

	m := &manager{
		logger: loggerMock,
		config: ManagerConfig{APIVersion: version.Must(version.NewVersion("1.41"))},
	}

	platform, err := ParsePlatform("linux/amd64", m.logger)
	require.NoError(t, err)

	assert.Empty(t, m.inspectOptions("test-image", platform))
}

func TestInspectOptionsIncludesPlatformAtOrAboveMinAPIVersion(t *testing.T) {
	m := &manager{
		logger: newLoggerMock(t),
		config: ManagerConfig{APIVersion: version.Must(version.NewVersion("1.49"))},
	}

	platform, err := ParsePlatform("linux/amd64", m.logger)
	require.NoError(t, err)

	assert.Len(t, m.inspectOptions("test-image", platform), 1)
}

// TestGetDockerImageLocalImagePlatformMismatch: below
// minPlatformAwareInspectAPIVersion, inspect finds the tag's local image
// whatever its platform, so it must be checked against the requested one.
func TestGetDockerImageLocalImagePlatformMismatch(t *testing.T) {
	const imageName = "alpine"

	amd64Image := image.InspectResponse{ID: "amd64-id", Os: "linux", Architecture: "amd64"}
	arm64Image := image.InspectResponse{ID: "arm64-id", Os: "linux", Architecture: "arm64"}

	tests := map[string]struct {
		apiVersion    string
		pullPolicy    string
		alreadyUsed   bool
		localImage    image.InspectResponse
		expectPull    bool
		expectedImage string
		// expectLogMethod is the logger method that must receive a message
		// containing expectLogContains.
		expectLogMethod   string
		expectLogContains string
	}{
		"if-not-present, old daemon, local image for another platform: pulls": {
			apiVersion:    "1.41",
			pullPolicy:    common.PullPolicyIfNotPresent,
			localImage:    amd64Image,
			expectPull:    true,
			expectedImage: arm64Image.ID,

			expectLogMethod:   "Println",
			expectLogContains: "pulling it despite",
		},
		"if-not-present, old daemon, local image already used for another platform: pulls": {
			apiVersion:    "1.41",
			pullPolicy:    common.PullPolicyIfNotPresent,
			alreadyUsed:   true,
			localImage:    amd64Image,
			expectPull:    true,
			expectedImage: arm64Image.ID,

			expectLogMethod:   "Println",
			expectLogContains: "pulling it despite",
		},
		"if-not-present, old daemon, local image for the requested platform: reuses it": {
			apiVersion:    "1.41",
			pullPolicy:    common.PullPolicyIfNotPresent,
			localImage:    arm64Image,
			expectedImage: arm64Image.ID,
		},
		"if-not-present, platform-aware daemon: trusts the inspect": {
			apiVersion:    "1.49",
			pullPolicy:    common.PullPolicyIfNotPresent,
			localImage:    amd64Image,
			expectedImage: amd64Image.ID,
		},
		"never, old daemon, local image for another platform: reuses it, as it can't pull": {
			apiVersion:    "1.41",
			pullPolicy:    common.PullPolicyNever,
			localImage:    amd64Image,
			expectedImage: amd64Image.ID,

			expectLogMethod:   "Warningln",
			expectLogContains: `cannot be pulled with "never"`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := docker.NewMockClient(t)

			dockerConfig := &common.DockerConfig{PullPolicy: []string{tc.pullPolicy}}
			dockerOptions := spec.ImageDockerOptions{Platform: "linux/arm64"}
			m := newDefaultTestManager(t, c, dockerConfig)
			if tc.expectLogMethod != "" {
				loggerMock := newMockPullLogger(t)
				loggerMock.On(tc.expectLogMethod, mock.MatchedBy(func(msg string) bool {
					return strings.Contains(msg, tc.expectLogContains)
				})).Once()
				allowLogging(loggerMock)
				m.logger = loggerMock
			}
			m.config.APIVersion = version.Must(version.NewVersion(tc.apiVersion))

			pulled := false
			m.onPullImageHookFunc = func() { pulled = true }

			if tc.alreadyUsed {
				m.markImageAsUsed(imageName, &tc.localImage)
			}

			c.On("ImageInspectWithRaw", m.context, imageName, mock.Anything).
				Return(tc.localImage, nil, nil).
				Once()

			if tc.expectPull {
				c.On("ImagePullBlocking", m.context, imageName+":latest", mock.AnythingOfType("client.ImagePullOptions")).
					Return(nil).
					Once()
				c.On("ImageInspectWithRaw", m.context, imageName, mock.Anything).
					Return(arm64Image, nil, nil).
					Once()
			}

			img, err := m.GetDockerImage(imageName, dockerOptions, nil)
			require.NoError(t, err)
			require.NotNil(t, img)
			assert.Equal(t, tc.expectedImage, img.ID)
			assert.Equal(t, tc.expectPull, pulled)
		})
	}
}

func TestResolveAuthConfigForImageErrorsOnPathTraversal(t *testing.T) {
	loggerMock := newMockPullLogger(t)
	loggerMock.On("Debugln", mock.Anything, mock.Anything, mock.Anything).Maybe()

	m := &manager{
		context: t.Context(),
		logger:  loggerMock,
		config: ManagerConfig{
			DockerConfig: &common.DockerConfig{},
			AuthConfig:   `{"credsStore": "../../usr/bin/sudo"}`,
		},
	}

	authConfig, err := m.resolveAuthConfigForImage("registry.domain.tld:5005/image/name:version")
	assert.ErrorContains(t, err, "path traversal")
	assert.Nil(t, authConfig)
}

func TestResolveAuthConfigForImageWarnsMissingCredentialHelper(t *testing.T) {
	loggerMock := newMockPullLogger(t)
	loggerMock.On("Debugln", mock.Anything, mock.Anything, mock.Anything).Maybe()
	loggerMock.On("Warningln", mock.MatchedBy(func(msg string) bool {
		return strings.Contains(msg, "$DOCKER_AUTH_CONFIG") &&
			strings.Contains(msg, "Credentials from this source will not be used")
	})).Once()

	m := &manager{
		context: t.Context(),
		logger:  loggerMock,
		config: ManagerConfig{
			DockerConfig: &common.DockerConfig{},
			AuthConfig:   `{"credsStore": "nonexistent-helper"}`,
			// Permit the helper so it is executed; a missing binary must warn
			// and continue rather than fail the pull.
			AllowedCredentialHelpers: map[string][]string{"nonexistent-helper": {"*"}},
		},
	}

	authConfig, err := m.resolveAuthConfigForImage("registry.domain.tld:5005/image/name:version")
	assert.NoError(t, err)
	assert.Nil(t, authConfig)
}
