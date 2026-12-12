//go:build !windows

package virtualbox

// resolveVBoxManage returns exe unchanged; off Windows VBoxManage is on PATH.
func resolveVBoxManage(exe string) string { return exe }
