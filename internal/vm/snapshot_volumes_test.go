//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/snapshot"
)

// A VM with volumes is snapshotted like any other: the refusal is gone.
func TestSnapshotEligibleWithVolumes(t *testing.T) {
	c := Config{NetworkName: "n", ImageKernel: imageKernelJerboa, Volumes: []VolumeMount{{DiskPath: "/v/data/disk.img", GuestPath: "/data"}}}
	require.NoError(t, snapshotEligible(c, fcCapabilities{GIC: "v3"}))
}

// The digest of a VM without volumes is the one earlier versions recorded,
// so their snapshots still restore.
func TestSnapshotConfigDigestWithoutVolumesIsUnchanged(t *testing.T) {
	v := &VM{ID: "0123456789ab", Cfg: Config{Memory: "256M", CPUs: 2, ImagePath: "/img", ImageDigest: "sha256:aa", Architecture: "arm64",
		NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24", NetworkAliases: []string{"web"},
		PortMaps: []PortMap{{HostPort: 8080, GuestPort: 80, Protocol: ProtocolTCP}}, Env: []string{"A=1"}}}
	// Computed by the digest before volumes were part of it.
	require.Equal(t, "4e79f8c3c543094f6eb77a587ad2a97cfa7b8f060e72c20e9495aa9c509561c6", snapshotConfigDigest(v))
}

// A restore opens each volume in place as the drive at its position, so a
// VM whose volumes moved, were swapped, remounted or changed mode since the
// snapshot is not the VM the snapshot was taken of.
func TestSnapshotConfigDigestCoversVolumes(t *testing.T) {
	base := func() *VM {
		return &VM{ID: "0123456789ab", Cfg: Config{Memory: "256M", NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1",
			Volumes: []VolumeMount{
				{DiskPath: "/v/data/disk.img", GuestPath: "/data", Label: "data"},
				{DiskPath: "/v/logs/disk.img", GuestPath: "/logs", Label: "logs"},
			}}}
	}
	want := snapshotConfigDigest(base())
	same := base()
	same.Cfg.Volumes[0].DiskPath = "/v/data/../data/disk.img"
	assert.Equal(t, want, snapshotConfigDigest(same), "the same file named another way")

	for name, change := range map[string]func(c *Config){
		"other disk":  func(c *Config) { c.Volumes[0].DiskPath = "/v/other/disk.img" },
		"other mount": func(c *Config) { c.Volumes[0].GuestPath = "/srv" },
		"read-only":   func(c *Config) { c.Volumes[1].ReadOnly = true },
		"other label": func(c *Config) { c.Volumes[0].Label = "x" },
		"swapped":     func(c *Config) { c.Volumes[0], c.Volumes[1] = c.Volumes[1], c.Volumes[0] },
		"one fewer":   func(c *Config) { c.Volumes = c.Volumes[:1] },
		"none":        func(c *Config) { c.Volumes = nil },
		"one more": func(c *Config) {
			c.Volumes = append(c.Volumes, VolumeMount{DiskPath: "/v/x/disk.img", GuestPath: "/x"})
		},
		"same disk path": func(c *Config) { c.Volumes[1].DiskPath = c.Volumes[0].DiskPath },
	} {
		t.Run(name, func(t *testing.T) {
			v := base()
			change(&v.Cfg)
			assert.NotEqual(t, want, snapshotConfigDigest(v))
		})
	}
}

