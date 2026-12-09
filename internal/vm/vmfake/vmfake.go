//go:build linux || (darwin && arm64) || (windows && amd64)

// Package vmfake builds a VM manager whose Spark is vmtest's fake, for tests
// of the code above the manager: the API server, the CLI, the dashboard.
package vmfake

import (
	"testing"

	"github.com/AitorConS/jerboa/internal/snapshot"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/vm/vmtest"
)

// Manager returns a Spark manager whose VMM is vmtest's fake in mode (see
// vmtest.Command), with the Rust kernel at a fake path, and boot disks and
// a snapshot store, as jerboad always opens one, in directories of the
// test's own.
func Manager(t testing.TB, mode string, opts ...vm.FCOption) *vm.FirecrackerManager {
	t.Helper()
	kernel, err := vmtest.WriteKernel(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.Open(t.TempDir(), snapshot.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	base := []vm.FCOption{
		vm.WithFCCommandFunc(vmtest.Command(mode)), vm.WithFCJerboaKernel(kernel),
		vm.WithFCDiskDir(t.TempDir()), vm.WithFCSnapshotStore(snaps),
	}
	return vm.NewFirecrackerManager("fake-spark", "", append(base, opts...)...)
}
