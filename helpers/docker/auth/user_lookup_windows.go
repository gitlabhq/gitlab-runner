//go:build windows

package auth

import (
	"errors"
	"os/user"

	"golang.org/x/sys/windows"
)

// isUnknownUserError reports whether err indicates the requested user does not exist.
// On Windows, os/user.Lookup returns raw Win32 errors from LookupSID (such as
// ERROR_NONE_MAPPED) rather than user.UnknownUserError.
func isUnknownUserError(err error) bool {
	var unknown user.UnknownUserError
	return errors.As(err, &unknown) ||
		errors.Is(err, windows.ERROR_NONE_MAPPED) ||
		errors.Is(err, windows.ERROR_NO_SUCH_USER)
}
