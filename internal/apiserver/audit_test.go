//go:build linux

package apiserver

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

func TestAuditVolumeRemoveRejectsReferencedDisk(t *testing.T) {
	s, mgr, _ := newBugServer(t)
	store, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := store.Create("data", 4096)
	require.NoError(t, err)
	s.volStore = store
	v, err := mgr.Create(context.Background(), vm.Config{ImagePath: "test.img", Memory: "256M", Volumes: []vm.VolumeMount{{DiskPath: vol.DiskPath}}})
	require.NoError(t, err)
	raw, err := json.Marshal(api.VolumeRemoveParams{Name: "data", DiskPath: vol.DiskPath})
	require.NoError(t, err)
	_, rpcErr := s.handleVolumeRemove(raw)
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "referenced")
	require.FileExists(t, vol.DiskPath)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	require.NoError(t, mgr.Remove(context.Background(), v.ID))
	_, rpcErr = s.handleVolumeRemove(raw)
	require.Nil(t, rpcErr)
	require.NoFileExists(t, vol.DiskPath)
}

func TestVolumeRemoveStaysInStore(t *testing.T) {
	s, _, _ := newBugServer(t)
	store, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	s.volStore = store
	other, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := other.Create("data", 4096)
	require.NoError(t, err)
	raw, err := json.Marshal(api.VolumeRemoveParams{Name: "data", DiskPath: vol.DiskPath})
	require.NoError(t, err)
	_, rpcErr := s.handleVolumeRemove(raw)
	require.NotNil(t, rpcErr)
	require.FileExists(t, vol.DiskPath)
}

// A volume whose disk is gone is what `jerboa doctor` tells the user to
// remove with `jerboa volume rm`: it must go, unless a VM still mounts it.
func TestVolumeRemoveWithoutDisk(t *testing.T) {
	s, mgr, _ := newBugServer(t)
	store, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := store.Create("data", 4096)
	require.NoError(t, err)
	s.volStore = store
	v, err := mgr.Create(context.Background(), vm.Config{ImagePath: "test.img", Memory: "256M", Volumes: []vm.VolumeMount{{DiskPath: vol.DiskPath}}})
	require.NoError(t, err)
	require.NoError(t, os.Remove(vol.DiskPath))
	raw, err := json.Marshal(api.VolumeRemoveParams{Name: "data"})
	require.NoError(t, err)

	_, rpcErr := s.handleVolumeRemove(raw)
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "referenced")
	_, err = store.Get("data")
	require.NoError(t, err, "a volume a VM mounts must stay in the store")

	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	require.NoError(t, mgr.Remove(context.Background(), v.ID))
	_, rpcErr = s.handleVolumeRemove(raw)
	require.Nil(t, rpcErr)
	_, err = store.Get("data")
	require.Error(t, err)
}