// The load names every volume by the drive id the VM was started with and
// its absolute path; the root disk stays on Spark's private copy. Without
// volumes the request is the one earlier versions sent.
func TestRestoreLoadRequest(t *testing.T) {
	req, err := restoreLoadRequest(Config{}, "/snaps/s1/vm.snapshot")
	require.NoError(t, err)
	data, err := json.Marshal(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"snapshot_path":"/snaps/s1/vm.snapshot"}`, string(data))
	require.NotContains(t, string(data), "drive_overrides")

	c := Config{Volumes: []VolumeMount{{DiskPath: "/v/data/disk.img", GuestPath: "/data"}, {DiskPath: "/v/ro/disk.img", GuestPath: "/ro", ReadOnly: true}}}
	req, err = restoreLoadRequest(c, "/snaps/s1/vm.snapshot")
	require.NoError(t, err)
	data, err = json.Marshal(req)
	require.NoError(t, err)
	require.JSONEq(t, `{"snapshot_path":"/snaps/s1/vm.snapshot","drive_overrides":[
		{"drive_id":"vol0","path_on_host":"/v/data/disk.img"},
		{"drive_id":"vol1","path_on_host":"/v/ro/disk.img"}]}`, string(data))

	// The ids are the ones the VM's Spark config gives its volumes.
	m := newFakeSparkManager(t, fakeVMM("block"))
	path, err := m.writeNativeFCConfig("0123456789ab", c, "/root.img")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(path)) })
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg nativeFCConfig
	require.NoError(t, json.Unmarshal(raw, &cfg))
	require.Len(t, cfg.Drives, 3)
	for i, o := range req.DriveOverrides {
		require.Equal(t, cfg.Drives[i+1].DriveID, o.DriveID)
		require.Equal(t, cfg.Drives[i+1].PathOnHost, o.PathOnHost)
	}
}

// Spark names the drive that changed; the user is told which volume, and
// that it changed since the snapshot. Any other failure is passed on as it
// is.
func TestVolumeChangedNamesTheVolume(t *testing.T) {
	c := Config{Volumes: []VolumeMount{{DiskPath: "/v/data/disk.img", GuestPath: "/data"}, {DiskPath: "/v/logs/disk.img", GuestPath: "/logs"}}}
	err := volumeChanged(errors.New(`operation 3 failed: snapshot: drive "vol1" changed since the snapshot`), c, false)
	require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
	require.Contains(t, err.Error(), `volume "logs" (mounted at /logs)`)
	require.Contains(t, err.Error(), "changed since the snapshot")
	// The way out, and what it costs.
	require.Contains(t, err.Error(), "--discard-volume-changes")
	require.Contains(t, err.Error(), "discards everything written to the volume since the snapshot")

	ro := Config{Volumes: []VolumeMount{{DiskPath: "/v/data/disk.img", GuestPath: "/data", ReadOnly: true}}}
	err = volumeChanged(errors.New(`drive "vol0" changed since the snapshot`), ro, false)
	require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
	require.Contains(t, err.Error(), "read-only volume is never overwritten")

	for _, msg := range []string{
		`operation 3 failed: drive "rootfs" changed since the snapshot`,
		`operation 3 failed: drive "vol7" changed since the snapshot`,
		`operation 3 failed: snapshot manifest mismatch`,
	} {
		in := errors.New(msg)
		require.Same(t, in, volumeChanged(in, c, false), msg)
	}

	// After --discard-volume-changes the writable volumes were overwritten:
	// the message must not say nothing was modified.
	for _, cfg := range []Config{c, ro} {
		id := "vol0"
		err = volumeChanged(errors.New(`drive "`+id+`" changed since the snapshot`), cfg, true)
		require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
		require.NotContains(t, err.Error(), "not modified")
		require.Contains(t, err.Error(), "already put back")
	}
}

// The artifact's drives must be the VM's: the root disk, then each volume
// under its id and in its mode.
func TestCheckSnapshotDrives(t *testing.T) {
	vols := []VolumeMount{{DiskPath: "/v/a/disk.img"}, {DiskPath: "/v/b/disk.img", ReadOnly: true}}
	drive := func(id string, ro bool) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"drive_id":%q,"is_read_only":%t,"path_on_host":"/x"}`, id, ro))
	}
	require.NoError(t, checkSnapshotDrives([]json.RawMessage{drive("rootfs", false)}, nil))
	require.NoError(t, checkSnapshotDrives([]json.RawMessage{drive("rootfs", false), drive("vol0", false), drive("vol1", true)}, vols))
	for name, drives := range map[string][]json.RawMessage{
		"root only":     {drive("rootfs", false)},
		"one extra":     {drive("rootfs", false), drive("vol0", false), drive("vol1", true), drive("vol2", false)},
		"swapped":       {drive("rootfs", false), drive("vol1", true), drive("vol0", false)},
		"mode differs":  {drive("rootfs", false), drive("vol0", false), drive("vol1", false)},
		"root not root": {drive("vol0", false), drive("rootfs", false), drive("vol1", true)},
		"not an object": {drive("rootfs", false), json.RawMessage(`"vol0"`), drive("vol1", true)},
	} {
		require.Error(t, checkSnapshotDrives(drives, vols), name)
	}
}

