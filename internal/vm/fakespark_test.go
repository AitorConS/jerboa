//go:build linux || (darwin && arm64)

package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/vm/vmtest"
)

// fakeVMM returns a CommandFunc whose processes stand in for Spark; mode is
// one of vmtest.Command's.
func fakeVMM(mode string) CommandFunc { return vmtest.Command(mode) }

// fakeKernel writes a kernel file Spark's config check accepts for this
// host's architecture.
func fakeKernel(t *testing.T) string {
	t.Helper()
	path, err := vmtest.WriteKernel(t.TempDir())
	require.NoError(t, err)
	return path
}

// faultCfg is a minimal config Spark accepts on every host: an image of the
// Rust kernel for the host's architecture, whose file the boot disk is
// copied from.
func faultCfg(t *testing.T) Config {
	t.Helper()
	image := filepath.Join(t.TempDir(), "test.img")
	require.NoError(t, os.WriteFile(image, []byte("a root filesystem"), 0o600))
	return Config{ImagePath: image, Memory: "256M", ImageKernel: imageKernelJerboa, Architecture: runtime.GOARCH}
}

// newFakeSparkManager is a Spark manager whose VMM is fakeVMM-style cmd,
// with the Rust kernel at a fake path and boot disks in a private dir.
func newFakeSparkManager(t *testing.T, cmd CommandFunc, opts ...FCOption) *FirecrackerManager {
	t.Helper()
	base := []FCOption{WithFCCommandFunc(cmd), WithFCDiskDir(t.TempDir())}
	m := NewFirecrackerManager("fake-spark", fakeKernel(t), append(base, opts...)...)
	// The host cgroup tree is not the test's: a test of limits sets its own
	// prepareLimits and applyLimits.
	m.prepareLimits = func(*VM, *exec.Cmd) (func(), error) { return func() {}, nil }
	return m
}

// fakeManager is a Spark manager whose guests run until stopped (block) or
// exit 0 as soon as they start.
func fakeManager(t *testing.T, block bool) *FirecrackerManager {
	t.Helper()
	mode := "exit:0"
	if block {
		mode = "block"
	}
	return newFakeSparkManager(t, fakeVMM(mode))
}
