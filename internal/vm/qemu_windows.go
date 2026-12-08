//go:build windows && amd64

package vm

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
)

// errQEMUWindows is every QEMU operation on Windows, where VMs run on Spark
// over the Windows Hypervisor Platform only.
var errQEMUWindows = errors.New("QEMU is not supported on Windows; VMs run on Spark (Windows Hypervisor Platform)")

func DefaultQEMUBinary() string { return "qemu-system-x86_64.exe" }

func (m *QEMUManager) initGuestEgress() {}

func (m *QEMUManager) prepareHostVM(*VM) (func(), error) { return nil, errQEMUWindows }

func (m *QEMUManager) RestoreHostRuntime(context.Context) error { return nil }

// buildNativeCmd is never reached: Start fails in prepareHostVM first. It
// returns a command that cannot start rather than nil.
func (m *QEMUManager) buildNativeCmd(ctx context.Context, _ Config, _ string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, m.qemuBin) //nolint:gosec // never started: cmd.Err is set
	cmd.Err = errQEMUWindows
	return cmd
}

// validateHostConfig checks what a Windows host can run: x86_64 images of
// the Rust kernel on Spark.
func validateHostConfig(cfg Config, kernel string) error {
	if cfg.EmulateX86 {
		return fmt.Errorf("--emulate-x86 is not available on Windows")
	}
	if cfg.Architecture != "" && cfg.Architecture != "amd64" && cfg.Architecture != "x86_64" {
		return fmt.Errorf("an image for %s does not run on Windows, which runs x86_64 images", cfg.Architecture)
	}
	if cfg.DiskIOEngine == DiskIOEngineAsync {
		return fmt.Errorf("disk I/O engine async uses Linux io_uring and is not available on Windows")
	}
	if h := cfg.HealthCheck; h != nil {
		if (h.Type != "tcp" && h.Type != "http") || h.Port < 0 || h.Port > 65535 || h.Interval < 0 || h.Timeout < 0 || h.Retries < 0 {
			return fmt.Errorf("invalid native health check")
		}
		if h.Port == 0 && len(cfg.PortMaps) == 0 {
			return fmt.Errorf("health check requires a guest port")
		}
	}
	for _, pm := range cfg.PortMaps {
		if pm.BindAddr != "" && (net.ParseIP(pm.BindAddr) == nil || strings.Contains(pm.BindAddr, ":")) {
			return fmt.Errorf("port bindings on Windows require an IPv4 address")
		}
	}
	if info, err := os.Stat(kernel); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("jerboa kernel missing at %s; start jerboad with --jerboa-kernel PATH", kernel)
	}
	k, err := elf.Open(kernel)
	if err != nil {
		return fmt.Errorf("invalid jerboa kernel: %w", err)
	}
	defer k.Close()
	if k.Machine != elf.EM_X86_64 {
		return fmt.Errorf("the kernel must be x86_64 on Windows, got %s", k.Machine)
	}
	return nil
}
