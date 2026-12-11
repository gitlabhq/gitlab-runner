//go:build !integration

package docker

import (
	"context"
	"testing"

	"github.com/hashicorp/go-version"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
)

func TestNewPullManagerConfigWiresServerAPIVersion(t *testing.T) {
	e := new(executor)
	e.Config.Docker = &common.DockerConfig{}
	e.Build = &common.Build{Runner: &common.RunnerConfig{}}
	e.serverAPIVersion = version.Must(version.NewVersion("1.44"))

	config := newPullManagerConfig(e)

	assert.Same(t, e.serverAPIVersion, config.APIVersion, "pull manager should use the negotiated API version")
}

func TestPullManagerUsesExecutorContext(t *testing.T) {
	c := docker.NewMockClient(t)

	ctx1, cancel1 := context.WithCancel(t.Context())
	cancel1()

	e := new(executor)
	e.Context = ctx1
	e.Config.Docker = &common.DockerConfig{
		PullPolicy: []string{common.PullPolicyIfNotPresent},
	}
	e.Build = &common.Build{Runner: &common.RunnerConfig{}}
	e.dockerConn = &dockerConnection{Client: c}

	require.NoError(t, e.createPullManager())

	c.On("ImageInspectWithRaw", ctx1, "test:image", mock.Anything).
		Return(image.InspectResponse{}, []byte{}, ctx1.Err()).
		Once()
	c.On("ImagePullBlocking", ctx1, "test:image", mock.Anything).
		Return(ctx1.Err()).
		Once()

	_, err := e.pullManager.GetDockerImage("test:image", spec.ImageDockerOptions{}, []common.DockerPullPolicy{common.PullPolicyIfNotPresent})
	var buildErr *common.BuildError
	require.ErrorAs(t, err, &buildErr)
	assert.Equal(t, common.JobCanceled, buildErr.FailureReason)

	// Update e.Context using SetContext as happens after prepare completes
	ctx2 := t.Context()
	e.SetContext(ctx2)

	c.On("ImageInspectWithRaw", ctx2, "test:image", mock.Anything).
		Return(image.InspectResponse{ID: "image-id-after-transition"}, []byte{}, nil).
		Once()

	resp, err := e.pullManager.GetDockerImage("test:image", spec.ImageDockerOptions{}, []common.DockerPullPolicy{common.PullPolicyIfNotPresent})
	require.NoError(t, err)
	assert.Equal(t, "image-id-after-transition", resp.ID)
}

func TestCommandExecutor_HasExistingContainer_UsesUpdatedContext(t *testing.T) {
	c := docker.NewMockClient(t)

	ctx1, cancel1 := context.WithCancel(t.Context())
	cancel1()

	s := &commandExecutor{}
	s.Context = ctx1
	s.dockerConn = &dockerConnection{Client: c}

	ctr := &container.InspectResponse{
		ID: "existing-container-123",
	}

	// With ctx1, ContainerInspect fails with deadline exceeded / canceled
	c.On("ContainerInspect", ctx1, "existing-container-123").
		Return(container.InspectResponse{}, ctx1.Err()).
		Once()

	assert.False(t, s.hasExistingContainer("predefined", ctr))

	// Update context via SetContext
	ctx2 := t.Context()
	s.SetContext(ctx2)

	// With ctx2, ContainerInspect succeeds
	c.On("ContainerInspect", ctx2, "existing-container-123").
		Return(container.InspectResponse{ID: "existing-container-123"}, nil).
		Once()

	assert.True(t, s.hasExistingContainer("predefined", ctr))
}
