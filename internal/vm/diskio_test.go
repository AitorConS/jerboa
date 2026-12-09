//go:build linux || (darwin && arm64)

package vm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateDiskIO(t *testing.T) {
	for _, cfg := range []Config{
		{},
		{DiskIOEngine: DiskIOEngineSync, VolumeCache: VolumeCacheWriteback},
		{DiskIOEngine: DiskIOEngineAsync, VolumeCache: VolumeCacheUnsafe},
	} {
		require.NoError(t, validateDiskIO(cfg))
	}
	require.ErrorContains(t, validateDiskIO(Config{DiskIOEngine: "uring"}), "DiskIOEngine")
	require.ErrorContains(t, validateDiskIO(Config{VolumeCache: "none"}), "VolumeCache")
}

// The macOS VMM rejects unknown drive fields, so a drive built without the
// Linux-only options must serialize exactly as before.
func TestFCDriveOmitsOptionalFields(t *testing.T) {
	data, err := json.Marshal(fcDrive{DriveID: "rootfs", PathOnHost: "/d", IsRootDevice: true})
	require.NoError(t, err)
	require.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/d","is_root_device":true,"is_read_only":false}`, string(data))
}

func TestValidateImageLayout(t *testing.T) {
	fc := NewFirecrackerManager("firecracker", "vmlinux")
	require.NoError(t, fc.ValidateImageLayout("compact", false))
}
