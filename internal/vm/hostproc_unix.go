//go:build linux || (darwin && arm64)

package vm

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// processAlive reports whether a process with the given PID currently exists.
// Signal 0 performs an existence/permission check without delivering a signal.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// terminatePID asks a process this daemon does not parent to exit.
func terminatePID(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }

// killPID ends a process this daemon does not parent.
func killPID(pid int) { _ = syscall.Kill(pid, syscall.SIGKILL) }

// terminateProcess asks a child to exit (SIGTERM): a VMM supervisor whose
// guest is gone, or one being rolled back.
func terminateProcess(p *os.Process) error {
	if err := p.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("terminate process %d: %w", p.Pid, err)
	}
	return nil
}

func (o *osProcess) signal(sig os.Signal) error {
	if err := o.p.Signal(sig); err != nil {
		return fmt.Errorf("signal process %d (%v): %w", o.p.Pid, sig, err)
	}
	return nil
}

// runtimeDirOwner reports the owner of a runtime directory that is not this
// user's; ok is false when it is this user's.
func runtimeDirOwner(fi os.FileInfo) (uid uint32, foreign bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return st.Uid, true
	}
	return 0, false
}

// ended returns the error of ending p: Unix reports a process that is gone
// as os.ErrProcessDone already.
func ended(_ *os.Process, err error) error { return err }
