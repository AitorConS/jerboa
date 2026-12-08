//go:build windows

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestHungDaemonHelper is the stand-in daemon: run as jerboad.exe, it never
// exits on its own. It does nothing in a normal test run.
func TestHungDaemonHelper(t *testing.T) {
	if os.Getenv("JERBOA_TEST_HUNG_DAEMON") == "" {
		t.Skip("helper process for TestAwaitDaemonExitEndsAHungDaemon")
	}
	select {}
}

// A daemon that does not exit within the wait is ended, and the stop
// reports it ended only once its process is gone.
func TestAwaitDaemonExitEndsAHungDaemon(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(t.TempDir(), "jerboad.exe")
	src, err := os.Open(self)
	require.NoError(t, err)
	dst, err := os.Create(bin)
	require.NoError(t, err)
	_, err = io.Copy(dst, src)
	require.NoError(t, err)
	require.NoError(t, src.Close())
	require.NoError(t, dst.Close())

	cmd := exec.Command(bin, "-test.run=^TestHungDaemonHelper$")
	cmd.Env = append(os.Environ(), "JERBOA_TEST_HUNG_DAEMON=1")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })

	found, err := awaitDaemonExit(context.Background(), cmd.Process.Pid, 100*time.Millisecond)
	require.NoError(t, err)
	require.True(t, found, "a live jerboad.exe is the recorded daemon")
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("awaitDaemonExit reported the daemon ended while it still runs")
	}
}
