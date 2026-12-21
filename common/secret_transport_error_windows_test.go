//go:build !integration

package common

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapSecretResolvingErrorWindows(t *testing.T) {
	tests := map[string]syscall.Errno{
		"connection refused": 10061,
		"connection reset":   10054,
		"connection timeout": 10060,
	}

	for name, errno := range tests {
		t.Run(name, func(t *testing.T) {
			err := os.NewSyscallError("connectex", errno)
			result := wrapSecretResolvingError(err)

			var buildErr *BuildError
			require.ErrorAs(t, result, &buildErr)
			assert.Equal(t, RunnerExternalDependencyFailure, buildErr.FailureReason)
			assert.ErrorIs(t, result, err)
		})
	}
}
