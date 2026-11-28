//go:build !windows

package cli

import "os"

// enableColors reports whether f is a terminal.
func enableColors(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
