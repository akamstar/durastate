package proc

import (
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestMergeEnv(t *testing.T) {
	tests := []struct {
		name     string
		base     []string
		vars     map[string]string
		foldCase bool
		want     []string
	}{
		{
			name: "empty",
			want: []string{},
		},
		{
			name: "override keeps position, new keys sorted",
			base: []string{"A=1", "B=2", "C=3"},
			vars: map[string]string{"Z": "z", "B": "b", "Y": "y"},
			want: []string{"A=1", "B=b", "C=3", "Y=y", "Z=z"},
		},
		{
			name: "case sensitive keeps both",
			base: []string{"Path=/bin"},
			vars: map[string]string{"PATH": "/usr/bin"},
			want: []string{"Path=/bin", "PATH=/usr/bin"},
		},
		{
			name:     "case insensitive replaces, override name wins",
			base:     []string{"Path=C:\\Windows", "TEMP=x"},
			vars:     map[string]string{"PATH": "D:\\bin"},
			foldCase: true,
			want:     []string{"PATH=D:\\bin", "TEMP=x"},
		},
		{
			name:     "duplicate in base keeps the first",
			base:     []string{"Path=a", "PATH=b"},
			foldCase: true,
			want:     []string{"Path=a"},
		},
		{
			name:     "hidden drive entries are kept",
			base:     []string{"=C:=C:\\dir", "=D:=D:\\x"},
			vars:     map[string]string{"A": "1"},
			foldCase: true,
			want:     []string{"=C:=C:\\dir", "=D:=D:\\x", "A=1"},
		},
		{
			name: "empty value",
			base: []string{"A=1"},
			vars: map[string]string{"A": ""},
			want: []string{"A="},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeEnv(tt.base, tt.vars, tt.foldCase)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnvKey(t *testing.T) {
	for kv, want := range map[string]string{
		"A=1":         "A",
		"A=":          "A",
		"A=b=c":       "A",
		"=C:=C:\\dir": "=C:",
		"NOVALUE":     "NOVALUE",
		"":            "",
	} {
		if got := envKey(kv); got != want {
			t.Errorf("envKey(%q) = %q, want %q", kv, got, want)
		}
	}
}

func TestLookupEnv(t *testing.T) {
	env := []string{"Path=a", "B=", "BROKEN"}
	if got := lookupEnv(env, "PATH", true); got != "a" {
		t.Errorf("fold: %q", got)
	}
	if got := lookupEnv(env, "PATH", false); got != "" {
		t.Errorf("no fold: %q", got)
	}
	if got := lookupEnv(env, "BROKEN", false); got != "" {
		t.Errorf("entry without '=': %q", got)
	}
}

func TestEnviron(t *testing.T) {
	t.Setenv("DSTATE_PROC_TEST", "inherited")
	vars := map[string]string{"DSTATE_PROC_OVERRIDE": "x"}

	got := Environ(true, vars)
	if v := lookupEnv(got, "DSTATE_PROC_TEST", false); v != "inherited" {
		t.Errorf("inherited variable = %q", v)
	}
	if v := lookupEnv(got, "DSTATE_PROC_OVERRIDE", false); v != "x" {
		t.Errorf("override = %q", v)
	}
	if len(got) < len(os.Environ()) {
		t.Errorf("lost variables: %d < %d", len(got), len(os.Environ()))
	}

	if got := Environ(false, vars); !reflect.DeepEqual(got, []string{"DSTATE_PROC_OVERRIDE=x"}) {
		t.Errorf("without inheritance: %q", got)
	}
}

func TestEnvironCaseOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	got := Environ(true, map[string]string{"path": `C:\only`})
	n := 0
	for _, kv := range got {
		if strings.EqualFold(envKey(kv), "PATH") {
			n++
		}
	}
	if n != 1 || lookupEnv(got, "PATH", true) != `C:\only` {
		t.Fatalf("PATH entries = %d, value %q", n, lookupEnv(got, "PATH", true))
	}
}
