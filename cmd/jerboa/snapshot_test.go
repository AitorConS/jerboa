package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// --discard-volume-changes reaches the daemon as discard_volume_changes;
// without it the request is the one earlier versions sent, so a daemon
// refuses a volume that changed.
func TestSnapshotRestoreDiscardVolumeChanges(t *testing.T) {
	d := fdNew(t).on("VM.SnapshotRestore", fdOK(api.VMInfo{ID: "vm-1"}))

	res := fdRun(t, d.endpoint, "snapshot", "restore", "vm-1", "snap")
	require.NoError(t, res.err)
	var raw map[string]json.RawMessage
	d.params("VM.SnapshotRestore", 0, &raw)
	require.NotContains(t, raw, "discard_volume_changes")

	res = fdRun(t, d.endpoint, "snapshot", "restore", "vm-1", "snap", "--discard-volume-changes")
	require.NoError(t, res.err)
	var p api.SnapshotParams
	d.params("VM.SnapshotRestore", 1, &p)
	require.Equal(t, api.SnapshotParams{ID: "vm-1", Name: "snap", DiscardVolumeChanges: true}, p)
}