// Spark reads every volume opened in place before the VM is Paused: the
// bound of the load grows with their size.
func TestSnapshotLoadTimeoutGrowsWithVolumes(t *testing.T) {
	require.Equal(t, snapshotLoadTimeout, snapshotLoadTimeoutFor(Config{}))
	disk := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(disk)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(100*snapshotHashRate))
	require.NoError(t, f.Close())
	require.Equal(t, snapshotLoadTimeout+100*time.Second, snapshotLoadTimeoutFor(Config{Volumes: []VolumeMount{{DiskPath: disk}}}))
}

// fakeRestoreSpark is a restore supervisor: it records the load it is sent
// and answers /capabilities and the load operation as told.
type fakeRestoreSpark struct {
	caps    string
	opFault string // the load operation fails with this message

	// disk is the volume; the fake records what it holds when the load
	// arrives.
	disk string

	mu      sync.Mutex
	loads   []json.RawMessage
	atLoad  []string
	state   string
	process *exec.Cmd
}

func (f *fakeRestoreSpark) sentLoads() []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]json.RawMessage(nil), f.loads...)
}

func (f *fakeRestoreSpark) volumeAtLoad() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.atLoad...)
}

func (f *fakeRestoreSpark) mkCmd(t *testing.T, socket string) CommandFunc {
	return func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		listener, err := net.Listen("unix", socket)
		require.NoError(t, err)
		f.state = "NotStarted"
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			switch r.URL.Path {
			case "/":
				_ = json.NewEncoder(w).Encode(map[string]any{"state": f.state})
			case "/capabilities":
				_, _ = w.Write([]byte(f.caps))
			case "/actions":
				var action map[string]string
				_ = json.NewDecoder(r.Body).Decode(&action)
				if action["action_type"] == "Resume" {
					f.state = "Running"
				} else {
					f.state = "Exited"
				}
				w.WriteHeader(http.StatusAccepted)
			case "/snapshot/load":
				var body json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.loads = append(f.loads, body)
				if f.disk != "" {
					held, _ := os.ReadFile(f.disk)
					f.atLoad = append(f.atLoad, string(held))
				}
				if f.opFault != "" {
					f.state = "Failed"
				} else {
					f.state = "Paused"
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"operation_id":1}`))
			case "/operations/1":
				if f.opFault != "" {
					res, _ := json.Marshal(map[string]any{"status": "failed", "result": map[string]string{"fault_code": "SNAPSHOT_FAILED", "fault_message": f.opFault}})
					_, _ = w.Write(res)
					return
				}
				_, _ = w.Write([]byte(`{"status":"succeeded"}`))
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		})}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		f.process = exec.CommandContext(ctx, "sleep", "30")
		t.Cleanup(func() {
			if f.process.Process != nil {
				_ = f.process.Process.Kill()
			}
		})
		return f.process
	}
}

// volumeSnapshotVM is a stopped VM on a network with one volume, and a
// published snapshot of it whose artifact holds the root disk and that
// volume.
func volumeSnapshotVM(t *testing.T) (*FirecrackerManager, *snapshot.Store, *VM, string) {
	t.Helper()
	return volumeSnapshotVMWith(t, false)
}

// snapshotVolumeBytes is what the snapshot's copy of the volume holds.
const snapshotVolumeBytes = "what the snapshot copied"

// volumeSnapshotVMWith is volumeSnapshotVM with the volume mounted
// read-only when readOnly is set. The artifact holds the snapshot's copy of
// the volume as disk-1.bin.
func volumeSnapshotVMWith(t *testing.T, readOnly bool) (*FirecrackerManager, *snapshot.Store, *VM, string) {
	t.Helper()
	m, snaps, v, disks := volumesSnapshotVM(t, testVolume{label: "data", readOnly: readOnly, now: "what the guest wrote", snap: snapshotVolumeBytes})
	return m, snaps, v, disks[0]
}

// testVolume is a volume of volumesSnapshotVM: what its disk holds now and
// what the snapshot holds of it.
type testVolume struct {
	label     string
	readOnly  bool
	now, snap string
}

// volumesSnapshotVM is a stopped VM with the given volumes and a published
// snapshot of it; it returns the volumes' disks in order.
func volumesSnapshotVM(t *testing.T, vols ...testVolume) (*FirecrackerManager, *snapshot.Store, *VM, []string) {
	t.Helper()
	root := isolateRuntimeDir(t)
	snaps, err := snapshot.Open(filepath.Join(root, "snapshots"), snapshot.Limits{})
	require.NoError(t, err)
	m := NewFirecrackerManager(filepath.Join(root, "missing-spark"), filepath.Join(root, "kernel"), WithFCSnapshotStore(snaps))
	m.fcCapsOnce.Do(func() { m.fcCaps = fcCapabilities{GIC: "v3", declared: true} })

	var disks []string
	var mounts []VolumeMount
	drives := []any{map[string]any{"drive_id": "rootfs", "is_root_device": true}}
	data := []byte("ram")
	sum := sha256.Sum256(data)
	components := map[string]any{"ram.bin": map[string]any{"size": len(data), "sha256": hex.EncodeToString(sum[:])}}
	for i, tv := range vols {
		disk := filepath.Join(root, "volumes", tv.label, "disk.img")
		require.NoError(t, os.MkdirAll(filepath.Dir(disk), 0o700))
		require.NoError(t, os.WriteFile(disk, []byte(tv.now), 0o600))
		disks = append(disks, disk)
		mounts = append(mounts, VolumeMount{DiskPath: disk, GuestPath: "/" + tv.label, Label: tv.label, ReadOnly: tv.readOnly})
		drives = append(drives, map[string]any{"drive_id": volumeDriveID(i), "is_read_only": tv.readOnly})
		volSum := sha256.Sum256([]byte(tv.snap))
		components[snapshotVolumeComponent(i)] = map[string]any{"size": len(tv.snap), "sha256": hex.EncodeToString(volSum[:])}
	}
	v, err := m.store.Create(Config{Memory: "256M", CPUs: 1, ImagePath: "/img", ImageKernel: imageKernelJerboa,
		NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24",
		Volumes: mounts})
	require.NoError(t, err)
	v.State = StateStopped
	close(v.done)

	mac := nativeGuestMAC(v.ID)
	res, err := snaps.Reserve("snap", 1)
	require.NoError(t, err)
	dir := res.ArtifactPath()
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ram.bin"), data, 0o600))
	for i, tv := range vols {
		require.NoError(t, os.WriteFile(filepath.Join(dir, snapshotVolumeComponent(i)), []byte(tv.snap), 0o600))
	}
	manifest, err := json.Marshal(map[string]any{
		"format_version": 1,
		"compatibility":  map[string]any{"host": "test"},
		"config": map[string]any{
			"machine-config":     map[string]any{"vcpu_count": 1, "mem_size_mib": 256},
			"drives":             drives,
			"network-interfaces": []any{map[string]any{"iface_id": "eth0", "guest_mac": mac, "backend": "unix-stream"}},
		},
		"components": components,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o600))
	subnet, err := snapshotSubnet(v.Cfg)
	require.NoError(t, err)
	_, err = res.Publish(snapshot.Info{
		VMID: v.ID, Backend: snapshotBackend, Memory: v.Cfg.Memory, CPUs: 1, ConfigSHA256: snapshotConfigDigest(v),
		Network: snapshot.NetworkInfo{Name: v.Cfg.NetworkName, Subnet: subnet, Gateway: v.Cfg.GatewayIP, IP: v.Cfg.IPAddress, MAC: mac},
	}, nil)
	require.NoError(t, err)
	return m, snaps, v, disks
}

// requireRolledBack asserts what the user sees after a refused restore: the
// VM is stopped with no VMM, nothing is journaled, and the volume holds what
// it held.
func requireRolledBack(t *testing.T, m *FirecrackerManager, snaps *snapshot.Store, v *VM, f *fakeRestoreSpark, disk string) {
	t.Helper()
	require.Equal(t, StateStopped, v.GetState())
	<-v.Done()
	require.Zero(t, v.pid)
	require.Nil(t, v.proc)
	require.NotNil(t, f.process.ProcessState, "the restore's supervisor was not reaped")
	_, err := os.Stat(m.vmSockPath(v.ID))
	require.True(t, os.IsNotExist(err), "the supervisor's socket is left")
	ops, err := snaps.Operations()
	require.NoError(t, err)
	require.Empty(t, ops)
	got, err := os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, "what the guest wrote", string(got))
	persisted, err := m.store.Get(v.ID)
	require.NoError(t, err)
	require.Equal(t, StateStopped, persisted.GetState())
}

// A volume that changed since the snapshot: Spark fails the load naming the
// drive, the restore rolls back, and the error names the volume.
func TestSnapshotRestoreOfAChangedVolumeRollsBack(t *testing.T) {
	m, snaps, v, disk := volumeSnapshotVM(t)
	f := &fakeRestoreSpark{caps: `{"snapshots":true,"snapshot_drive_overrides":true}`, opFault: `drive "vol0" changed since the snapshot`}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

	_, _, artifactPath, err := snaps.Verify("snap")
	require.NoError(t, err)

	err = m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{})
	require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
	require.Contains(t, err.Error(), `volume "data" (mounted at /data)`)
	require.Contains(t, err.Error(), "changed since the snapshot")
	loads := f.sentLoads()
	require.Len(t, loads, 1)
	require.JSONEq(t, fmt.Sprintf(`{"snapshot_path":%q,"drive_overrides":[{"drive_id":"vol0","path_on_host":%q}]}`,
		artifactPath, disk), string(loads[0]))
	requireRolledBack(t, m, snaps, v, f, disk)
	require.NoError(t, snaps.Remove("snap"), "the snapshot is no longer in use")
}

// A Spark that cannot open a drive in place would restore the volume on a
// private copy and drop the guest's writes: the restore is refused before
// the load, and rolled back.
func TestSnapshotRestoreWithVolumesNeedsDriveOverrides(t *testing.T) {
	for name, caps := range map[string]string{
		"not offered": `{"snapshots":true,"snapshot_drive_overrides":false}`,
		"not said":    `{"snapshots":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			m, snaps, v, disk := volumeSnapshotVM(t)
			f := &fakeRestoreSpark{caps: caps}
			m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

			err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{})
			require.ErrorIs(t, err, ErrSnapshotUnsupported)
			require.Contains(t, err.Error(), "snapshot_drive_overrides")
			require.Empty(t, f.sentLoads(), "the snapshot was loaded")
			requireRolledBack(t, m, snaps, v, f, disk)
		})
	}
}

