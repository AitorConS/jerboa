//go:build windows && amd64

package vm

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

const hostStatsSource = "windows"

var (
	modkernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procK32GetProcessMemInfo = modkernel32.NewProc("K32GetProcessMemoryInfo")
	procGetProcessIoCounters = modkernel32.NewProc("GetProcessIoCounters")
)

// processMemoryCounters is PROCESS_MEMORY_COUNTERS.
type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// filetimeMicros converts a FILETIME (100 ns since 1601) to microseconds
// since the Unix epoch, the unit hostUsage.start is compared in.
func filetimeMicros(t windows.Filetime) uint64 {
	const epochDelta = 116444736000000000 // 1601 to 1970 in 100 ns units
	v := uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime)
	if v < epochDelta {
		return 0
	}
	return (v - epochDelta) / 10
}

func filetimeNanos(t windows.Filetime) uint64 {
	return (uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime)) * 100
}

// readHostUsage samples one process: CPU time, creation time, working set
// and bytes read and written.
func readHostUsage(pid int) (hostUsage, error) {
	u := hostUsage{pid: pid}
	ppid, err := parentPID(pid)
	if err != nil {
		return u, err
	}
	u.ppid = ppid
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return u, fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only query handle
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return u, fmt.Errorf("process times %d: %w", pid, err)
	}
	u.start = filetimeMicros(created)
	u.cpuNS = filetimeNanos(kernel) + filetimeNanos(user)
	mem := processMemoryCounters{cb: uint32(unsafe.Sizeof(processMemoryCounters{}))}
	if r, _, _ := procK32GetProcessMemInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&mem)), uintptr(mem.cb)); r != 0 {
		u.rss = int64(mem.workingSetSize) //nolint:gosec // a working set fits in int64
	}
	var io windows.IO_COUNTERS
	if r, _, _ := procGetProcessIoCounters.Call(uintptr(h), uintptr(unsafe.Pointer(&io))); r != 0 {
		u.disk = int64(io.ReadTransferCount + io.WriteTransferCount) //nolint:gosec // byte counters fit in int64
	}
	return u, nil
}

// listHostChildren lists the processes whose parent is pid.
func listHostChildren(pid int) ([]int, error) {
	var out []int
	err := walkProcesses(func(e *windows.ProcessEntry32) {
		if int(e.ParentProcessID) == pid && int(e.ProcessID) != pid {
			out = append(out, int(e.ProcessID))
		}
	})
	return out, err
}

func parentPID(pid int) (int, error) {
	ppid := -1
	err := walkProcesses(func(e *windows.ProcessEntry32) {
		if int(e.ProcessID) == pid {
			ppid = int(e.ParentProcessID)
		}
	})
	if err == nil && ppid < 0 {
		err = fmt.Errorf("process %d not found", pid)
	}
	return ppid, err
}

func walkProcesses(fn func(*windows.ProcessEntry32)) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap) //nolint:errcheck // snapshot handle
	e := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		fn(&e)
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil
	}
	return fmt.Errorf("walk processes: %w", err)
}
