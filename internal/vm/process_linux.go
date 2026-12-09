package vm

import (
	"bytes"
	"fmt"
	"os"
)

// processOwnsVM reports whether the live process pid is the Spark supervisor
// of vmID, started with the VM's own API socket.
func processOwnsVM(pid int, vmID string) bool { return processIsNativeFCSupervisor(pid, vmID) }

func processIsNativeFCSupervisor(pid int, vmID string) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	return cmdlineOwnsVM(data, nativeFCSocketPath(vmID))
}

// cmdlineOwnsVM reports whether cmdline, the NUL-separated arguments of a
// process as /proc/<pid>/cmdline holds them, is that of the Spark supervisor
// whose API socket is sock (the argument after --api-sock). The socket is
// named after the VM, so a process that took the PID of a VMM that died does
// not match.
func cmdlineOwnsVM(cmdline []byte, sock string) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	for i, arg := range args {
		if sock != "" && string(arg) == "--api-sock" && i+1 < len(args) && string(args[i+1]) == sock {
			return true
		}
	}
	return false
}
