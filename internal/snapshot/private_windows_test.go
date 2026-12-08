//go:build windows

package snapshot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenPrivateFileOnWindows(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, privateDir(dir))
	plain := filepath.Join(dir, "ram.bin")
	require.NoError(t, os.WriteFile(plain, []byte("x"), 0o600))
	f, err := openPrivateFile(plain)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// A second name for the file could be changed from outside the store.
	require.NoError(t, os.Link(plain, filepath.Join(dir, "other")))
	_, err = openPrivateFile(plain)
	require.Error(t, err)

	_, err = openPrivateFile(dir)
	require.Error(t, err)
	_, err = openPrivateFile(filepath.Join(dir, "missing"))
	require.Error(t, err)
	require.Error(t, privateDir(plain))
}
