package proc

// Win32 calls missing from golang.org/x/sys/windows. All of them exist on
// Windows Server 2012 R2 (ADR 0007).

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")
	ntdll    = windows.NewLazySystemDLL("ntdll.dll")

	procAllocConsole            = kernel32.NewProc("AllocConsole")
	procGetConsoleWindow        = kernel32.NewProc("GetConsoleWindow")
	procK32GetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo") // Windows 7+
	procShowWindow              = user32.NewProc("ShowWindow")
	procNtResumeProcess         = ntdll.NewProc("NtResumeProcess") // undocumented, XP+
)

const swHide = 0

func allocConsole() error {
	if r, _, err := procAllocConsole.Call(); r == 0 {
		return err
	}
	return nil
}

func getConsoleWindow() uintptr {
	r, _, _ := procGetConsoleWindow.Call()
	return r
}

func showWindow(hwnd uintptr, cmd int) {
	_, _, _ = procShowWindow.Call(hwnd, uintptr(cmd))
}

// ntResumeProcess resumes every thread of a process created suspended.
func ntResumeProcess(h windows.Handle) error {
	if st, _, _ := procNtResumeProcess.Call(uintptr(h)); st != 0 {
		return fmt.Errorf("NtResumeProcess: NTSTATUS 0x%x", st)
	}
	return nil
}

// processMemoryCounters is PROCESS_MEMORY_COUNTERS_EX.
type processMemoryCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

func getProcessMemoryInfo(h windows.Handle) (processMemoryCounters, error) {
	var c processMemoryCounters
	c.Cb = uint32(unsafe.Sizeof(c))
	if r, _, err := procK32GetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.Cb)); r == 0 {
		return c, err
	}
	return c, nil
}

// jobAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}
