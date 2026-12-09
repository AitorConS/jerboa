//go:build linux || (darwin && arm64) || (windows && amd64)

package apiserver_test

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm/vmfake"
)

// An archive the daemon refuses part-way (here an entry that climbs out of
// the context) is answered with its reason while the client is still
// sending the rest. Without the daemon draining the stream first, Windows
// resets the connection and the client sees only "forcibly closed".
func TestImageBuild_BadArchiveIsRefusedWithItsReason(t *testing.T) {
	// Short: Unix socket paths are limited to about 104 bytes.
	dir, err := os.MkdirTemp("", "jbr")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "d.sock")

	store, err := image.NewStore(filepath.Join(dir, "images"))
	require.NoError(t, err)
	netStore, err := network.NewStore(filepath.Join(dir, "networks"))
	require.NoError(t, err)
	srv, err := apiserver.NewServer(vmfake.Manager(t, "block"), netStore, socketPath, nil, "")
	require.NoError(t, err)
	srv.SetImageStore(store)
	srv.EnableImageBuild(func(context.Context, string, string, string) *exec.Cmd {
		t.Error("a refused archive reached mkfs")
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-served })

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(socketPath, "")
		return dialErr == nil
	}, 5*time.Second, 10*time.Millisecond, "server did not start")
	t.Cleanup(func() { _ = client.Close() })

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}))
	_, err = tw.Write([]byte("x"))
	require.NoError(t, err)
	// More than the socket buffers hold, so the client is still writing when
	// the daemon answers.
	padding := bytes.Repeat([]byte("p"), 8<<20)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "padding", Mode: 0o644, Size: int64(len(padding)), Typeflag: tar.TypeReg}))
	_, err = tw.Write(padding)
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	for range 5 {
		_, err = client.ImageBuild(context.Background(), api.BuildParams{Name: "demo", Program: "padding"}, bytes.NewReader(buf.Bytes()))
		require.ErrorContains(t, err, "extract build context")
	}
}
