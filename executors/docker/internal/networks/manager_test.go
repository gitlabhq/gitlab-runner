//go:build !integration

package networks

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	mobyclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/labels"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
)

func TestNewDefaultManager(t *testing.T) {
	logger := newMockDebugLogger(t)

	m := NewManager(logger, nil, nil, nil)
	assert.IsType(t, &manager{}, m)
}

func newDefaultManager(t *testing.T) *manager {
	b := &common.Build{
		ProjectRunnerID: 0,
		Runner: &common.RunnerConfig{
			RunnerCredentials: common.RunnerCredentials{Token: "test-token"},
		},
		Job: spec.Job{
			JobInfo: spec.JobInfo{
				ProjectID: 0,
			},
		},
	}

	loggerMock := newMockDebugLogger(t)
	loggerMock.On("Debugln", mock.Anything, mock.Anything).Maybe()

	m := &manager{
		logger:  loggerMock,
		build:   b,
		labeler: labels.NewLabeler(b, nil),
	}
	return m
}

func addClient(t *testing.T, manager *manager) *docker.MockClient {
	client := docker.NewMockClient(t)
	manager.client = client

	return client
}

func TestCreateNetwork(t *testing.T) {
	testCases := map[string]struct {
		networkMode         string
		networkPerBuild     string
		buildNetwork        network.Inspect
		enableIPv6          bool
		expectedNetworkMode container.NetworkMode
		expectedErr         error
		clientAssertions    func(*docker.MockClient)
	}{
		"network specified": {
			networkMode:         "default",
			expectedNetworkMode: container.NetworkMode("default"),
		},
		"network create per build with network mode": {
			networkMode:         "default",
			networkPerBuild:     "true",
			expectedNetworkMode: container.NetworkMode("default"),
		},
		"network per-build flag off": {
			networkMode:         "",
			networkPerBuild:     "false",
			expectedNetworkMode: container.NetworkMode(""),
		},
		"network create per-build network": {
			networkMode:         "",
			networkPerBuild:     "true",
			expectedNetworkMode: container.NetworkMode("runner-test-toke-0-0-0"),
			clientAssertions: func(mc *docker.MockClient) {
				mc.On(
					"NetworkCreate",
					mock.Anything,
					mock.AnythingOfType("string"),
					mock.AnythingOfType("client.NetworkCreateOptions"),
				).
					Return(mobyclient.NetworkCreateResult{ID: "test-network"}, nil).
					Once()
				mc.On("NetworkInspect", mock.Anything, "test-network").
					Return(network.Inspect{Network: network.Network{
						ID:   "test-network",
						Name: "test-network",
					}}, nil).
					Once()
			},
		},
		"network create per-build network failure": {
			networkMode:         "",
			networkPerBuild:     "true",
			expectedNetworkMode: "",
			expectedErr:         errors.New("test-network failed"),
			clientAssertions: func(mc *docker.MockClient) {
				mc.On(
					"NetworkCreate",
					mock.Anything,
					mock.AnythingOfType("string"),
					mock.AnythingOfType("client.NetworkCreateOptions"),
				).
					Return(mobyclient.NetworkCreateResult{ID: "test-network"}, errors.New("test-network failed")).
					Once()
			},
		},
		"network create per-build inspect failure": {
			networkMode:         "",
			networkPerBuild:     "true",
			expectedNetworkMode: "",
			expectedErr:         errors.New("network-inspect-failed"),
			clientAssertions: func(mc *docker.MockClient) {
				mc.On(
					"NetworkCreate",
					mock.Anything,
					mock.AnythingOfType("string"),
					mock.AnythingOfType("client.NetworkCreateOptions"),
				).
					Return(mobyclient.NetworkCreateResult{ID: "test-network"}, nil).
					Once()
				mc.On(
					"NetworkInspect",
					mock.Anything,
					"test-network",
				).
					Return(network.Inspect{}, errors.New("network-inspect-failed")).
					Once()
			},
		},
		"networkID already set": {
			networkMode:     "",
			networkPerBuild: "true",
			buildNetwork: network.Inspect{Network: network.Network{
				ID: "some-id",
			}},
			expectedNetworkMode: "",
			expectedErr:         errBuildNetworkExists,
		},
		"IPv6 network created": {
			networkMode:         "",
			networkPerBuild:     "true",
			expectedNetworkMode: container.NetworkMode("runner-test-toke-0-0-0"),
			enableIPv6:          true,
			clientAssertions: func(mc *docker.MockClient) {
				mc.On(
					"NetworkCreate",
					mock.Anything,
					mock.AnythingOfType("string"),
					mock.AnythingOfType("client.NetworkCreateOptions"),
				).
					Return(mobyclient.NetworkCreateResult{ID: "test-network"}, nil).
					Once()
				mc.On("NetworkInspect", mock.Anything, "test-network").
					Return(network.Inspect{Network: network.Network{
						ID:         "test-network",
						Name:       "test-network",
						EnableIPv6: true,
					}}, nil).
					Once()
			},
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			m := newDefaultManager(t)
			m.build.ID = 0
			m.buildNetwork = testCase.buildNetwork

			client := addClient(t, m)

			m.build.Variables = append(m.build.Variables, spec.Variable{
				Key:   featureflags.NetworkPerBuild,
				Value: testCase.networkPerBuild,
			})

			if testCase.clientAssertions != nil {
				testCase.clientAssertions(client)
			}

			networkMode, err := m.Create(t.Context(), testCase.networkMode, testCase.enableIPv6)

			assert.Equal(t, testCase.expectedNetworkMode, networkMode)
			assert.Equal(t, testCase.expectedErr, err)
		})
	}
}

