package vm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The kernel handed to Spark is the file itself, not a link to it, and the
// link is followed again on every boot: retargeting it to a new kernel and
// removing the old one while jerboad runs must not break the next boot.
func TestResolveKernelLinkFollowsTheCurrentTarget(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "jerboa-kernel-0.1.0-x86_64.boot")
	require.NoError(t, os.WriteFile(old, []byte("kernel"), 0o600))
	link := filepath.Join(dir, "jkernel-x86_64.boot")
	if err := os.Symlink(filepath.Base(old), link); err != nil {
		t.Skipf("symbolic links: %v", err)
	}
	want, err := filepath.EvalSymlinks(old)
	require.NoError(t, err)
	require.Equal(t, want, resolveKernelLink(link))
	require.Equal(t, want, resolveKernelLink(want))

	next := filepath.Join(dir, "jerboa-kernel-0.2.0-x86_64.boot")
	require.NoError(t, os.WriteFile(next, []byte("kernel 2"), 0o600))
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(filepath.Base(next), link))
	require.NoError(t, os.Remove(old))
	want, err = filepath.EvalSymlinks(next)
	require.NoError(t, err)
	require.Equal(t, want, resolveKernelLink(link))

	missing := filepath.Join(dir, "missing")
	require.Equal(t, missing, resolveKernelLink(missing))
}
