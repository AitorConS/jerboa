//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/snapshot"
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

// Spark says in --capabilities which interrupt controller VMs get, and
// refuses a snapshot on a GICv2 host (a Raspberry Pi 4 or 5, under Linux):
// the daemon refuses it first, naming the host, even for a VM it would
// otherwise snapshot.
func TestSnapshotRestoreRefusedOnAGICv2Host(t *testing.T) {
	for gic, refused := range map[string]bool{`"v2"`: true, `"v3"`: false, `null`: false} {
		t.Run(gic, func(t *testing.T) {
			snaps, err := snapshot.Open(filepath.Join(t.TempDir(), "snapshots"), snapshot.Limits{})
			require.NoError(t, err)
			// Not parallel: rustKernelSnapshots is shared by the package.
			rustKernelSnapshots = true
			t.Cleanup(func() { rustKernelSnapshots = false })
			t.Setenv("CAPS", `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"gic":`+gic+`}`)
			m := NewFirecrackerManager("spark", filepath.Join(t.TempDir(), "kernel"), WithFCSnapshotStore(snaps),
				WithFCCommandFunc(func(ctx context.Context, _ string, args ...string) *exec.Cmd {
					return exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `echo "$CAPS"`, "spark"}, args...)...)
				}))
			v, err := m.store.Create(Config{Memory: "256M", CPUs: 1, ImagePath: "/img", ImageKernel: imageKernelJerboa,
				NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24"})
			require.NoError(t, err)
			v.State = StateStopped
			close(v.done)

			err = m.SnapshotRestore(context.Background(), v.ID, "snap")
			require.Error(t, err)
			if refused {
				require.ErrorIs(t, err, ErrSnapshotUnsupported)
				assert.Contains(t, err.Error(), "GICv2")
			} else {
				// Past every refusal, the restore gets as far as looking
				// for the snapshot, which this store does not hold.
				require.NotErrorIs(t, err, ErrSnapshotUnsupported)
				require.ErrorIs(t, err, snapshot.ErrNotFound)
			}
		})
	}
}
