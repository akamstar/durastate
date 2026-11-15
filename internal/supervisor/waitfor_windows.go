package supervisor

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// checkWinService reports whether a Windows service is running. It only
// needs read access, so it works without elevation.
func checkWinService(name string) error {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("OpenSCManager: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(m) }()
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	h, err := windows.OpenService(m, n, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return fmt.Errorf("service %s: %w", name, err)
	}
	defer func() { _ = windows.CloseServiceHandle(h) }()
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(h, &st); err != nil {
		return fmt.Errorf("service %s: %w", name, err)
	}
	if st.CurrentState != windows.SERVICE_RUNNING {
		return fmt.Errorf("service %s is %s", name, serviceStateName(st.CurrentState))
	}
	return nil
}

func serviceStateName(s uint32) string {
	switch s {
	case windows.SERVICE_STOPPED:
		return "stopped"
	case windows.SERVICE_START_PENDING:
		return "starting"
	case windows.SERVICE_STOP_PENDING:
		return "stopping"
	case windows.SERVICE_CONTINUE_PENDING:
		return "resuming"
	case windows.SERVICE_PAUSE_PENDING:
		return "pausing"
	case windows.SERVICE_PAUSED:
		return "paused"
	}
	return fmt.Sprintf("in state %d", s)
}