func TestCreateNetworkRetry(t *testing.T) {
	errHNS := errors.New("hns: failed to create network")
	createResult := mobyclient.NetworkCreateResult{ID: "test-network"}

	type createCall struct {
		result mobyclient.NetworkCreateResult
		err    error
	}

	testCases := map[string]struct {
		daemonOSType   string
		attempts       string
		calls          []createCall
		cancelOnCall   int
		expectedErr    error
		expectedCreate int
		expectInspect  bool
	}{
		"windows daemon retries then succeeds": {
			daemonOSType:   osTypeWindows,
			attempts:       "3",
			calls:          []createCall{{err: errHNS}, {err: errHNS}, {result: createResult}},
			expectedCreate: 3,
			expectInspect:  true,
		},
		"windows daemon exhausts attempts": {
			daemonOSType:   osTypeWindows,
			attempts:       "3",
			calls:          []createCall{{err: errHNS}, {err: errHNS}, {err: errHNS}},
			expectedErr:    errHNS,
			expectedCreate: 3,
		},
		"windows daemon without variable makes one attempt": {
			daemonOSType:   osTypeWindows,
			calls:          []createCall{{err: errHNS}},
			expectedErr:    errHNS,
			expectedCreate: 1,
		},
		"windows daemon succeeds on first attempt": {
			daemonOSType:   osTypeWindows,
			attempts:       "3",
			calls:          []createCall{{result: createResult}},
			expectedCreate: 1,
			expectInspect:  true,
		},
		"linux daemon makes one attempt": {
			daemonOSType:   "linux",
			attempts:       "3",
			calls:          []createCall{{err: errHNS}},
			expectedErr:    errHNS,
			expectedCreate: 1,
		},
		"unknown daemon OS makes one attempt": {
			daemonOSType:   "",
			attempts:       "3",
			calls:          []createCall{{err: errHNS}},
			expectedErr:    errHNS,
			expectedCreate: 1,
		},
		"context cancelled during backoff": {
			daemonOSType:   osTypeWindows,
			attempts:       "3",
			calls:          []createCall{{err: errHNS}},
			cancelOnCall:   1,
			expectedErr:    context.Canceled,
			expectedCreate: 1,
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			m := newDefaultManager(t)
			m.build.ID = 0
			m.daemonOSType = testCase.daemonOSType
			m.retryBackoff = 0
			if testCase.cancelOnCall > 0 {
				// A backoff that never elapses proves the wait honours ctx.
				m.retryBackoff = time.Hour
			}

			m.build.Variables = append(m.build.Variables, spec.Variable{
				Key:   featureflags.NetworkPerBuild,
				Value: "true",
			})
			if testCase.attempts != "" {
				m.build.Variables = append(m.build.Variables, spec.Variable{
					Key:   "WINDOWS_NETWORK_ATTACH_ATTEMPTS",
					Value: testCase.attempts,
				})
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			mc := addClient(t, m)
			for i, call := range testCase.calls {
				expectation := mc.On(
					"NetworkCreate",
					mock.Anything,
					mock.AnythingOfType("string"),
					mock.AnythingOfType("client.NetworkCreateOptions"),
				).Return(call.result, call.err)
				if testCase.cancelOnCall == i+1 {
					expectation.Run(func(mock.Arguments) { cancel() })
				}
				expectation.Once()
			}
			if testCase.expectInspect {
				mc.On("NetworkInspect", mock.Anything, "test-network").
					Return(network.Inspect{Network: network.Network{ID: "test-network"}}, nil).
					Once()
			}

			networkMode, err := m.Create(ctx, "", false)

			mc.AssertNumberOfCalls(t, "NetworkCreate", testCase.expectedCreate)
			if testCase.expectedErr != nil {
				assert.Equal(t, testCase.expectedErr, err)
				assert.Empty(t, networkMode)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, container.NetworkMode("runner-test-toke-0-0-0"), networkMode)
		})
	}
}

