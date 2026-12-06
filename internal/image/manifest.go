package image

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// SchemaVersion is the schema of an image for the C kernel, which every
// daemon reads.
const SchemaVersion = 1

// SchemaKernel is the schema of an image that names the kernel it was built
// for. A daemon that knows only SchemaVersion refuses such an image rather
// than boot it with a kernel that cannot read its disk.
const SchemaKernel = 2

// The kernels an image can be built for.
const (
	// KernelC is the C kernel, the one every image before SchemaKernel
	// was built for. Its disk is TFS with a Nanos manifest.
	KernelC = ""
	// KernelJerboa is the Rust kernel. Its disk is a Burrow file system
	// with the manifest of jk-core beside the superblock, and its VMs take
	// their configuration on the control channel.
	KernelJerboa = "jerboa"
)

// Manifest describes a unikernel disk image.
type Manifest struct {
	Platform string          `json:"platform,omitempty"`
	Packages []pkg.Reference `json:"packages,omitempty"`
	// Architecture is the guest ISA. Empty legacy manifests are x86_64.
	Architecture string `json:"architecture,omitempty"`
	// SchemaVersion is SchemaVersion (1) for the C kernel and SchemaKernel
	// (2) for an image that names its Kernel.
	SchemaVersion int `json:"schemaVersion"`
	// Kernel is the kernel the image was built for and boots with:
	// KernelC (empty) or KernelJerboa.
	Kernel string `json:"kernel,omitempty"`
	// Name is the image name (e.g. "hello").
	Name string `json:"name"`
	// Tag is the image tag (e.g. "latest").
	Tag string `json:"tag"`
	// Created is the build timestamp.
	Created time.Time `json:"created"`
	// Config holds default VM parameters.
	Config Config `json:"config"`
	// DiskDigest is the sha256 digest of the raw disk image ("sha256:<hex>").
	DiskDigest string `json:"diskDigest"`
	// DiskSize is the byte size of the raw disk image.
	DiskSize int64 `json:"diskSize"`
	// Layout is LayoutStandard (empty) or LayoutCompact.
	Layout string `json:"layout,omitempty"`
	// Recipe is the digest of the image recipe this tag was built from, which
	// a registry push uploads. Empty for images built without one.
	Recipe string `json:"recipe,omitempty"`
}

// Config holds default VM launch parameters for an image.
type Config struct {
	// Memory is the default QEMU memory string (e.g. "256M").
	Memory string `json:"memory"`
	// CPUs is the default number of virtual CPUs.
	CPUs int `json:"cpus"`
	// Env is the list of environment variables passed to the application.
	Env []string `json:"env,omitempty"`
	// Ports holds default host:guest port-publish specs (from [run] ports in
	// unikernel.toml). They are applied at run time when the VM joins a network
	// and no -p flag is given, so an image can declare the ports it serves.
	Ports []string `json:"ports,omitempty"`
	// MinDiskSize is the boot disk size in bytes a VM gets at least (from
	// disk_size), so the program has free space to write. The stored image
	// holds only its contents; the private disk of each VM is extended to this
	// size when it starts, which costs nothing on a sparse file.
	MinDiskSize int64 `json:"min_disk_size,omitempty"`
}

// Ref returns the canonical name:tag reference string.
func (m Manifest) Ref() string {
	return m.Name + ":" + m.Tag
}

// Parse decodes and validates manifest JSON from data.
func Parse(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	if err := validate(m); err != nil {
		return Manifest{}, fmt.Errorf("parse manifest: %w", err)
	}
	return m, nil
}

// Marshal serializes m to JSON.
func Marshal(m Manifest) ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	return data, nil
}

// DigestSHA256 returns the sha256 digest string for data in "sha256:<hex>" form.
func DigestSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validate(m Manifest) error {
	if m.Architecture != "" && m.Architecture != "amd64" && m.Architecture != "x86_64" && m.Architecture != "arm64" {
		return fmt.Errorf("unsupported architecture %q", m.Architecture)
	}
	if m.Platform != "" {
		if err := pkg.ValidatePlatform(m.Platform); err != nil {
			return err
		}
		arch := m.Architecture
		if arch == "" || arch == "x86_64" {
			arch = "amd64"
		}
		if m.Platform != "linux/"+arch {
			return fmt.Errorf("contradictory platform and architecture")
		}
	}

	switch {
	case m.SchemaVersion == SchemaVersion && m.Kernel == KernelC:
	case m.SchemaVersion == SchemaKernel && m.Kernel == KernelJerboa:
		// The kernel loads the image's disk as its root file system: there
		// is no boot code and so no layout to choose.
		if m.Layout != LayoutStandard {
			return fmt.Errorf("an image for the %s kernel has no layout, got %q", m.Kernel, m.Layout)
		}
	case m.SchemaVersion == SchemaKernel:
		return fmt.Errorf("unsupported kernel %q", m.Kernel)
	case m.SchemaVersion == SchemaVersion:
		return fmt.Errorf("schemaVersion %d names no kernel, got %q", SchemaVersion, m.Kernel)
	default:
		return fmt.Errorf("unsupported schemaVersion %d (want %d or %d)", m.SchemaVersion, SchemaVersion, SchemaKernel)
	}
	if m.Name == "" {
		return fmt.Errorf("name is required")
	}
	if m.Tag == "" {
		return fmt.Errorf("tag is required")
	}
	if m.DiskDigest == "" {
		return fmt.Errorf("diskDigest is required")
	}
	if len(m.DiskDigest) < 8 || m.DiskDigest[:7] != "sha256:" {
		return fmt.Errorf("diskDigest must start with sha256")
	}
	if m.DiskSize <= 0 {
		return fmt.Errorf("diskSize must be positive")
	}
	if m.Layout != LayoutStandard && m.Layout != LayoutCompact {
		return fmt.Errorf("unsupported layout %q", m.Layout)
	}
	return nil
}
