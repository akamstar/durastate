package proc

import (
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errJobClosed = errors.New("job closed")

// job is a Job Object holding one instance and all its descendants. With
// KILL_ON_JOB_CLOSE, the OS kills the tree when the last handle closes,
// including when the daemon dies (ADR 0001).
type job struct {
	mu     sync.RWMutex // guards h against use after close
	h      windows.Handle
	closed bool
}

func newJob() (*job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &job{h: h}, nil
}

func (j *job) use(f func(h windows.Handle) error) error {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.closed {
		return errJobClosed
	}
	return f(j.h)
}

// adopt assigns a process created suspended to the job, then resumes it.
// On failure the process is terminated: it never runs outside its job.
func (j *job) adopt(pid int) error {
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|
		windows.PROCESS_SUSPEND_RESUME, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("OpenProcess: %w", err)
	}
	defer func() { _ = windows.CloseHandle(ph) }()
	err = j.use(func(h windows.Handle) error { return windows.AssignProcessToJobObject(h, ph) })
	if err != nil {
		_ = windows.TerminateProcess(ph, 1)
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	if err := ntResumeProcess(ph); err != nil {
		_ = windows.TerminateProcess(ph, 1)
		return err
	}
	return nil
}

func (j *job) terminate() error {
	return j.use(func(h windows.Handle) error { return windows.TerminateJobObject(h, 1) })
}

func (j *job) accounting() (jobAccounting, error) {
	var a jobAccounting
	err := j.use(func(h windows.Handle) error {
		return windows.QueryInformationJobObject(h, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&a)), uint32(unsafe.Sizeof(a)), nil)
	})
	return a, err
}

// pids lists the processes currently in the job.
func (j *job) pids() ([]uint32, error) {
	const ptr = int(unsafe.Sizeof(uintptr(0)))
	n := 64
	for {
		// struct { DWORD assigned; DWORD inList; ULONG_PTR ids[n]; }
		buf := make([]byte, 8+n*ptr)
		err := j.use(func(h windows.Handle) error {
			return windows.QueryInformationJobObject(h, windows.JobObjectBasicProcessIdList,
				uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf)), nil)
		})
		if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
			return nil, err
		}
		assigned := *(*uint32)(unsafe.Pointer(&buf[0]))
		inList := *(*uint32)(unsafe.Pointer(&buf[4]))
		if err == nil && inList == assigned {
			ids := make([]uint32, inList)
			for i := range ids {
				ids[i] = uint32(*(*uintptr)(unsafe.Pointer(&buf[8+i*ptr])))
			}
			return ids, nil
		}
		n = int(assigned) + 16
	}
}

func (j *job) stats() (Stats, error) {
	a, err := j.accounting()
	if err != nil {
		return Stats{}, err
	}
	s := Stats{
		CPU:       time.Duration(a.TotalUserTime+a.TotalKernelTime) * 100, // 100 ns units
		Processes: int(a.ActiveProcesses),
	}
	pids, err := j.pids()
	if err != nil {
		return s, err
	}
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue // exited meanwhile
		}
		if m, err := getProcessMemoryInfo(h); err == nil {
			s.Memory += uint64(m.WorkingSetSize)
		}
		_ = windows.CloseHandle(h)
	}
	return s, nil
}

func (j *job) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	return windows.CloseHandle(j.h)
}
