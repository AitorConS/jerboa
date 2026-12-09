//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"debug/elf"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
)

// validateHostConfig rejects what Spark cannot run on this host before
// anything is set up for the VM: a guest of another architecture, settings
// Spark has no counterpart for, and a kernel that is missing or built for
// another machine.
func validateHostConfig(cfg Config, kernel string) error {
	if cfg.EmulateX86 {
		return fmt.Errorf("x86 emulation is not available: Spark runs %s guests on this host", runtime.GOARCH)
	}
	arch := cfg.Architecture
	if arch == "" || arch == "x86_64" {
		arch = "amd64"
	}
	if arch != runtime.GOARCH {
		return fmt.Errorf("an image for %s does not run on this %s host; rebuild it with --platform linux/%s", arch, runtime.GOARCH, runtime.GOARCH)
	}
	if cfg.DiskIOEngine == DiskIOEngineAsync {
		return fmt.Errorf("disk I/O engine async is not available with Spark, which runs block I/O on its own workers")
	}
	if cfg.CPUShares > 10000 || cfg.MemoryMax < 0 {
		return fmt.Errorf("invalid CPU weight or memory limit")
	}
	if h := cfg.HealthCheck; h != nil {
		if (h.Type != "tcp" && h.Type != "http") || h.Port < 0 || h.Port > 65535 || h.Interval < 0 || h.Timeout < 0 || h.Retries < 0 {
			return fmt.Errorf("invalid health check")
		}
		if h.Port == 0 && len(cfg.PortMaps) == 0 {
			return fmt.Errorf("health check requires a guest port")
		}
	}
	for _, pm := range cfg.PortMaps {
		if pm.BindAddr != "" && (net.ParseIP(pm.BindAddr) == nil || strings.Contains(pm.BindAddr, ":")) {
			return fmt.Errorf("port bindings require an IPv4 address")
		}
	}
	if info, err := os.Stat(kernel); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("kernel missing at %s; start jerboad with --jerboa-kernel PATH", kernel)
	}
	k, err := elf.Open(kernel)
	if err != nil {
		return fmt.Errorf("invalid kernel at %s: %w", kernel, err)
	}
	defer k.Close()
	want := elf.EM_X86_64
	if runtime.GOARCH == "arm64" {
		want = elf.EM_AARCH64
	}
	if k.Machine != want {
		return fmt.Errorf("the kernel at %s is for %s; this host needs one for %s", kernel, k.Machine, want)
	}
	return nil
}
