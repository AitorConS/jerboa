//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A token file that other users can read through its ACL is refused, as a
// mode of 0644 is on Unix, even when the access is inherited from a shared
// directory outside the profile. One in a directory closed to them is read.
func TestResolveSecretRefusesATokenOthersCanRead(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	token := openToUsers(t, shared) // inherits Users' access
	require.NoError(t, os.WriteFile(token, []byte("from-file\n"), 0o600))
	_, err := resolveSecret("", token, "")
	require.ErrorContains(t, err, "readable by other users")
	require.ErrorContains(t, err, "icacls")

	closed := filepath.Join(t.TempDir(), "closed")
	require.NoError(t, restrictDataDirs(closed, closed))
	own := filepath.Join(closed, "token")
	require.NoError(t, os.WriteFile(own, []byte("from-file\n"), 0o600))
	got, err := resolveSecret("", own, "")
	require.NoError(t, err)
	require.Equal(t, "from-file", got)
}
