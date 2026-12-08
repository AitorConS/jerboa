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

// ValidateImageLayout accepts every layout: Spark always loads the kernel
// directly and only reads the root filesystem from the image.
func (m *FirecrackerManager) ValidateImageLayout(_ string, _ bool) error {
	return nil
}

// ValidateImageKernel accepts the C kernel's images, and the Rust kernel's
// where the VMM can boot them (validateImageKernel, per platform).
func (m *FirecrackerManager) ValidateImageKernel(kernel string) error {
	switch kernel {
	case "":
		if !cKernelBoots {
			return errCKernelUnsupported()
		}
		return nil
	case imageKernelJerboa:
		return m.validateImageKernel()
	default:
		return fmt.Errorf("the image is for an unknown kernel %q; update jerboa", kernel)
	}
}
