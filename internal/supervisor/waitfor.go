package supervisor

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Timeouts of a single wait_for check.
const (
	dialTimeout = time.Second
	httpTimeout = 2 * time.Second
)

// NewChecker returns the checker of wait_for targets: tcp://host:port
// (a connection succeeds), http(s)://url (a 2xx or 3xx answer, redirects
// not followed) and winsvc://Name (the Windows service is running).
func NewChecker() Checker {
	return netChecker{client: &http.Client{
		Timeout: httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

type netChecker struct {
	client *http.Client
}

func (c netChecker) Check(ctx context.Context, target string) error {
	scheme, rest, ok := strings.Cut(target, "://")
	if !ok {
		return fmt.Errorf("invalid target %q", target)
	}
	switch scheme {
	case "tcp":
		d := net.Dialer{Timeout: dialTimeout}
		conn, err := d.DialContext(ctx, "tcp", rest)
		if err != nil {
			return err
		}
		return conn.Close()
	case "http", "https":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 400 {
			return fmt.Errorf("HTTP status %d", resp.StatusCode)
		}
		return nil
	case "winsvc":
		return checkWinService(rest)
	}
	return fmt.Errorf("unsupported scheme %q", scheme)
}
