//go:build windows

package image

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileIdentityOnWindowsSeesARewriteWithItsTimesPutBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(path, []byte("original contents"), 0o644))
	before, ok := fileIdentity(path)
	require.True(t, ok, "the temp volume keeps a USN journal")
	again, ok := fileIdentity(path)
	require.True(t, ok)
	require.Equal(t, before, again, "an untouched file keeps its identity")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("tampered contents"), 0o644))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	after, ok := fileIdentity(path)
	require.True(t, ok)
	require.Equal(t, before.Size, after.Size)
	require.Equal(t, before.ModNs, after.ModNs, "the times were put back")
	require.NotEqual(t, before, after, "the USN still gives the rewrite away")
}
