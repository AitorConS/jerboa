//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"runtime"
)

// ValidateImagePlatform runs before resource reservation or volume preparation.
func (m *FirecrackerManager) ValidateImagePlatform(architecture string, emulate bool) error {
	if architecture == "" || architecture == "x86_64" {
		architecture = "amd64"
	}
	if emulate {
		// Spark runs guests of the host's own architecture only.
		return fmt.Errorf("x86 emulation is not available: Spark runs %s images on this host; rebuild it with --platform linux/%s", runtime.GOARCH, runtime.GOARCH)
	}
	if architecture != runtime.GOARCH {
		return fmt.Errorf(vmmName+" on %s requires a %s image, got %s", runtime.GOOS, runtime.GOARCH, architecture)
	}
	return nil
}

// imageKernelJerboa mirrors image.KernelJerboa.
const imageKernelJerboa = "jerboa"

// ValidateImageKernel accepts the Rust kernel's images where the VMM can boot
// them. An empty kernel is the C kernel's: a VM created from such an image
// before the C kernel was removed is refused with what to do.
func (m *FirecrackerManager) ValidateImageKernel(kernel string) error {
	switch kernel {
	case "":
		return fmt.Errorf("the image is for the C kernel, which Jerboa no longer runs: rebuild it with this version of jerboa and run it again")
	case imageKernelJerboa:
		return m.validateImageKernel()
	default:
		return fmt.Errorf("the image is for an unknown kernel %q; update jerboa", kernel)
	}
}
