package vm

import "path/filepath"

// resolveKernelLink follows symbolic links to the kernel file itself: Spark
// copies the kernel into a snapshot and refuses one that is not a regular
// file, and scripts/rust-kernel.sh hands out jkernel-ARCH.boot as a link to
// the release asset. It runs for every boot, not once when jerboad starts, so
// a link retargeted to a new kernel while the daemon runs is followed by the
// next VM. A path that cannot be resolved is kept as given, for the boot to
// report.
func resolveKernelLink(p string) string {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return resolved
}
