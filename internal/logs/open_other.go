//go:build !windows

package logs

import "os"

// openAppend opens or creates path for appending.
func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

// openRead opens path for reading.
func openRead(path string) (*os.File, error) { return os.Open(path) }
