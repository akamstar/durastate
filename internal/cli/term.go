package cli

import (
	"io"
	"os"
)

// useColor reports whether w is a terminal that shows colors, unless
// $NO_COLOR is set (https://no-color.org).
func (a *app) useColor(w io.Writer) bool {
	if a.paths.Getenv("NO_COLOR") != "" {
		return false
	}
	if a.isTerminal != nil {
		return a.isTerminal(w)
	}
	f, ok := w.(*os.File)
	return ok && enableColors(f)
}

// ANSI colors.
const (
	colorReset  = "\x1b[0m"
	colorRed    = "\x1b[31m"
	colorGreen  = "\x1b[32m"
	colorYellow = "\x1b[33m"
	colorDim    = "\x1b[2m"
)
