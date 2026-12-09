//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/snapshot"
)

// Recovery of a restore is shared by Linux and macOS: the supervisor lookup
// it relies on is /proc on Linux and ps on macOS, so this runs on both.

// A daemon killed after it launched a restore supervisor and before it
// journaled the supervisor's pid leaves the supervisor running. Recovery
// finds it by the VM's socket, ends it and rolls the restore back.
func TestRecoverSnapshotOperationsEndsUnjournaledRestoreSupervisor(t *testing.T) {
	root := t.TempDir()
	fs := NewFileStore(filepath.Join(root, "vms"))
	snaps, err := snapshot.Open(filepath.Join(root, "snapshots"), snapshot.Limits{})
	require.NoError(t, err)
	m := NewFirecrackerManager(filepath.Join(root, "missing-spark"), filepath.Join(root, "kernel"), WithFCSnapshotStore(snaps), WithFCStore(fs))
	v, err := fs.Create(Config{Memory: "256M"})
	require.NoError(t, err)
	v.State = StateRestoring
	require.NoError(t, fs.Save(v))
	require.NoError(t, snaps.WriteOperation(snapshot.Operation{Kind: snapshot.OperationRestore, VMID: v.ID, Snapshot: "snap", Phase: "host-prepared"}))
	// Launched, but not yet given a snapshot: its guest is not running, and
	// its command line is that of a restore supervisor of the VM.
	sup := exec.Command("/bin/sh", "-c", "while :; do sleep 0.05; done", "spark", "--api-sock", nativeFCSocketPath(v.ID))
	require.NoError(t, sup.Start())
	pid := sup.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = sup.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = sup.Process.Kill(); <-reaped })
	require.Eventually(t, func() bool { return processOwnsVM(pid, v.ID) }, 10*time.Second, 10*time.Millisecond)

	restarted := NewFileStore(filepath.Join(root, "vms"))
	require.NoError(t, restarted.Restore())
	m.store = restarted
	require.NoError(t, m.RecoverSnapshotOperations(context.Background()))

	got, err := restarted.Get(v.ID)
	require.NoError(t, err)
	require.Equal(t, StateStopped, got.GetState())
	require.Eventually(t, func() bool { return !processAlive(pid) }, 10*time.Second, 20*time.Millisecond,
		"the restore supervisor the journal did not name outlived the restore")
	ops, err := snaps.Operations()
	require.NoError(t, err)
	require.Empty(t, ops)
}
