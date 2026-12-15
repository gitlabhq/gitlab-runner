package virtualbox

import (
	"os"
	"os/exec"
	"path/filepath"
)

// resolveVBoxManage returns the VBoxManage executable to run. The VirtualBox
// installer does not add its directory to PATH, so look in the default install
// directories. The runner's PATH is left unchanged because shell and custom
// executor jobs inherit it.
func resolveVBoxManage(exe string) string {
	if path, err := exec.LookPath(exe); err == nil {
		return path
	}

	for _, env := range []string{"ProgramFiles", "ProgramFiles(X86)"} {
		dir := os.Getenv(env)
		if dir == "" {
			continue
		}

		candidate := filepath.Join(dir, "Oracle", "VirtualBox", exe+".exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	return exe
}
