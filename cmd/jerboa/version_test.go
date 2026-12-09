package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// versionReleases points the release client at a local server that has
// published no channel, so `jerboa version` never reaches the network.
func versionReleases(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	t.Setenv("JERBOA_RELEASE_BASE", srv.URL)
}

func TestVersionShowsTheKernelAnOlderDaemonReports(t *testing.T) {
	// Daemons before the Rust kernel named the C kernel they booted.
	d := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.64.0", "kernel": "v0.2.5"}))
	fdIsolate(t)
	versionReleases(t)

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "daemon:      v0.64.0\n")
	assert.Contains(t, res.stdout, "kernel:      v0.2.5\n")
}

func TestVersionIgnoresALeftoverToolsetMarker(t *testing.T) {
	// ~/.jerboa/tools is no longer read: a marker left there by an older
	// install must not be reported as the kernel.
	d := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.65.0"}))
	home := fdIsolate(t)
	versionReleases(t)
	dir := filepath.Join(home, ".jerboa", "tools")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel-version.txt"), []byte("v0.2.4\n"), 0o600))

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "daemon:      v0.65.0\n")
	assert.NotContains(t, res.stdout, "kernel:")
}

func TestVersionWithoutDaemonPrintsOnlyTheCLI(t *testing.T) {
	fdIsolate(t)
	versionReleases(t)

	res := fdRunHere(t, "unix://"+filepath.Join(fdShortDir(t), "absent.sock"), "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "jerboa CLI:  ")
	assert.NotContains(t, res.stdout, "daemon:")
	assert.NotContains(t, res.stdout, "kernel:")
}

func TestVersionDoesNotWaitForADaemonThatNeverAnswers(t *testing.T) {
	d := fdNew(t).on("Daemon.Version", func(int, api.Request) fdReply { return fdReply{silent: true} })
	fdIsolate(t)
	versionReleases(t)
	old := versionDaemonTimeout
	versionDaemonTimeout = 50 * time.Millisecond
	t.Cleanup(func() { versionDaemonTimeout = old })

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "jerboa CLI:  ")
	assert.NotContains(t, res.stdout, "daemon:")
}

func TestVersionDoesNotWaitForAReleaseServerThatNeverAnswers(t *testing.T) {
	fdIsolate(t)
	stalled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stalled:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stalled) })
	t.Setenv("JERBOA_RELEASE_BASE", srv.URL)
	old := versionManifestTimeout
	versionManifestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { versionManifestTimeout = old })

	res := fdRunHere(t, "unix://"+filepath.Join(fdShortDir(t), "absent.sock"), "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "Latest release: (unavailable")
	assert.Contains(t, res.stdout, "context deadline exceeded")
}
