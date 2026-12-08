//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"runtime"
)

// sparkHost is a host whose microVM backend is Spark (macOS on HVF, Windows
// on WHP) rather than Firecracker: networks are userspace switches, published
// ports are served by the VMM's own user-mode network, and the VMM is an API
// supervisor that outlives its guest.
const sparkHost = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// cKernelBoots reports whether this host's microVM backend boots the C
// kernel. Spark on WHP offers only the v1 machine profile, which the C kernel
// does not boot: Windows runs images of the Rust kernel only.
const cKernelBoots = runtime.GOOS != "windows"

// errCKernelUnsupported explains why a C kernel image does not run here and
// how to get one that does.
func errCKernelUnsupported() error {
	return fmt.Errorf("the image is for the C kernel, which does not boot on the Windows Hypervisor Platform; rebuild it with `jerboa build --kernel jerboa`")
}
