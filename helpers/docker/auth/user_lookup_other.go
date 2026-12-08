//go:build !windows

package auth

import (
	"errors"
	"os/user"
)

func isUnknownUserError(err error) bool {
	var unknown user.UnknownUserError
	return errors.As(err, &unknown)
}
