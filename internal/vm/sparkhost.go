//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"runtime"
)

// cKernelBoots reports whether this host's VMM boots the C kernel. Spark
// offers it a machine only on the Hypervisor framework of macOS; on KVM and
// the Windows Hypervisor Platform it offers only the v1 profile, which the C
// kernel does not boot, so those hosts run images of the Rust kernel only.
const cKernelBoots = runtime.GOOS == "darwin"

// errCKernelUnsupported explains why a C kernel image does not run here and
// how to get one that does.
func errCKernelUnsupported() error {
	return fmt.Errorf("the image is for the C kernel, which Spark does not boot on this host; rebuild it with `jerboa build --kernel jerboa`")
}
