//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// count asks the guest for its in-memory counter.
func (g *guest) count() string {
	g.e.t.Helper()
	return strings.TrimSpace(g.get("/count"))
}

// TestSnapshotCreateAndRestore takes a snapshot of a VM of the Rust kernel on
// a network with a published port, and restores it after the VM was
// stopped. The restored guest goes on from its memory at the snapshot (it
// did not boot again), serves on the same port, and `jerboa stop` ends it
// cleanly.
func TestSnapshotCreateAndRestore(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()

	g := e.startGuest(guestOpts{name: "snap", network: netName, env: []string{"PROBE_MARKER=snap"}})
	require.Equal(t, "1", g.count())
	require.Equal(t, "2", g.count())

	res := e.run("snapshot", "create", "snap", "s1")
	require.Equalf(t, 0, res.code, "snapshot create failed:\n%s", res.all())
	// The VM is resumed after the capture and keeps its memory.
	require.Equal(t, "running", e.vmState("snap"))
	require.Equal(t, "3", g.count())
	require.Equal(t, "snap", g.status().Marker)

	e.ok("stop", "snap")
	e.waitState("snap", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)

	res = e.run("snapshot", "restore", "snap", "s1")
	require.Equalf(t, 0, res.code, "snapshot restore failed:\n%s", res.all())
	e.waitState("snap", "running", 30*time.Second)
	g.waitReady()
	// The snapshot was taken after two requests: a restored guest answers
	// the third, a guest that booted again would answer 1.
	require.Equal(t, "3", g.count(), "the restored guest does not go on from the snapshot's memory")
	require.Equal(t, "snap", g.status().Marker)
	require.Len(t, vmmPIDs(g.id), 1, "a restored VM runs in one VMM process")

	// Stopping the restored VM ends it like any other.
	e.ok("stop", "snap")
	e.waitState("snap", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)
	require.False(t, tcpOpen(g.url("")[len("http://"):]), "the published port of a stopped VM still answers")

	// The snapshot survives the stop and can be restored again.
	res = e.run("snapshot", "restore", "snap", "s1")
	require.Equalf(t, 0, res.code, "a second restore failed:\n%s", res.all())
	g.waitReady()
	require.Equal(t, "3", g.count())
	e.ok("stop", "snap")
	e.waitState("snap", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)
	e.ok("snapshot", "rm", "s1")
}

// A VM with a volume is not snapshotted yet: the snapshot would restore the
// volume as a private copy, so the refusal says why before anything is
// paused, and the VM keeps serving.
func TestSnapshotOfAVMWithAVolumeIsRefused(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	e.ok("volume", "create", "snapvol", "--size", "16M")

	g := e.startGuest(guestOpts{name: "withvol", network: netName, volume: "snapvol"})
	before := g.count()
	res := e.run("snapshot", "create", "withvol", "s1")
	require.NotEqualf(t, 0, res.code, "a snapshot of a VM with a volume was taken:\n%s", res.all())
	require.Containsf(t, res.all(), "volumes", "the refusal does not say why:\n%s", res.all())
	require.Equal(t, "running", e.vmState("withvol"))
	require.NotEqual(t, before, g.count())
	e.stopAndRemove("withvol")
}
