//go:build windows

package wgpu

import (
	"errors"
	"syscall"
)

// isNonZeroErrno reports whether err is a non-zero syscall.Errno.
// syscall.LazyProc.Call always returns a non-nil errno; a zero one means
// ERROR_SUCCESS, i.e. the native call itself ran without a failure.
func isNonZeroErrno(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno != 0
	}
	return true
}
