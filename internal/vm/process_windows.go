//go:build windows && amd64

package vm

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processOwnsVM verifies that the live process pid is the Spark supervisor of
// vmID, guarding against PID reuse: Windows runs no other VMM.
func processOwnsVM(pid int, vmID string) bool { return processIsNativeFCSupervisor(pid, vmID) }

// processIsNativeFCSupervisor reports whether pid was started with the API
// socket of vmID, which is unique per VM.
func processIsNativeFCSupervisor(pid int, vmID string) bool {
	line, err := processCommandLine(pid)
	if err != nil {
		return false
	}
	args, err := windows.DecomposeCommandLine(line)
	return err == nil && supervisorArgs(args, nativeFCSocketPath(vmID))
}

// findNativeFCSupervisor returns the pid of a live Spark supervisor of vmID,
// or 0 when there is none. It is for a VMM whose pid was never recorded: the
// API socket on its command line names the VM, as processOwnsVM checks.
func findNativeFCSupervisor(vmID string) int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap) //nolint:errcheck // read-only snapshot handle
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	self := uint32(os.Getpid())
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if entry.ProcessID != 0 && entry.ProcessID != self && processIsNativeFCSupervisor(int(entry.ProcessID), vmID) {
			return int(entry.ProcessID)
		}
	}
	return 0
}

// supervisorArgs reports whether args name socket as the API socket.
func supervisorArgs(args []string, socket string) bool {
	i := slices.Index(args, "--api-sock")
	return i >= 0 && i+1 < len(args) && args[i+1] == socket
}

// processCommandLine reads the command line of another process of this user.
func processCommandLine(pid int) (string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only query handle
	// A command line is at most 32767 UTF-16 units; the buffer holds the
	// UNICODE_STRING header and that.
	buf := make([]byte, int(unsafe.Sizeof(windows.NTUnicodeString{}))+2*32768)
	var n uint32
	if err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation,
		unsafe.Pointer(&buf[0]), uint32(len(buf)), &n); err != nil {
		return "", fmt.Errorf("command line of process %d: %w", pid, err)
	}
	s := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
	if s.Buffer == nil {
		return "", errors.New("empty command line")
	}
	return s.String(), nil
}
