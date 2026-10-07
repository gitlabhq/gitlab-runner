package virtualbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sirupsen/logrus"
)

// prepareVBoxManageEnv makes VBoxManage.exe discoverable on Windows, where it is
// not on PATH by default. It runs before a VBoxManage command rather than from
// init(), so importing this package — for example through the blank import of
// the virtualbox executor that every runner build carries — does not alter the
// PATH of jobs run by other executors, such as shell.
func prepareVBoxManageEnv() {
	addDirectoryToPATH(os.Getenv("ProgramFiles"))
	addDirectoryToPATH(os.Getenv("ProgramFiles(X86)"))
}

func addDirectoryToPATH(programFilesPath string) {
	if programFilesPath == "" {
		return
	}

	virtualBoxPath := filepath.Join(programFilesPath, "Oracle", "VirtualBox")

	currentPath := os.Getenv("PATH")
	if strings.Contains(currentPath, virtualBoxPath) {
		return
	}

	newPath := fmt.Sprintf("%s;%s", currentPath, virtualBoxPath)
	err := os.Setenv("PATH", newPath)
	if err != nil {
		logrus.Warnf(
			"Failed to add path to VBoxManage.exe (%q) to end of local PATH: %v",
			virtualBoxPath,
			err)
		return
	}

	logrus.Debugf("Added path to VBoxManage.exe to end of local PATH: %q", virtualBoxPath)
}