// A VM whose volumes changed since the snapshot is refused before anything
// is launched.
func TestSnapshotRestoreRefusesChangedVolumeSet(t *testing.T) {
	m, snaps, v, _ := volumeSnapshotVM(t)
	launched := false
	m.mkCmd = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		launched = true
		return exec.CommandContext(ctx, "false")
	}
	v.Cfg.Volumes[0].ReadOnly = true
	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{})
	require.ErrorContains(t, err, "configuration differs")
	require.ErrorContains(t, err, "volumes")
	require.False(t, launched)
	require.Equal(t, StateStopped, v.GetState())
	ops, err := snaps.Operations()
	require.NoError(t, err)
	require.Empty(t, ops)
}

// Spark copies each volume into the snapshot, so the quota reserved before
// the capture counts them: a snapshot whose volume does not fit is refused
// before the guest is paused.
func TestSnapshotCreateReservesTheVolumes(t *testing.T) {
	for name, volume := range map[string]int64{"fits": 1 << 20, "does not fit": 64 << 20} {
		t.Run(name, func(t *testing.T) {
			root := isolateRuntimeDir(t)
			// The guest's 256 MiB of RAM and 32 MiB to spare.
			snaps, err := snapshot.Open(filepath.Join(root, "snapshots"), snapshot.Limits{MaxBytes: 288 << 20})
			require.NoError(t, err)
			m := NewFirecrackerManager(filepath.Join(root, "missing-spark"), filepath.Join(root, "kernel"), WithFCSnapshotStore(snaps))
			m.fcCapsOnce.Do(func() { m.fcCaps = fcCapabilities{GIC: "v3", declared: true} })
			disk := filepath.Join(root, "volumes", "data", "disk.img")
			require.NoError(t, os.MkdirAll(filepath.Dir(disk), 0o700))
			f, err := os.Create(disk)
			require.NoError(t, err)
			require.NoError(t, f.Truncate(volume))
			require.NoError(t, f.Close())
			v, err := m.store.Create(Config{Memory: "256M", CPUs: 1, ImagePath: "/img", ImageKernel: imageKernelJerboa,
				NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24",
				Volumes: []VolumeMount{{DiskPath: disk, GuestPath: "/data"}}})
			require.NoError(t, err)
			v.State = StateRunning
			v.Cfg.nativeMAC = nativeGuestMAC(v.ID)

			var mu sync.Mutex
			var actions []string
			listener, err := net.Listen("unix", m.vmSockPath(v.ID))
			require.NoError(t, err)
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/capabilities":
					_, _ = w.Write([]byte(`{"snapshots":true}`))
				case "/":
					_, _ = w.Write([]byte(`{"state":"Running"}`))
				default:
					mu.Lock()
					actions = append(actions, r.URL.Path)
					mu.Unlock()
					// The capture itself is not this test's: refuse it.
					http.Error(w, "not in this test", http.StatusBadRequest)
				}
			})}
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(func() { _ = server.Close() })

			_, err = m.SnapshotCreate(context.Background(), v.ID, "snap")
			require.Error(t, err)
			mu.Lock()
			defer mu.Unlock()
			if volume > 32<<20 {
				require.ErrorIs(t, err, snapshot.ErrQuota)
				require.Empty(t, actions, "the guest was paused for a snapshot that does not fit")
			} else {
				require.NotErrorIs(t, err, snapshot.ErrQuota)
				require.Contains(t, actions, "/actions", "a snapshot that fits was not attempted")
			}
		})
	}
}

