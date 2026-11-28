package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableColors reports whether f is a console, and turns on the escape
// sequences it needs. Consoles without them (before Windows 10) get none.
func enableColors(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
