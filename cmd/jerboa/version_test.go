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

// writeKernelMarker leaves a toolset version marker in the isolated home.
func writeKernelMarker(t *testing.T, home, version string) {
	t.Helper()
	dir := filepath.Join(home, ".jerboa", "tools")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel-version.txt"), []byte(version+"\n"), 0o600))
}

func TestVersionShowsTheKernelTheDaemonBoots(t *testing.T) {
	d := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.64.0", "kernel": "v0.2.5"}))
	home := fdIsolate(t)
	versionReleases(t)
	// The client's own toolset is another one: the daemon's answer wins.
	writeKernelMarker(t, home, "v0.1.0")

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "daemon:      v0.64.0\n")
	assert.Contains(t, res.stdout, "kernel:      v0.2.5\n")
}

func TestVersionFallsBackToTheLocalToolsetForAnOlderDaemon(t *testing.T) {
	// A daemon from before Daemon.Version reported the kernel.
	d := fdNew(t).on("Daemon.Version", fdOK(map[string]string{"version": "v0.63.0"}))
	home := fdIsolate(t)
	versionReleases(t)
	writeKernelMarker(t, home, "v0.2.4")

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.Contains(t, res.stdout, "daemon:      v0.63.0\n")
	assert.Contains(t, res.stdout, "kernel:      v0.2.4\n")
}

func TestVersionWithoutDaemonOrToolsetSaysUnknown(t *testing.T) {
	fdIsolate(t)
	versionReleases(t)

	res := fdRunHere(t, "unix://"+filepath.Join(fdShortDir(t), "absent.sock"), "version")
	require.NoError(t, res.err)
	assert.NotContains(t, res.stdout, "daemon:")
	assert.Contains(t, res.stdout, "kernel:      (unknown)\n")
}

func TestVersionDoesNotWaitForADaemonThatNeverAnswers(t *testing.T) {
	d := fdNew(t).on("Daemon.Version", func(int, api.Request) fdReply { return fdReply{silent: true} })
	home := fdIsolate(t)
	versionReleases(t)
	writeKernelMarker(t, home, "v0.2.4")
	old := versionDaemonTimeout
	versionDaemonTimeout = 50 * time.Millisecond
	t.Cleanup(func() { versionDaemonTimeout = old })

	res := fdRunHere(t, d.endpoint, "version")
	require.NoError(t, res.err)
	assert.NotContains(t, res.stdout, "daemon:")
	assert.Contains(t, res.stdout, "kernel:      v0.2.4\n")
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
	assert.Contains(t, res.stdout, "kernel:      (unknown)\n")
	assert.Contains(t, res.stdout, "Latest release: (unavailable")
	assert.Contains(t, res.stdout, "context deadline exceeded")
}
