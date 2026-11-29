//go:build linux || darwin

package wgpu

// isNonZeroErrno reports whether a Proc.Call error is a real failure.
// The goffi-based Unix loader returns nil for successful calls and only
// produces non-nil wrapped errors for genuine failures, so every non-nil
// error reaching this point is a failure.
func isNonZeroErrno(err error) bool {
	return err != nil
}
