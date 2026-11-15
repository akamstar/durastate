package proc

import (
	"os"
	"path/filepath"
	"strings"
)

// lookPath resolves file like CreateProcess would for a process with env:
// PATH and PATHEXT come from env, relative paths from dir. Relative PATH
// entries and the working directory are never searched, as in os/exec.
func lookPath(file, dir string, env []string) (string, error) {
	if file == "" {
		return "", &NotFoundError{Name: `""`}
	}
	exts := pathExts(env)
	if strings.ContainsAny(file, `\/:`) {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if f, ok := findExecutable(p, exts); ok {
			return f, nil
		}
		return "", &NotFoundError{Name: file}
	}
	path := lookupEnv(env, "PATH", true)
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			continue
		}
		if f, ok := findExecutable(filepath.Join(d, file), exts); ok {
			return f, nil
		}
	}
	return "", &NotFoundError{Name: file, Path: path}
}

// pathExts returns the executable extensions, lower case, from PATHEXT.
func pathExts(env []string) []string {
	v := lookupEnv(env, "PATHEXT", true)
	if v == "" {
		v = ".com;.exe;.bat;.cmd"
	}
	var exts []string
	for _, e := range strings.Split(strings.ToLower(v), ";") {
		if e == "" {
			continue
		}
		if e[0] != '.' {
			e = "." + e
		}
		exts = append(exts, e)
	}
	return exts
}

// findExecutable tries p as is when it has an extension, then p with each
// extension.
func findExecutable(p string, exts []string) (string, bool) {
	if strings.LastIndex(p, ".") > strings.LastIndexAny(p, `:\/`) && isFile(p) {
		return p, true
	}
	for _, e := range exts {
		if isFile(p + e) {
			return p + e, true
		}
	}
	return "", false
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
