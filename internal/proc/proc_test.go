package proc

import (
	"errors"
	"testing"
)

func TestExitStatusString(t *testing.T) {
	for st, want := range map[ExitStatus]string{
		{Code: 0}:                        "exit code 0",
		{Code: 3}:                        "exit code 3",
		{Code: -1, Signal: "terminated"}: "signal: terminated",
	} {
		if got := st.String(); got != want {
			t.Errorf("%+v: %q, want %q", st, got, want)
		}
	}
}

func TestNotFoundError(t *testing.T) {
	err := error(&NotFoundError{Name: "php", Path: "/bin"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatal("not ErrNotFound")
	}
	if got := err.Error(); got != "executable not found: php (searched PATH=/bin)" {
		t.Errorf("message = %q", got)
	}
	if got := (&NotFoundError{Name: "./run"}).Error(); got != "executable not found: ./run" {
		t.Errorf("message = %q", got)
	}
}
