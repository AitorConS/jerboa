//go:build windows && amd64

package vm

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// stillActive is the exit code GetExitCodeProcess reports for a live process.
const stillActive = 259

// processAlive reports whether a process with the given PID currently exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// A process that exists but belongs to someone else.
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only query handle
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// terminatePID ends a process this daemon does not parent. Windows cannot
// deliver SIGTERM to a process without a console: what this daemon ends this
// way is a Spark supervisor, which has nothing to save once its guest is gone
// or is being discarded.
func terminatePID(pid int) { killPID(pid) }

// killPID ends a process this daemon does not parent.
func killPID(pid int) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h) //nolint:errcheck // terminate-only handle
	_ = windows.TerminateProcess(h, 1)
}

// terminateProcess ends a child. Windows has no SIGTERM: the children it is
// used for are Spark supervisors whose guest has exited or is being rolled
// back, and a guest that is still running is stopped through the Spark API
// (Shutdown, which reaches the program as SIGTERM on its control channel)
// before this is reached.
func terminateProcess(p *os.Process) error {
	if err := p.Kill(); err != nil {
		return fmt.Errorf("terminate process %d: %w", p.Pid, err)
	}
	return nil
}

// signal delivers sig to a VMM process. Only termination exists on Windows;
// it ends the process, as terminateProcess does.
func (o *osProcess) signal(sig os.Signal) error {
	switch sig {
	case syscall.SIGTERM, syscall.SIGINT, syscall.SIGKILL, os.Kill, os.Interrupt:
		if err := o.p.Kill(); err != nil {
			return fmt.Errorf("signal process %d (%v): %w", o.p.Pid, sig, ended(o.p, err))
		}
		return nil
	}
	return fmt.Errorf("signal process %d (%v): not supported on Windows", o.p.Pid, sig)
}

// runtimeDirOwner reports nothing on Windows: the runtime directory is under
// the per-user %TEMP%, whose ACL already keeps other users out.
func runtimeDirOwner(os.FileInfo) (uint32, bool) { return 0, false }

// ended returns the error of ending p, as os.ErrProcessDone when p had
// already exited. TerminateProcess refuses a process that has exited with
// ERROR_ACCESS_DENIED, not with a "no such process": a VM re-adopted after a
// daemon restart whose guest then ended by itself could not be stopped
// ("TerminateProcess: Access is denied"). The handle in p keeps the process
// object, so its PID cannot have been reused for another process.
func ended(p *os.Process, err error) error {
	if errors.Is(err, os.ErrProcessDone) || processAlive(p.Pid) {
		return err
	}
	return os.ErrProcessDone
}
