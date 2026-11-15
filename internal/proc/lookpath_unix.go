//go:build unix

package proc

import (
	"os"
	"path/filepath"
	"strings"
)

// lookPath resolves file like a shell would for a process with env, with
// relative paths taken from dir. Relative PATH entries are skipped, as in
// os/exec, so the working directory is never searched implicitly.
func lookPath(file, dir string, env []string) (string, error) {
	if file == "" {
		return "", &NotFoundError{Name: `""`}
	}
	if strings.Contains(file, "/") {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if isExecutable(p) {
			return p, nil
		}
		return "", &NotFoundError{Name: file}
	}
	path := lookupEnv(env, "PATH", false)
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			continue
		}
		if p := filepath.Join(d, file); isExecutable(p) {
			return p, nil
		}
	}
	return "", &NotFoundError{Name: file, Path: path}
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}
