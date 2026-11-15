package proc

import "syscall"

// setPdeathsig kills the group leader when the daemon dies. Its own
// descendants are not covered (known limit of the minimal Unix support).
func setPdeathsig(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
