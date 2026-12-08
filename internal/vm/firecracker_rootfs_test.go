//go:build linux

package vm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPrepareBootDiskIndependentCopy verifies prepareBootDisk produces a
// byte-identical but independent file: writing to the destination must not
// affect the source. This is the property that lets several Firecracker VMs
// share a base image safely.
func TestPrepareBootDiskIndependentCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "base.img")
	dst := filepath.Join(dir, "vm-rootfs.img")
	want := []byte("unikernel base image contents")
	require.NoError(t, os.WriteFile(src, want, 0o600))

	require.NoError(t, prepareBootDisk(dst, src, "", 0, nil))

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, want, got)

	// Mutating the copy must leave the base pristine.
	require.NoError(t, os.WriteFile(dst, []byte("guest writes"), 0o600))
	base, err := os.ReadFile(src)
	require.NoError(t, err)
	require.Equal(t, want, base, "base image must not change when the copy is written")
}
