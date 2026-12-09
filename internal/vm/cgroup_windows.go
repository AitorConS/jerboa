//go:build windows && amd64

package vm

import (
	"fmt"
	"os/exec"
)

// CgroupManager has nothing to manage on Windows: Spark VMs take no host CPU
// weight or memory limit (validateFCPlatform refuses both before a start).
type CgroupManager struct{}

func (c *CgroupManager) Remove() error { return nil }

func IsCgroupV2Available() bool { return false }

func releaseLimits(*VM) {}

func restoreLimits([]*VM) {}

func defaultPrepareLimits(*VM, *exec.Cmd) (func(), error) { return func() {}, nil }

func defaultApplyLimits(v *VM, _ int) error {
	if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
		return fmt.Errorf("host CPU weight and memory limits are not supported on Windows")
	}
	return nil
}
