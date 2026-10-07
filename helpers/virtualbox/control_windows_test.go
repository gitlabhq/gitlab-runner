//go:build windows && !integration

package virtualbox

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPrepareVBoxManageEnv(t *testing.T) {
	t.Setenv("ProgramFiles", `C:\PF`)
	t.Setenv("ProgramFiles(X86)", `C:\PFx86`)
	t.Setenv("PATH", `C:\existing`)

	prepareVBoxManageEnv()

	path := os.Getenv("PATH")
	assert.Contains(t, path, `C:\PF\Oracle\VirtualBox`)
	assert.Contains(t, path, `C:\PFx86\Oracle\VirtualBox`)

	// A second call must not append the directories again.
	prepareVBoxManageEnv()
	assert.Equal(t, 1, strings.Count(os.Getenv("PATH"), `C:\PF\Oracle\VirtualBox`))
}
