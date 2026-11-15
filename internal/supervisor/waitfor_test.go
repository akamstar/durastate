package supervisor

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func check(t *testing.T, target string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return NewChecker().Check(ctx, target)
}

func TestCheckTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := check(t, "tcp://"+addr); err != nil {
		t.Fatalf("open port: %v", err)
	}
	_ = ln.Close()
	if err := check(t, "tcp://"+addr); err == nil {
		t.Fatal("closed port reported open")
	}
}

func TestCheckHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/down", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	mux.HandleFunc("/missing", http.NotFound)
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/down", http.StatusFound) // 3xx is ready, not followed
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tests := []struct {
		path string
		want string // error substring, empty when ready
	}{
		{"/ok", ""},
		{"/redirect", ""},
		{"/down", "HTTP status 503"},
		{"/missing", "HTTP status 404"},
	}
	for _, tt := range tests {
		err := check(t, srv.URL+tt.path)
		switch {
		case tt.want == "" && err != nil:
			t.Errorf("%s: %v", tt.path, err)
		case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
			t.Errorf("%s: err = %v, want %q", tt.path, err, tt.want)
		}
	}
}

func TestCheckHTTPSUntrusted(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshake is expected
	srv.StartTLS()
	defer srv.Close()
	if err := check(t, srv.URL); err == nil {
		t.Fatal("untrusted certificate accepted")
	}
}

func TestCheckHTTPCancelled(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := NewChecker().Check(ctx, srv.URL); err == nil {
		t.Fatal("hanging server reported ready")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("check ignored the context: %v", d)
	}
}

func TestCheckInvalid(t *testing.T) {
	for _, target := range []string{"localhost:80", "redis://localhost:6379", "http://[bad"} {
		if err := check(t, target); err == nil {
			t.Errorf("%q accepted", target)
		}
	}
}

func TestCheckWinService(t *testing.T) {
	err := check(t, "winsvc://EventLog")
	if runtime.GOOS != "windows" {
		if err == nil || !strings.Contains(err.Error(), "only supported on Windows") {
			t.Fatalf("err = %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("EventLog: %v", err)
	}
	if err := check(t, "winsvc://dstate-no-such-service"); err == nil {
		t.Fatal("missing service reported running")
	}
}

func TestDefaultChecker(t *testing.T) {
	if _, ok := (Deps{}).withDefaults().Checker.(netChecker); !ok {
		t.Fatal("default checker is not the network checker")
	}
}