// requireVolumeHolds asserts the volume's bytes and that no staged copy is
// left beside it.
func requireVolumeHolds(t *testing.T, disk, want string) {
	t.Helper()
	got, err := os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
	entries, err := os.ReadDir(filepath.Dir(disk))
	require.NoError(t, err)
	require.Len(t, entries, 1, "a staged copy was left beside the volume")
}

// With --discard-volume-changes the snapshot's copy is put back in the
// volume before the load, so Spark finds it as the snapshot left it. Here the
// load then fails for another reason: the restore rolls back, and the volume
// keeps the snapshot's content, which the user asked for.
func TestSnapshotRestoreDiscardsVolumeChanges(t *testing.T) {
	m, snaps, v, disk := volumeSnapshotVM(t)
	f := &fakeRestoreSpark{caps: `{"snapshots":true,"snapshot_drive_overrides":true}`, opFault: "injected load failure", disk: disk}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{DiscardVolumeChanges: true})
	require.ErrorContains(t, err, "injected load failure")
	require.Equal(t, []string{snapshotVolumeBytes}, f.volumeAtLoad(), "the load did not find the snapshot's copy in the volume")
	require.Len(t, f.sentLoads(), 1)
	require.Contains(t, string(f.sentLoads()[0]), `"drive_overrides"`)
	requireVolumeHolds(t, disk, snapshotVolumeBytes)
	require.Equal(t, StateStopped, v.GetState())
	ops, err := snaps.Operations()
	require.NoError(t, err)
	require.Empty(t, ops)
}

