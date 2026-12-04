//go:build linux

package vm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// withMemoryReclaim sets the daemon-wide switch for one test.
func withMemoryReclaim(t *testing.T, enabled bool) {
	t.Helper()
	prev := MemoryReclaim()
	SetMemoryReclaim(enabled)
	t.Cleanup(func() { SetMemoryReclaim(prev) })
}

// withQEMUFreePageReporting replaces the QEMU capability probe for one test.
func withQEMUFreePageReporting(t *testing.T, supported bool) {
	t.Helper()
	prev := qemuFreePageReporting
	qemuFreePageReporting = func(string) bool { return supported }
	t.Cleanup(func() { qemuFreePageReporting = prev })
}

// writeRawFCConfig returns the Firecracker config file as generic JSON, so a
// test sees the exact keys Firecracker parses (it rejects unknown ones).
func writeRawFCConfig(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	m := NewFirecrackerManager("firecracker", "vmlinux")
	cfgPath, err := m.writeFCConfig("reclaim-vm", Config{Memory: "512M"}, filepath.Join(t.TempDir(), "rootfs.img"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(cfgPath) })
	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	return raw
}

func TestWriteFCConfigBalloonByDefault(t *testing.T) {
	withMemoryReclaim(t, true)
	raw := writeRawFCConfig(t)
	require.Contains(t, raw, "balloon")
	var balloon map[string]any
	require.NoError(t, json.Unmarshal(raw["balloon"], &balloon))
	// Free page reporting returns what the guest frees; the balloon itself is
	// never inflated and statistics polling stays off.
	require.Equal(t, map[string]any{
		"amount_mib":               float64(0),
		"deflate_on_oom":           true,
		"stats_polling_interval_s": float64(0),
		"free_page_reporting":      true,
	}, balloon)
}

func TestWriteFCConfigNoBalloonWhenReclaimOff(t *testing.T) {
	withMemoryReclaim(t, false)
	raw := writeRawFCConfig(t)
	require.NotContains(t, raw, "balloon")
}

func TestBuildCmdBalloon(t *testing.T) {
	cfg := Config{ImagePath: "disk.img", Memory: "512M"}
	for _, tc := range []struct {
		name      string
		reclaim   bool
		supported bool
		want      bool
	}{
		{name: "default", reclaim: true, supported: true, want: true},
		{name: "reclaim off", reclaim: false, supported: true, want: false},
		{name: "QEMU without free page reporting", reclaim: true, supported: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMemoryReclaim(t, tc.reclaim)
			withQEMUFreePageReporting(t, tc.supported)
			args := captureArgs(NewQEMUManager("fake-qemu"), cfg)
			var devices []string
			for i, a := range args {
				if a == "-device" && i+1 < len(args) {
					devices = append(devices, args[i+1])
				}
			}
			if tc.want {
				require.Contains(t, devices, "virtio-balloon-pci,free-page-reporting=on,deflate-on-oom=on,vectors=5")
			} else {
				for _, d := range devices {
					require.NotContains(t, d, "virtio-balloon")
				}
			}
		})
	}
}

func TestParseQEMUBalloonHelp(t *testing.T) {
	// Abridged "qemu-system-x86_64 -device virtio-balloon-pci,help" output of
	// QEMU 11.1 and of a QEMU older than 5.1.
	current := "virtio-balloon-pci options:\n" +
		"  deflate-on-oom=<bool>  - on/off (default: off)\n" +
		"  free-page-hint=<bool>  - on/off (default: off)\n" +
		"  free-page-reporting=<bool> - on/off (default: off)\n" +
		"  vectors=<uint32>       -  (default: 4294967295)\n"
	old := "virtio-balloon-pci options:\n" +
		"  deflate-on-oom=<bool>  - on/off (default: off)\n" +
		"  free-page-hint=<bool>  - on/off (default: off)\n" +
		"  vectors=<uint32>       -  (default: 4294967295)\n"
	// A build whose balloon device has free page reporting but no vectors
	// property: QEMU refuses "vectors=5" with "Property
	// 'virtio-balloon-pci.vectors' not found".
	noVectors := "virtio-balloon-pci options:\n" +
		"  deflate-on-oom=<bool>  - on/off (default: off)\n" +
		"  free-page-reporting=<bool> - on/off (default: off)\n"
	require.True(t, parseQEMUBalloonHelp(current))
	require.False(t, parseQEMUBalloonHelp(old))
	require.False(t, parseQEMUBalloonHelp(noVectors))
	require.False(t, parseQEMUBalloonHelp(""))
	require.False(t, parseQEMUBalloonHelp("qemu-system-x86_64: -device virtio-balloon-pci,help: 'virtio-balloon-pci' is not a valid device model name\n"))
}
