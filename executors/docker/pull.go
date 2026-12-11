package docker

import (
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/pull"
)

func newPullManagerConfig(e *executor) pull.ManagerConfig {
	return pull.ManagerConfig{
		DockerConfig:             e.Config.Docker,
		AuthConfig:               e.Build.GetDockerAuthConfig(),
		ShellUser:                e.Shell().User,
		Credentials:              e.Build.Credentials,
		AllowedCredentialHelpers: e.Config.AllowedDockerCredentialHelpers,
		APIVersion:               e.serverAPIVersion,
	}
}

var createPullManager = func(e *executor) (pull.Manager, error) {
	pullManager := pull.NewManager(e.Context, &e.BuildLogger, newPullManagerConfig(e), e.dockerConn, func() {
		e.SetCurrentStage(ExecutorStagePullingImage)
	}, pull.WithContextProvider(e.GetContext))

	return pullManager, nil
}

func (e *executor) createPullManager() error {
	pm, err := createPullManager(e)
	if err != nil {
		return err
	}

	e.pullManager = pm

	return nil
}
