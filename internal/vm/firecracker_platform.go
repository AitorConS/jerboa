//go:build linux

package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

// Linux uses the upstream Firecracker command, config and process lifecycle.
func platformInitFC(_ *FirecrackerManager) {}
func (m *FirecrackerManager) preflightFCConfig(_ context.Context, _ Config, _ string) error {
	return nil
}
func (m *FirecrackerManager) explainFCStart(_ context.Context, _ string, err error) error { return err }

func (m *FirecrackerManager) validateFCPlatform(cfg Config) error { return validateDiskIOHost(cfg) }
func (m *FirecrackerManager) writeNativeFCConfig(_ string, _ Config, _ string) (string, error) {
	panic("Spark config is only available on macOS")
}
func cleanupFCConfig(path string)                               { _ = os.Remove(path) }
func prepareNativeFCHealth(_ *VM)                               {}
func awaitFCReady(_ context.Context, _ string, _ *fcExit) error { return nil }
func waitFCProcess(_ *exec.Cmd, exit *fcExit, _ string) error {
	<-exit.done
	if exit.err != nil {
		return fmt.Errorf("wait for "+vmmName+": %w", exit.err)
	}
	return nil
}

func (m *FirecrackerManager) prepareFCHost(_ *VM) (func(), error) { return nil, nil }

func WithFCGuestDNS(fn func([]byte, string) ([]byte, error)) FCOption {
	return func(m *FirecrackerManager) { m.guestDNS = fn }
}
func (m *FirecrackerManager) GuestDNSUpstream() (string, error) { return "", nil }

// RestoreHostRuntime gives the VMs re-adopted from the previous daemon back
// what lived in that daemon's process: see restoreAdopted.
func (m *FirecrackerManager) RestoreHostRuntime(ctx context.Context) error {
	restoreAdopted(ctx, m.store.List(), m.hchecker, func(id string) []string {
		return []string{m.vmSockPath(id), fcVsockPath(id), fcConfigPath(id), m.vmmLogPath(id), m.rootfsPath(id)}
	})
	return nil
}

// validateImageKernel accepts the Rust kernel on x86_64 when the daemon was
// given it: the kernel finds its devices on Firecracker's PCI bus and
// reaches the daemon's control channel over vsock. Firecracker's ARM64
// machine loads a Linux Image, takes message-signaled interrupts through
// an ITS and has a 16550 for a console, none of which the kernel has.
func (m *FirecrackerManager) validateImageKernel() error {
	if runtime.GOARCH != "amd64" {
		return errKernelNeedsSpark("Firecracker on ARM64")
	}
	if m.jerboaKernel == "" {
		return fmt.Errorf("the image is for the jerboa kernel and this daemon has none; start jerboad with --jerboa-kernel PATH")
	}
	if info, err := os.Stat(m.jerboaKernel); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the image is for the jerboa kernel, which is not at %s", m.jerboaKernel)
	}
	return nil
}
