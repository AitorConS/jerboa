//go:build !linux && !darwin && !windows

package hypervisor

// unsupported: the daemon runs VMs on Linux, macOS and Windows only.
func unsupported() string { return "the daemon runs VMs on Linux, macOS and Windows" }
