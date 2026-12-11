//go:build !integration

package stages

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanup_CleanGitStateRemovesLockFiles(t *testing.T) {
	e := newTestEnv(t, "bash")
	gitDir := filepath.Join(e.WorkingDir, ".git")

	for _, f := range []string{"index.lock", "gc.log.lock", "logs/HEAD.lock", "modules/sub1/packed-refs.lock"} {
		p := filepath.Join(gitDir, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, nil, 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), []byte("log"), 0o644))

	Cleanup{}.cleanGitState(e)

	for _, f := range []string{"index.lock", "gc.log.lock", "logs/HEAD.lock", "modules/sub1/packed-refs.lock"} {
		assert.NoFileExists(t, filepath.Join(gitDir, f))
	}
	assert.FileExists(t, filepath.Join(gitDir, "logs", "HEAD"))
}
