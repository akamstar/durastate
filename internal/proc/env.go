package proc

import (
	"os"
	"runtime"
	"sort"
	"strings"
)

// Environ returns the environment of an instance: the daemon environment
// when inherit is true, overridden by vars. Variable names are case
// insensitive on Windows, as in the OS.
func Environ(inherit bool, vars map[string]string) []string {
	var base []string
	if inherit {
		base = os.Environ()
	}
	return mergeEnv(base, vars, runtime.GOOS == "windows")
}

// mergeEnv overrides base with vars. Entries of base keep their order; new
// variables are appended sorted, so the result is deterministic.
func mergeEnv(base []string, vars map[string]string, foldCase bool) []string {
	norm := func(k string) string {
		if foldCase {
			return strings.ToUpper(k)
		}
		return k
	}
	override := make(map[string]string, len(vars)) // normalized key -> original key
	for k := range vars {
		override[norm(k)] = k
	}
	out := make([]string, 0, len(base)+len(vars))
	used := make(map[string]bool, len(vars))
	seen := make(map[string]bool, len(base))
	for _, kv := range base {
		k := envKey(kv)
		n := norm(k)
		if seen[n] {
			continue // keep the first one, like the OS lookup
		}
		seen[n] = true
		if orig, ok := override[n]; ok {
			out = append(out, orig+"="+vars[orig])
			used[n] = true
			continue
		}
		out = append(out, kv)
	}
	var added []string
	for n, orig := range override {
		if !used[n] {
			added = append(added, orig)
		}
	}
	sort.Strings(added)
	for _, k := range added {
		out = append(out, k+"="+vars[k])
	}
	return out
}

// envKey returns the name of a "KEY=value" entry. Windows has hidden
// entries such as "=C:=C:\dir" whose name starts with "=".
func envKey(kv string) string {
	start := 0
	if strings.HasPrefix(kv, "=") {
		start = 1
	}
	if i := strings.IndexByte(kv[start:], '='); i >= 0 {
		return kv[:start+i]
	}
	return kv
}

// lookupEnv returns the value of key in env, or "".
func lookupEnv(env []string, key string, foldCase bool) string {
	for _, kv := range env {
		k := envKey(kv)
		if len(kv) > len(k) && (k == key || (foldCase && strings.EqualFold(k, key))) {
			return kv[len(k)+1:]
		}
	}
	return ""
}
