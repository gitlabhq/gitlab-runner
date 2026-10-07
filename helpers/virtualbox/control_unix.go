//go:build !windows

package virtualbox

// prepareVBoxManageEnv is a no-op off Windows, where VBoxManage is already on
// PATH; only the Windows build augments PATH to find it.
func prepareVBoxManageEnv() {}
