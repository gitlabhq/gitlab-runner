package commands

import (
	"syscall"

	"github.com/kardianos/service"
	"github.com/urfave/cli"
	service_helpers "gitlab.com/gitlab-org/gitlab-runner/helpers/service"
)

func setupOSServiceConfig(c *cli.Context, config *service.Config) {
	applyStrArg(c, "user", true, func(val string) { config.Arguments = append(config.Arguments, "--user", val) })
	applyStrArg(c, "init-user", true, func(val string) { config.UserName = val })

	switch service.Platform() {
	case "linux-systemd":
		if c.Command.Name == "install" {
			// The unit file is created subject to the umask, and systemd warns when it is not world-readable.
			syscall.Umask(0o022)
		}
		config.Dependencies = []string{
			"After=network.target",
		}
		config.Option = service.KeyValue{
			"ReloadSignal": "HUP",
			"Restart":      "always",
			"UserService":  c.IsSet("user-service"),
		}
	case "unix-systemv":
		script := service_helpers.SysvScript()
		if script != "" {
			config.Option = service.KeyValue{
				"SysvScript": script,
			}
		}
	}
}
