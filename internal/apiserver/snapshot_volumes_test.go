//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// A restore opens the VM's volumes in place, so it is held to the rule every
// VM is: a volume another live VM has is refused, naming the volume and the
// VM, unless both mount it read-only. A refused restore never reaches the
// backend.
func TestHandlers_SnapshotRestoreRefusesAVolumeInUse(t *testing.T) {
	e := newFaultEnv(t)
	sm := &failingSnapshots{MockManager: e.mgr}
	e.s.mgr = sm

	disk := filepath.Join(t.TempDir(), "data", "disk.img")
	require.NoError(t, os.MkdirAll(filepath.Dir(disk), 0o700))
	require.NoError(t, os.WriteFile(disk, []byte("BURROWFS"), 0o600))
	// Another name for the same file.
	alias := filepath.Join(t.TempDir(), "alias.img")
	require.NoError(t, os.Symlink(disk, alias))

	info, rpcErr := e.run(api.RunParams{Name: "web", NetworkName: faultNet})
	require.Nil(t, rpcErr)
	require.NoError(t, e.mgr.Stop(context.Background(), info.ID))
	restored, err := e.mgr.Get(info.ID)
	require.NoError(t, err)

	for _, tc := range []struct {
		name             string
		mineRO, theirsRO bool
		theirPath        string
		running          bool
		refused          bool
	}{
		{name: "running, read-write", theirPath: disk, running: true, refused: true},
		{name: "running, same file by another name", theirPath: alias, running: true, refused: true},
		{name: "stopped", theirPath: disk},
		{name: "both read-only", mineRO: true, theirsRO: true, theirPath: disk, running: true},
		{name: "read-only here, read-write there", mineRO: true, theirPath: disk, running: true, refused: true},
		{name: "read-write here, read-only there", theirsRO: true, theirPath: disk, running: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restored.Cfg.Volumes = []vm.VolumeMount{{DiskPath: disk, GuestPath: "/data", ReadOnly: tc.mineRO}}
			other, err := e.mgr.Create(context.Background(), vm.Config{Name: "other", Volumes: []vm.VolumeMount{{DiskPath: tc.theirPath, GuestPath: "/data", ReadOnly: tc.theirsRO}}})
			require.NoError(t, err)
			require.NoError(t, e.mgr.Start(context.Background(), other.ID))
			if !tc.running {
				require.NoError(t, e.mgr.Stop(context.Background(), other.ID))
			}
			t.Cleanup(func() {
				_ = e.mgr.Stop(context.Background(), other.ID)
				require.NoError(t, e.mgr.RemoveVM(context.Background(), other))
			})

			before := sm.restores
			// Discarding volume changes would overwrite the volume: the
			// in-use refusal comes first all the same.
			_, rpcErr := e.call("VM.SnapshotRestore", api.SnapshotParams{ID: info.ID, Name: "s", DiscardVolumeChanges: true})
			if tc.refused {
				requireRPCError(t, rpcErr, -32000, `volume "data" is in use by running VM `+other.ID)
				require.Equal(t, before, sm.restores, "a refused restore reached the backend")
			} else {
				requireRPCError(t, rpcErr, -32000, errInjected.Error())
				require.Equal(t, before+1, sm.restores)
			}
			require.Equal(t, vm.StateStopped, restored.GetState())
		})
	}

	// A volume whose disk is gone is refused before the backend is asked.
	restored.Cfg.Volumes = []vm.VolumeMount{{DiskPath: filepath.Join(t.TempDir(), "gone", "disk.img"), GuestPath: "/data"}}
	before := sm.restores
	_, rpcErr = e.call("VM.SnapshotRestore", api.SnapshotParams{ID: info.ID, Name: "s"})
	requireRPCError(t, rpcErr, -32000, `volume "gone"`)
	require.Equal(t, before, sm.restores)
}

// --discard-volume-changes reaches the backend as asked, and a client that
// does not send it (an older one) gets the default refusal of changed
// volumes.
func TestHandlers_SnapshotRestoreDiscardVolumeChanges(t *testing.T) {
	e := newFaultEnv(t)
	sm := &failingSnapshots{MockManager: e.mgr}
	e.s.mgr = sm
	info, rpcErr := e.run(api.RunParams{Name: "web", NetworkName: faultNet})
	require.Nil(t, rpcErr)
	require.NoError(t, e.mgr.Stop(context.Background(), info.ID))

	_, rpcErr = e.call("VM.SnapshotRestore", api.SnapshotParams{ID: info.ID, Name: "s", DiscardVolumeChanges: true})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	require.True(t, sm.opts.DiscardVolumeChanges)

	_, rpcErr = e.call("VM.SnapshotRestore", map[string]string{"id": info.ID, "name": "s"})
	requireRPCError(t, rpcErr, -32000, errInjected.Error())
	require.False(t, sm.opts.DiscardVolumeChanges)
	require.Equal(t, 2, sm.restores)
}