// A restore that would be refused anyway overwrites nothing: without
// drive_overrides the volume is left as it is.
func TestSnapshotRestoreDiscardRefusedBeforeOverwriting(t *testing.T) {
	m, snaps, v, disk := volumeSnapshotVM(t)
	f := &fakeRestoreSpark{caps: `{"snapshots":true}`, disk: disk}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{DiscardVolumeChanges: true})
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
	require.Empty(t, f.sentLoads())
	requireRolledBack(t, m, snaps, v, f, disk)
	requireVolumeHolds(t, disk, "what the guest wrote")
}

// A copy that cannot be staged beside the volume (here, its directory is
// read-only) fails the restore before the load, and the volume is as it was.
func TestSnapshotRestoreDiscardFailureLeavesTheVolume(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	m, snaps, v, disk := volumeSnapshotVM(t)
	f := &fakeRestoreSpark{caps: `{"snapshots":true,"snapshot_drive_overrides":true}`, disk: disk}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))
	require.NoError(t, os.Chmod(filepath.Dir(disk), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(disk), 0o700) })

	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{DiscardVolumeChanges: true})
	require.ErrorContains(t, err, `discard changes to volume "data"`)
	require.Empty(t, f.sentLoads(), "the snapshot was loaded onto a volume that was not put back")
	requireRolledBack(t, m, snaps, v, f, disk)
	requireVolumeHolds(t, disk, "what the guest wrote")
}

