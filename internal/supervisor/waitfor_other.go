//go:build !windows

package supervisor

import "errors"

// checkWinService fails: config validation rejects winsvc:// off Windows.
func checkWinService(string) error {
	return errors.New("winsvc:// targets are only supported on Windows")
}
