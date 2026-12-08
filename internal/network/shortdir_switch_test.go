//go:build (darwin && arm64) || (windows && amd64)

package network

import (
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// shortDir is a directory for the switch's Unix sockets. Their paths are
// limited to 104 bytes on macOS and 108 on Windows, less than a test's own
// temporary directory often is.
func shortDir(t *testing.T) string {
	t.Helper()
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = ""
	}
	dir, err := os.MkdirTemp(base, "jnat")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