// A read-only volume is never overwritten: Spark still compares it, and the
// refusal says the flag does not apply to it.
func TestSnapshotRestoreDiscardLeavesReadOnlyVolumes(t *testing.T) {
	m, snaps, v, disk := volumeSnapshotVMWith(t, true)
	f := &fakeRestoreSpark{caps: `{"snapshots":true,"snapshot_drive_overrides":true}`, opFault: `drive "vol0" changed since the snapshot`, disk: disk}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{DiscardVolumeChanges: true})
	require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
	require.Contains(t, err.Error(), "never overwritten")
	require.Contains(t, err.Error(), "no volume was modified")
	require.NotContains(t, err.Error(), "run the restore again")
	// The changed read-only volume refuses the restore before the load.
	require.Empty(t, f.sentLoads())
	requireRolledBack(t, m, snaps, v, f, disk)
	requireVolumeHolds(t, disk, "what the guest wrote")
}

// A VM with a writable volume and a read-only one that another VM changed:
// with --discard-volume-changes the read-only volume is compared first, so
// the restore is refused before the writable volume is overwritten.
func TestSnapshotRestoreDiscardChecksReadOnlyVolumesFirst(t *testing.T) {
	m, _, v, disks := volumesSnapshotVM(t,
		testVolume{label: "data", now: "what the guest wrote", snap: snapshotVolumeBytes},
		testVolume{label: "ref", readOnly: true, now: "changed by another VM", snap: "what the snapshot holds of ref"})
	disk, ro := disks[0], disks[1]
	f := &fakeRestoreSpark{caps: `{"snapshots":true,"snapshot_drive_overrides":true}`, disk: disk}
	m.mkCmd = f.mkCmd(t, m.vmSockPath(v.ID))

	err := m.SnapshotRestore(context.Background(), v.ID, "snap", RestoreOptions{DiscardVolumeChanges: true})
	require.ErrorIs(t, err, ErrSnapshotVolumeChanged)
	require.Contains(t, err.Error(), `volume "ref"`)
	require.Contains(t, err.Error(), "no volume was modified")
	require.Empty(t, f.sentLoads())
	requireVolumeHolds(t, disk, "what the guest wrote")
	requireVolumeHolds(t, ro, "changed by another VM")
	require.Equal(t, StateStopped, v.GetState())
}