func TestNewManagerWithDaemonOSType(t *testing.T) {
	m := NewManager(newMockDebugLogger(t), nil, nil, nil, WithDaemonOSType(osTypeWindows))

	assert.Equal(t, osTypeWindows, m.(*manager).daemonOSType)
	assert.Equal(t, defaultRetryBackoff, m.(*manager).retryBackoff)
}

func TestCreateNetworkWithCustomMTU(t *testing.T) {
	testCases := map[string]struct {
		networkPerBuild bool
		mtu             int
		expectedMTU     int
	}{
		"feature-flag is enabled, with mtu": {
			networkPerBuild: true,
			mtu:             1402,
			expectedMTU:     1402,
		},
		"feature-flag is enabled, no mtu": {
			networkPerBuild: true,
		},
		"feature-flag disabled": {
			mtu: 1234,
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			m := newDefaultManager(t)
			m.build.ID = 0

			client := addClient(t, m)

			m.build.Runner.Docker = &common.DockerConfig{NetworkMTU: testCase.mtu}

			var receivedMTU int

			if testCase.networkPerBuild {
				m.build.Variables = append(m.build.Variables, spec.Variable{
					Key:   featureflags.NetworkPerBuild,
					Value: "true",
				})

				client.On("NetworkCreate", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("client.NetworkCreateOptions")).
					Run(func(args mock.Arguments) {
						arg, ok := args.Get(2).(mobyclient.NetworkCreateOptions)
						require.True(t, ok)

						if testCase.mtu != 0 {
							mtu, ok := arg.Options["com.docker.network.driver.mtu"]
							require.True(t, ok)
							var err error
							receivedMTU, err = strconv.Atoi(mtu)
							assert.NoError(t, err)
						} else {
							_, ok := arg.Options["com.docker.network.driver.mtu"]
							require.False(t, ok)
						}
					}).
					Return(mobyclient.NetworkCreateResult{ID: "test-network"}, nil).
					Once()

				client.On("NetworkInspect", mock.Anything, "test-network").
					Return(network.Inspect{Network: network.Network{
						ID:   "test-network",
						Name: "test-network",
					}}, nil).
					Once()
			}

			_, err := m.Create(t.Context(), "", false)

			assert.Equal(t, testCase.expectedMTU, receivedMTU)
			assert.NoError(t, err)
		})
	}
}

func TestInspectNetwork(t *testing.T) {
	networkName := "test-network"
	testError := errors.New("failure")

	testCases := map[string]struct {
		perBuild         bool
		clientAssertions func(client *docker.MockClient)
		expectedResponse network.Inspect
		expectedErr      error
	}{
		"network per build": {
			perBuild:         false,
			expectedResponse: network.Inspect{},
			expectedErr:      nil,
		},
		"no network per build": {
			perBuild: true,
			clientAssertions: func(m *docker.MockClient) {
				m.On("NetworkInspect", mock.Anything, mock.AnythingOfType("string")).
					Return(network.Inspect{Network: network.Network{
						ID:   networkName,
						Name: networkName,
					}}, nil).
					Once()
			},
			expectedResponse: network.Inspect{Network: network.Network{
				ID:   networkName,
				Name: networkName,
			}},
			expectedErr: nil,
		},
		"network inspect failed": {
			perBuild: true,
			clientAssertions: func(m *docker.MockClient) {
				m.On("NetworkInspect", mock.Anything, mock.AnythingOfType("string")).
					Return(network.Inspect{}, testError)
			},
			expectedErr: testError,
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			m := newDefaultManager(t)
			m.perBuild = testCase.perBuild
			client := addClient(t, m)

			if testCase.clientAssertions != nil {
				testCase.clientAssertions(client)
			}

			inspectResponse, err := m.Inspect(t.Context())

			assert.Equal(t, testCase.expectedResponse, inspectResponse)
			assert.ErrorIs(t, err, testCase.expectedErr)
		})
	}
}

