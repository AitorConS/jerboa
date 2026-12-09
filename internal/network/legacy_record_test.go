//go:build linux || (darwin && arm64)

package network

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A record written while Linux networks were host bridges, as that version
// wrote it: with the bridge's name and the "bridge" driver.
const bridgeEraMeta = `{
  "id": "app",
  "name": "app",
  "subnet": "10.100.7.0/24",
  "gateway": "10.100.7.1",
  "bridge": "jerboa-br-app",
  "driver": "bridge",
  "created_at": "2026-11-02T10:00:00Z"
}`

func writeBridgeEraNetwork(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, metaFile), []byte(bridgeEraMeta), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, stateFile), []byte(`{"allocated_ips":["10.100.7.1","10.100.7.2"],"next_index":3}`), 0o600))
}

func TestBridgeEraRecordStillLoads(t *testing.T) {
	root := t.TempDir()
	writeBridgeEraNetwork(t, root)
	s := openNet(t, root)

	n, err := s.Get("app")
	require.NoError(t, err)
	assert.Equal(t, "10.100.7.0/24", n.Subnet)
	assert.Equal(t, "10.100.7.1", n.Gateway)
	assert.Equal(t, []string{"app"}, netNames(t, s))

	// Its leases are kept: the address a VM held is not handed out again.
	require.ErrorIs(t, s.ReserveIP("app", "10.100.7.2"), ErrIPAlreadyAllocated)
	ip, err := s.AllocateIP("app")
	require.NoError(t, err)
	assert.Equal(t, "10.100.7.3", ip.String())

	// It can be removed like any other network.
	require.NoError(t, s.Remove("app"))
	assert.Empty(t, netNames(t, s))
}

func TestNewRecordHasNoBridgeOrDriver(t *testing.T) {
	root := t.TempDir()
	s := openNet(t, root)
	_, err := s.Create("fresh", "10.100.8.0/24")
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(root, "fresh", metaFile))
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	assert.NotContains(t, fields, "bridge")
	assert.NotContains(t, fields, "driver")
	assert.Equal(t, "10.100.8.0/24", fields["subnet"])
}
