package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The kernel handed to Spark is the file itself, not a link to it: Spark
// refuses to copy a kernel that is not a regular file into a snapshot.
func TestResolveKernelPathFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "jerboa-kernel-0.2.0-x86_64.boot")
	require.NoError(t, os.WriteFile(real, []byte("kernel"), 0o600))
	link := filepath.Join(dir, "jkernel-x86_64.boot")
	if err := os.Symlink(filepath.Base(real), link); err != nil {
		t.Skipf("symbolic links: %v", err)
	}
	want, err := filepath.EvalSymlinks(real)
	require.NoError(t, err)
	require.Equal(t, want, resolveKernelPath(link))
	require.Equal(t, want, resolveKernelPath(want))
	missing := filepath.Join(dir, "missing")
	require.Equal(t, missing, resolveKernelPath(missing))
}