func TestCleanupNetwork(t *testing.T) {
	testErr := errors.New("test-error")

	testCases := map[string]struct {
		networkMode      string
		networkPerBuild  string
		clientAssertions func(*docker.MockClient)
		expectErr        error
	}{
		"network per-build flag off": {
			networkPerBuild: "false",
		},
		"network per-build flag on with defined network": {
			networkPerBuild: "true",
			networkMode:     "default",
		},
		"cleanup per-build network": {
			networkPerBuild: "true",
			clientAssertions: func(mc *docker.MockClient) {
				mc.On("NetworkRemove", mock.Anything, mock.AnythingOfType("string")).
					Return(nil).
					Once()
			},
		},
		"cleanup per-build error": {
			networkPerBuild: "true",
			clientAssertions: func(mc *docker.MockClient) {
				mc.On("NetworkRemove", mock.Anything, mock.AnythingOfType("string")).
					Return(testErr).
					Once()
			},
			expectErr: testErr,
		},
	}

	for testName, testCase := range testCases {
		t.Run(testName, func(t *testing.T) {
			m := newDefaultManager(t)
			m.build.ID = 0

			client := addClient(t, m)

			m.build.Variables = append(m.build.Variables, spec.Variable{
				Key:   featureflags.NetworkPerBuild,
				Value: testCase.networkPerBuild,
			})

			if testCase.networkPerBuild == "true" {
				if testCase.networkMode == "" {
					m.perBuild = true
				}
			}

			if testCase.clientAssertions != nil {
				testCase.clientAssertions(client)
			}

			err := m.Cleanup(t.Context())
			assert.ErrorIs(t, err, testCase.expectErr)
		})
	}
}

func TestAdopt_nonPerBuildNetwork(t *testing.T) {
	m := newDefaultManager(t)
	c := addClient(t, m)

	require.NoError(t, m.Adopt(t.Context(), container.NetworkMode(network.NetworkDefault)))
	assert.Equal(t, container.NetworkMode(network.NetworkDefault), m.networkMode)
	assert.False(t, m.perBuild)
	c.AssertNotCalled(t, "NetworkInspect", mock.Anything, mock.Anything)
}

func TestAdopt_userDefinedNetwork(t *testing.T) {
	const networkName = "runner-test-toke-0-0-0"
	const networkID = "net-abc"
	const runnerID = common.RuntimeEnvironmentRunnerIDLabel

	tests := []struct {
		name          string
		envKey        string
		noRunnerID    bool
		networkLabels map[string]string
		wantPerBuild  bool
	}{
		{
			name:          "network created by this runner is per-build",
			networkLabels: map[string]string{runnerID: "7"},
			wantPerBuild:  true,
		},
		{
			name:         "shared network_mode network is not per-build",
			wantPerBuild: false,
		},
		{
			name:          "network created by another runner is not per-build",
			networkLabels: map[string]string{runnerID: "8"},
			wantPerBuild:  false,
		},
		{
			name:          "network created for this environment is per-build",
			envKey:        "acq-1",
			networkLabels: map[string]string{runnerID: "7", labels.AcquisitionKeyLabel: "acq-1"},
			wantPerBuild:  true,
		},
		{
			// without its own runner ID, an unlabeled network would otherwise match
			name:         "runner without an ID claims no network",
			noRunnerID:   true,
			wantPerBuild: false,
		},
		{
			name:          "network created for another environment is not per-build",
			envKey:        "acq-1",
			networkLabels: map[string]string{runnerID: "7", labels.AcquisitionKeyLabel: "acq-2"},
			wantPerBuild:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newDefaultManager(t)
			env := map[string]string{runnerID: "7"}
			if tt.noRunnerID {
				delete(env, runnerID)
			}
			if tt.envKey != "" {
				env[labels.AcquisitionKeyLabel] = tt.envKey
			}
			m.labeler = labels.NewLabeler(m.build, env)
			c := addClient(t, m)

			c.On("NetworkInspect", mock.Anything, networkName).
				Return(network.Inspect{Network: network.Network{ID: networkID, Name: networkName, Labels: tt.networkLabels}}, nil).Once()

			require.NoError(t, m.Adopt(t.Context(), container.NetworkMode(networkName)))
			assert.Equal(t, container.NetworkMode(networkName), m.networkMode)
			assert.Equal(t, networkID, m.buildNetwork.ID)
			assert.Equal(t, tt.wantPerBuild, m.perBuild)
		})
	}
}

func TestAdopt_networkMissing(t *testing.T) {
	const networkName = "runner-test-toke-0-0-0"

	m := newDefaultManager(t)
	c := addClient(t, m)

	c.On("NetworkInspect", mock.Anything, networkName).
		Return(network.Inspect{}, errdefs.ErrNotFound).Once()

	err := m.Adopt(t.Context(), container.NetworkMode(networkName))
	require.Error(t, err)
	require.EqualError(t, err, "build network runner-test-toke-0-0-0 not found: not found")
}

func TestAdopt_containerNamespaceMode(t *testing.T) {
	m := newDefaultManager(t)
	c := addClient(t, m)

	require.NoError(t, m.Adopt(t.Context(), "container:other-cid"))
	assert.Equal(t, container.NetworkMode("container:other-cid"), m.networkMode)
	assert.False(t, m.perBuild)
	c.AssertNotCalled(t, "NetworkInspect", mock.Anything, mock.Anything)
}
