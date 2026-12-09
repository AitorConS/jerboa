//go:build linux

package daemonfile

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm/vmfake"
)

// A real daemon API server is healthy; a socket nobody serves is not.
func TestHealthy_RealServer(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vmfake.Manager(t, "block")
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "test")
	require.NoError(t, err)

	ctx := t.Context()
	go func() { _ = srv.Serve(ctx) }()

	require.Eventually(t, func() bool {
		return Healthy(ctx, socketPath, "")
	}, 2*time.Second, 20*time.Millisecond)

	require.False(t, Healthy(ctx, filepath.Join(t.TempDir(), "absent.sock"), ""))
}
