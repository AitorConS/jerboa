package apiserver

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDaemonVersionReportsTheKernelOfItsToolset(t *testing.T) {
	dir := t.TempDir()
	s := &Server{version: "1.2.3"}
	s.SetKernelDir(dir)

	// A toolset without a marker (or a kernel named by path) has no version
	// to report, and the key stays out so the client can fall back.
	got, rpcErr := s.handleDaemonVersion()
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]string{"version": "1.2.3"}, got)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel-version.txt"), []byte("v0.2.5\n"), 0o600))
	got, rpcErr = s.handleDaemonVersion()
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]string{"version": "1.2.3", "kernel": "v0.2.5"}, got)

	// Read on every call: a kernel updated in place is reported as it is.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel-version.txt"), []byte("v0.2.6\n"), 0o600))
	got, _ = s.handleDaemonVersion()
	require.Equal(t, "v0.2.6", got.(map[string]string)["kernel"])
}
