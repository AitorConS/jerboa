package apiserver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The daemon reports its version, and no kernel: the version of the Rust
// kernel is the release's. Clients fall back when the key is missing.
func TestDaemonVersionReportsTheVersion(t *testing.T) {
	s := &Server{version: "1.2.3"}
	got, rpcErr := s.handleDaemonVersion()
	require.Nil(t, rpcErr)
	require.Equal(t, map[string]string{"version": "1.2.3"}, got)
}
