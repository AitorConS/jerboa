//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"
)

// recoverGoroutine logs and swallows a panic in a background VM goroutine (a
// process monitor, adopt monitor, or network reconcile) so that one VM's
// teardown can never crash the whole daemon. Use as `defer recoverGoroutine(...)`
// at the top of such goroutines.
func recoverGoroutine(what, vmID string) {
	if r := recover(); r != nil {
		slog.Error("vm: recovered panic in background goroutine",
			"goroutine", what, "vm_id", vmID, "panic", r, "stack", string(debug.Stack()))
	}
}

// adoptPollInterval is how often a re-adopted VM's process is polled for exit.
const adoptPollInterval = 2 * time.Second

// recoverVM decides how to restore a VM the store recorded as running/starting.
//
// If its process survived the daemon — verified by PID liveness and ownership —
// the VM is re-adopted: its process handle is reattached so
// stop/signal keep working, and a goroutine polls for the process's eventual
// exit. Otherwise the VM is marked stopped and flagged as daemon-recovered
// (the historical behavior). A non-positive pid always takes the stopped path.
//
// It returns true when the in-memory state diverged from the store (the dead
// path) and must be persisted by the caller. The caller is responsible for
// calling Store.Save outside any restore lock to avoid a self-deadlock.
func recoverVM(s Store, v *VM, pid int) (needsSave bool) {
	if pid > 0 && processAlive(pid) && processOwnsVM(pid, v.ID) {
		p, _ := os.FindProcess(pid) // never returns an error on Unix
		v.State = StateRunning
		v.pid = pid
		v.proc = &osProcess{p: p}
		slog.Info("restore: re-adopted running vm", "vm_id", v.ID, "pid", pid)
		go adoptMonitor(s, v)
		return false
	}
	slog.Info("restore: marking vm as stopped (daemon restart)", "vm_id", v.ID)
	v.State = StateStopped
	now := time.Now()
	v.StoppedAt = &now
	v.DaemonRecovered = true
	close(v.done)
	removeVMRuntimeFiles(v.ID)
	return true
}

// removeVMRuntimeFiles removes what the supervisor of a VM known to be dead
// left behind: its API socket and its config dir, which holds the guest's
// environment. VM IDs have a fixed length, so the pattern matches no other
// VM's dir.
func removeVMRuntimeFiles(id string) {
	_ = os.Remove(nativeFCSocketPath(id))
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), "jerboa-fc-"+id+"-*"))
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

// adoptMonitor watches a re-adopted VM's process and transitions it to stopped
// once the process exits. It replaces the normal
// exec.Cmd-based monitor, which is unavailable for a process the daemon did not
// fork itself; automatic restart policies do not apply to adopted VMs.
func adoptMonitor(s Store, v *VM) {
	defer recoverGoroutine("adopt monitor", v.ID)
	for {
		time.Sleep(adoptPollInterval)
		v.mu.RLock()
		pid := v.pid
		v.mu.RUnlock()
		if processAlive(pid) {
			continue
		}
		v.mu.RLock()
		cleanup := v.hostCleanup
		v.mu.RUnlock()
		if cleanup != nil {
			cleanup()
		}
		releaseLimits(v)
		removeVMRuntimeFiles(v.ID)
		if err := v.transition(StateStopped); err != nil {
			slog.Debug("adopt monitor: transition to stopped", "vm_id", v.ID, "err", err)
		}
		_ = s.Save(v)
		return
	}
}
