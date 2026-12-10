//go:build e2e

package e2e

import (
	"net/http"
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

// TestSnapshotOfAVMWithAVolume takes a snapshot of a VM with a volume and
// restores it after the VM was stopped. The restored guest goes on from its
// memory, reads what it wrote to the volume before the snapshot, and what it
// writes after the restore reaches the volume itself, not a copy of it: a VM
// started on the volume afterwards reads it. The VM is stopped with --force:
// a graceful stop lets the guest unmount the volume, which writes to it, and
// a snapshot is restored only onto a volume that holds what it copied.
func TestSnapshotOfAVMWithAVolume(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	e.ok("volume", "create", "snapvol", "--size", "16M")

	g := e.startGuest(guestOpts{name: "withvol", network: netName, volume: "snapvol"})
	g.write("before", "taken")
	require.Equal(t, "1", g.count())
	require.Equal(t, "2", g.count())

	res := e.run("snapshot", "create", "withvol", "s1")
	require.Equalf(t, 0, res.code, "snapshot create failed:\n%s", res.all())
	require.Equal(t, "running", e.vmState("withvol"))
	require.Equal(t, "3", g.count())

	// Nothing is written to the volume after the snapshot, so it still
	// holds what the snapshot copied.
	e.ok("stop", "--force", "withvol")
	e.waitState("withvol", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)

	res = e.run("snapshot", "restore", "withvol", "s1")
	require.Equalf(t, 0, res.code, "snapshot restore failed:\n%s", res.all())
	e.waitState("withvol", "running", 30*time.Second)
	g.waitReady()
	require.Equal(t, "3", g.count(), "the restored guest does not go on from the snapshot's memory")
	require.Equal(t, "taken", g.read("before"))
	require.Equal(t, 1, g.status().Boots, "the restored guest booted again")
	g.write("after", "restored")
	require.Equal(t, "restored", g.read("after"))

	// A restored VM stops gracefully like any other.
	e.ok("stop", "withvol")
	e.waitState("withvol", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)

	// The restored guest wrote to the volume, not to a private copy.
	r := e.startGuest(guestOpts{name: "reader", network: netName, volume: "snapvol"})
	require.Equal(t, "restored", r.read("after"), "a write after the restore did not reach the volume")
	require.Equal(t, "taken", r.read("before"))
	require.Equal(t, 2, r.status().Boots)
	e.stopAndRemove("reader")
	e.ok("rm", "withvol")
	e.ok("snapshot", "rm", "s1")
}

// TestSnapshotRestoreRefusesAChangedVolume restores a snapshot of a VM whose
// volume another VM used after the snapshot. While that VM runs, the restore
// is refused because the volume is in use; once it has written to the volume
// and stopped, the restore is refused because the volume changed since the
// snapshot. Either way the VM stays stopped and the volume keeps what the
// other VM wrote.
func TestSnapshotRestoreRefusesAChangedVolume(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	e.ok("volume", "create", "chgvol", "--size", "16M")

	g := e.startGuest(guestOpts{name: "snapped", network: netName, volume: "chgvol"})
	g.write("record", "first")
	res := e.run("snapshot", "create", "snapped", "s1")
	require.Equalf(t, 0, res.code, "snapshot create failed:\n%s", res.all())
	e.ok("stop", "snapped")
	e.waitState("snapped", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)

	w := e.startGuest(guestOpts{name: "writer", network: netName, volume: "chgvol"})
	res = e.run("snapshot", "restore", "snapped", "s1")
	require.NotEqualf(t, 0, res.code, "a restore opened a volume another VM runs on:\n%s", res.all())
	require.Containsf(t, res.all(), `volume "chgvol" is in use`, "the refusal does not say why:\n%s", res.all())
	require.Equal(t, "stopped", e.vmState("snapped"))
	w.write("record", "second")
	e.ok("stop", "writer")
	e.waitState("writer", "stopped", 30*time.Second)
	e.waitNoVMM(w.id, 15*time.Second)

	res = e.run("snapshot", "restore", "snapped", "s1")
	require.NotEqualf(t, 0, res.code, "a snapshot was restored onto a volume that changed since:\n%s", res.all())
	require.Containsf(t, res.all(), `volume "chgvol"`, "the refusal does not name the volume:\n%s", res.all())
	require.Containsf(t, res.all(), "changed since the snapshot", "the refusal does not say why:\n%s", res.all())
	require.Equal(t, "stopped", e.vmState("snapped"))
	e.waitNoVMM(g.id, 15*time.Second)

	// The refused restore left the volume as the other VM did.
	r := e.startGuest(guestOpts{name: "checker", network: netName, volume: "chgvol"})
	require.Equal(t, "second", r.read("record"))
	require.Equal(t, 3, r.status().Boots)
	e.stopAndRemove("checker")
	e.ok("rm", "writer")
	require.Equal(t, "stopped", e.vmState("snapped"))
	e.ok("rm", "snapped")
	e.ok("snapshot", "rm", "s1")
}

// TestSnapshotRestoreDiscardingVolumeChanges writes to a VM's volume after a
// snapshot and stops it with a plain `jerboa stop`, which writes to the
// volume too. The restore is refused and points at
// --discard-volume-changes; with it, the snapshot's copy is put back in the
// volume: the restored guest goes on from its memory, the record written
// before the snapshot is there and the one written after it is gone.
func TestSnapshotRestoreDiscardingVolumeChanges(t *testing.T) {
	e := newEnv(t)
	e.buildProbe()
	netName, _ := e.network()
	e.ok("volume", "create", "dropvol", "--size", "16M")

	g := e.startGuest(guestOpts{name: "discard", network: netName, volume: "dropvol"})
	g.write("before", "kept")
	require.Equal(t, "1", g.count())
	res := e.run("snapshot", "create", "discard", "s1")
	require.Equalf(t, 0, res.code, "snapshot create failed:\n%s", res.all())
	g.write("after", "dropped")
	e.ok("stop", "discard")
	e.waitState("discard", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)

	res = e.run("snapshot", "restore", "discard", "s1")
	require.NotEqualf(t, 0, res.code, "a snapshot was restored onto a volume that changed since:\n%s", res.all())
	require.Containsf(t, res.all(), "changed since the snapshot", "the refusal does not say why:\n%s", res.all())
	require.Containsf(t, res.all(), "--discard-volume-changes", "the refusal does not say how to restore anyway:\n%s", res.all())
	require.Equal(t, "stopped", e.vmState("discard"))
	e.waitNoVMM(g.id, 15*time.Second)

	res = e.run("snapshot", "restore", "discard", "s1", "--discard-volume-changes")
	require.Equalf(t, 0, res.code, "snapshot restore --discard-volume-changes failed:\n%s", res.all())
	e.waitState("discard", "running", 30*time.Second)
	g.waitReady()
	require.Equal(t, "2", g.count(), "the restored guest does not go on from the snapshot's memory")
	require.Equal(t, "kept", g.read("before"))
	code, body, err := httpGet(g.url("/read?name=after"))
	require.NoError(t, err)
	require.Equalf(t, http.StatusNotFound, code, "the record written after the snapshot is still on the volume: %s", body)

	e.ok("stop", "discard")
	e.waitState("discard", "stopped", 30*time.Second)
	e.waitNoVMM(g.id, 15*time.Second)
	e.ok("rm", "discard")
	e.ok("snapshot", "rm", "s1")
}
