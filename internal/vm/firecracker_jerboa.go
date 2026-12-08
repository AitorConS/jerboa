//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"os"
	"runtime"
	"time"
)

// fcControlPort is the vsock port the Rust kernel connects its control
// channel to on a machine without a console device, Firecracker's on
// Linux ("JKCT"). It must match CONTROL_PORT in the kernel's dev/vsock.rs.
const fcControlPort = 0x4a4b4354

// fcControlPath is where the daemon answers the control channel of VM id:
// Firecracker connects a guest's connection to port P of the host to its
// vsock socket's path followed by _P.
func fcControlPath(id string) string {
	return fmt.Sprintf("%s_%d", fcVsockPath(id), fcControlPort)
}

// fcHostsControl reports whether the daemon answers the control channel of
// a VM of cfg: an image of the Rust kernel on Linux. Spark answers its own
// on macOS.
func fcHostsControl(cfg Config) bool {
	return runtime.GOOS == "linux" && cfg.ImageKernel == imageKernelJerboa
}

// listenFCControl listens for the control channel of v before Firecracker
// starts, the guest connecting as it boots. Nil for a VM whose channel the
// daemon does not answer.
func (m *FirecrackerManager) listenFCControl(v *VM) (*controlHost, error) {
	if !fcHostsControl(v.Cfg) {
		return nil, nil
	}
	ctlCfg, err := jerboaControlConfig(v.Cfg)
	if err != nil {
		return nil, err
	}
	path := fcControlPath(v.ID)
	// A socket a killed daemon left behind.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale control socket: %w", err)
	}
	return listenControl(path, v.ID, ctlCfg, &v.logBuf)
}

// closeFCControl closes the control channel of v, if it has one, and
// returns the program's status the guest reported.
func closeFCControl(v *VM) (code int, known bool) {
	v.mu.Lock()
	control := v.control
	v.control = nil
	v.mu.Unlock()
	if control == nil {
		return 0, false
	}
	control.Close()
	_ = os.Remove(fcControlPath(v.ID))
	return controlExitCode(control)
}

// fcJerboaGrace is what the program is given to end after SIGTERM when the
// VM is stopped: less than outer, how long the stop waits for the VMM, so
// that the kernel settles the disks and powers off before it is killed.
func fcJerboaGrace(outer time.Duration) time.Duration {
	if outer > 20*time.Second {
		return outer - 10*time.Second
	}
	return outer / 2
}
