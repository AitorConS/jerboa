//go:build e2e && !windows

package e2e

import (
	"os/exec"
	"syscall"
)

// exeSuffix ends the name of an executable on this platform.
const exeSuffix = ""

// tempRoot is where a test's daemon gets its directory: /tmp, not the
// per-user temporary directory, whose paths on macOS are too long for a Unix
// socket.
func tempRoot() string { return "/tmp" }

// killPID ends a process the way a crash does.
func killPID(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// freezePID stops a process without ending it, as a terminal in scroll lock
// stops the program that writes to it.
func freezePID(pid int) error { return syscall.Kill(pid, syscall.SIGSTOP) }

// askDaemonToStop asks the daemon to shut down the way a service manager
// does.
func (e *env) askDaemonToStop() { _ = e.daemon.Process.Signal(syscall.SIGTERM) }

// processTable lists every process as "PID COMMAND LINE", one per line.
func processTable() ([]byte, error) {
	return exec.Command("ps", "-axww", "-o", "pid=,command=").Output() //nolint:wrapcheck // the caller treats any error as no process
}

// platformEnv is what the daemon and the CLI need besides HOME to keep
// everything in the test's home.
func platformEnv(string) []string { return nil }
