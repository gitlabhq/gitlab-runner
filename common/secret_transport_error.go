package common

import (
	"context"
	"errors"
	"net"
	"net/url"
	"runtime"
	"syscall"
)

// isSecretTransportError uses typed errors because secret resolvers preserve
// error chains; the image-pull classifier instead handles text messages.
func isSecretTransportError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "proxyconnect" {
		// This error describes the connection to the Runner's proxy.
		return false
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsNotFound
	}

	if opErr != nil && opErr.Timeout() {
		return true
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return true
	}

	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}

	if runtime.GOOS == "windows" {
		// Native Winsock errors are distinct from the portable syscall values.
		const (
			wsaECONNREFUSED syscall.Errno = 10061
			wsaECONNRESET   syscall.Errno = 10054
			wsaETIMEDOUT    syscall.Errno = 10060
		)
		return errors.Is(err, wsaECONNREFUSED) ||
			errors.Is(err, wsaECONNRESET) ||
			errors.Is(err, wsaETIMEDOUT)
	}

	return false
}
