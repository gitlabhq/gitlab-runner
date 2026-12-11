//go:build windows && !integration

package auth

import (
	"errors"
	"os/user"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/windows"
)

func TestIsUnknownUserError_Windows(t *testing.T) {
	assert.True(t, isUnknownUserError(windows.ERROR_NONE_MAPPED))
	assert.True(t, isUnknownUserError(windows.ERROR_NO_SUCH_USER))
	assert.True(t, isUnknownUserError(user.UnknownUserError("missing")))
	assert.False(t, isUnknownUserError(errors.New("unexpected lookup error")))
}
