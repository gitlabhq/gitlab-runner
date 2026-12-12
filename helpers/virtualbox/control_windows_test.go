//go:build windows && !integration

package virtualbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveVBoxManage(t *testing.T) {
	pf := t.TempDir()
	vboxDir := filepath.Join(pf, "Oracle", "VirtualBox")
	require.NoError(t, os.MkdirAll(vboxDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(vboxDir, "VBoxManage.exe"), nil, 0o755))

	t.Setenv("ProgramFiles", pf)
	t.Setenv("ProgramFiles(X86)", "")
	emptyPath := t.TempDir()
	t.Setenv("PATH", emptyPath)

	got := resolveVBoxManage("vboxmanage")

	assert.True(t, strings.EqualFold(filepath.Join(vboxDir, "VBoxManage.exe"), got), got)
	assert.Equal(t, emptyPath, os.Getenv("PATH"))
}
