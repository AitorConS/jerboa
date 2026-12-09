//go:build linux || (darwin && arm64)

package vm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every refusal says why, the most specific reason first, before a VM is
// paused or stopped for nothing.
func TestSnapshotEligibleSaysWhy(t *testing.T) {
	rust := Config{NetworkName: "n", ImageKernel: imageKernelJerboa}
	cases := []struct {
		name string
		cfg  Config
		gic  string
		want string
	}{
		{"no network", Config{ImageKernel: imageKernelJerboa}, "v3", "named Jerboa network"},
		{"volumes", Config{NetworkName: "n", ImageKernel: imageKernelJerboa, Volumes: []VolumeMount{{DiskPath: "/d"}}}, "v3", "Jerboa volumes"},
		{"x86 emulation", Config{NetworkName: "n", ImageKernel: imageKernelJerboa, EmulateX86: true}, "v3", "x86 emulation"},
		// A VM recorded before the C kernel was removed: refused on every
		// host, whatever its interrupt controller.
		{"C kernel", Config{NetworkName: "n"}, "v3", "C kernel, which Jerboa no longer runs"},
		{"C kernel on GICv2", Config{NetworkName: "n"}, "v2", "C kernel"},
		// Spark refuses a snapshot on a GICv2 host; the daemon says so
		// first.
		{"GICv2 host", rust, "v2", "GICv2"},
		{"Rust kernel, GICv3", rust, "v3", "jerboa kernel"},
		{"Rust kernel, x86", rust, "", "jerboa kernel"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := snapshotEligible(tc.cfg, tc.gic)
			require.ErrorIs(t, err, ErrSnapshotUnsupported)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	assert.NotContains(t, snapshotEligible(rust, "v3").Error(), "GICv2")
}
