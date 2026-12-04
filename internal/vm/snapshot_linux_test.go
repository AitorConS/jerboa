//go:build linux

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/durable/durabletest"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
)

// fakeFC is an in-process stand-in for upstream Firecracker's API on a VM's
// socket: the guest state machine, the snapshot files it writes and the
// requests it was sent. fail makes "METHOD /path" (or "METHOD /path state")
// answer with an error.
type fakeFC struct {
	t       *testing.T
	m       *FirecrackerManager
	v       *VM
	mu      sync.Mutex
	state   string
	version string
	fail    map[string]bool
	calls   []string
	load    map[string]any
	config  fcExportedConfig
	server  *http.Server
}

func newFakeFC(t *testing.T, m *FirecrackerManager, v *VM, state string) *fakeFC {
	t.Helper()
	f := &fakeFC{t: t, m: m, v: v, state: state, version: "1.16.0", fail: map[string]bool{}}
	f.config.Machine.CPUs = 1
	f.config.Machine.Memory = 256
	f.config.Drives = append(f.config.Drives, struct {
		DriveID    string `json:"drive_id"`
		PathOnHost string `json:"path_on_host"`
		IsRoot     bool   `json:"is_root_device"`
	}{"rootfs", m.rootfsPath(v.ID), true})
	f.config.Networks = append(f.config.Networks, struct {
		IfaceID     string `json:"iface_id"`
		HostDevName string `json:"host_dev_name"`
		GuestMAC    string `json:"guest_mac"`
	}{"eth0", tapDeviceName(v.ID), guestMACFromIP(v.Cfg.IPAddress)})
	f.config.Vsock = &struct {
		GuestCID uint32 `json:"guest_cid"`
		UDSPath  string `json:"uds_path"`
	}{fcGuestCID, fcVsockPath(v.ID)}
	return f
}

func (f *fakeFC) serve() {
	f.t.Helper()
	socket := f.m.vmSockPath(f.v.ID)
	_ = os.Remove(socket)
	l, err := net.Listen("unix", socket)
	require.NoError(f.t, err)
	f.server = &http.Server{Handler: f, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = f.server.Serve(l) }()
	f.t.Cleanup(func() { _ = f.server.Close() })
}

func (f *fakeFC) getState() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// update changes the fake while its server may be answering.
func (f *fakeFC) update(fn func(f *fakeFC)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeFC) loadBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load
}

func (f *fakeFC) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

func (f *fakeFC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	call := r.Method + " " + r.URL.Path
	if s, ok := body["state"].(string); ok {
		call += " " + s
	}
	f.calls = append(f.calls, call)
	if f.fail[call] {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"fault_message":"injected failure of %s"}`, call)
		return
	}
	switch call {
	case "GET /":
		_ = json.NewEncoder(w).Encode(map[string]string{"state": f.state, "id": "anonymous-instance"})
	case "GET /version":
		_ = json.NewEncoder(w).Encode(map[string]string{"firecracker_version": f.version})
	case "GET /vm/config":
		_ = json.NewEncoder(w).Encode(f.config)
	case "PATCH /vm Paused":
		f.state = "Paused"
		w.WriteHeader(http.StatusNoContent)
	case "PATCH /vm Resumed":
		f.state = "Running"
		w.WriteHeader(http.StatusNoContent)
	case "PUT /snapshot/create":
		// Firecracker writes with the process umask; Jerboa makes them private.
		for _, key := range []string{"snapshot_path", "mem_file_path"} {
			path, _ := body[key].(string)
			if err := os.WriteFile(path, []byte(key+" of "+f.v.ID), 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if f.fail["PUT /snapshot/create after writing"] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"fault_message":"injected failure after writing"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "PUT /snapshot/load":
		f.load = body
		f.state = "Paused"
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

type fcSnapEnv struct {
	m        *FirecrackerManager
	snaps    *snapshot.Store
	v        *VM
	host     fcSnapshotHost
	setups   int
	teardown int
	procs    []*exec.Cmd
	fc       *fakeFC // the restore supervisor, once launched
	mkFC     func(*fakeFC)
}

// newFCSnapEnv builds a manager whose host side is simulated: the tap, the
// published ports and the host fingerprint. The VM is running on a network
// with a root disk holding "disk at capture".
func newFCSnapEnv(t *testing.T, store Store) *fcSnapEnv {
	t.Helper()
	root := t.TempDir()
	snaps, err := snapshot.Open(filepath.Join(root, "snapshots"), snapshot.Limits{})
	require.NoError(t, err)
	if store == nil {
		store = NewMemoryStore()
	}
	e := &fcSnapEnv{snaps: snaps, host: fcSnapshotHost{VMM: "firecracker", Arch: "amd64", Kernel: "6.8", CPUVendor: "GenuineIntel", CPUModel: "Test CPU", CPUFlags: []string{"avx2", "sse4_2"}}}
	e.m = NewFirecrackerManager(filepath.Join(root, "firecracker"), filepath.Join(root, "vmlinux"),
		WithFCSnapshotStore(snaps), WithFCStore(store), WithFCDiskDir(filepath.Join(root, "disks")))
	e.m.applyLimits = func(*VM, int) error { return nil }
	setup, teardown, publish, host := snapshotSetupTAP, snapshotTeardownTAP, snapshotPublishPorts, snapshotHostInfo
	t.Cleanup(func() {
		snapshotSetupTAP, snapshotTeardownTAP, snapshotPublishPorts, snapshotHostInfo = setup, teardown, publish, host
	})
	snapshotSetupTAP = func(Config) error { e.setups++; return nil }
	snapshotTeardownTAP = func(Config, string, string) { e.teardown++ }
	snapshotPublishPorts = func(string, string, []network.PortForward) (*network.Forwarder, error) { return nil, nil }
	snapshotHostInfo = func() (fcSnapshotHost, error) { return e.host, nil }

	v, err := store.Create(Config{Memory: "256M", CPUs: 1, ImagePath: "/img", NetworkName: "shared", IPAddress: "172.30.0.5", GatewayIP: "172.30.0.1", SubnetMask: "24"})
	require.NoError(t, err)
	v.Cfg.TapName = tapDeviceName(v.ID)
	v.State = StateRunning
	e.v = v
	require.NoError(t, os.MkdirAll(filepath.Dir(e.m.rootfsPath(v.ID)), 0o700))
	require.NoError(t, os.WriteFile(e.m.rootfsPath(v.ID), []byte("disk at capture"), 0o600))
	e.m.mkCmd = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		fc := newFakeFC(t, e.m, e.v, "Not started")
		if e.mkFC != nil {
			e.mkFC(fc)
		}
		fc.serve()
		e.fc = fc
		cmd := exec.CommandContext(ctx, "sleep", "60")
		e.procs = append(e.procs, cmd)
		return cmd
	}
	t.Cleanup(func() {
		for _, p := range e.procs {
			if p.Process != nil {
				_ = p.Process.Kill()
			}
		}
	})
	return e
}

// running gives the VM a live process and a running fake Firecracker.
func (e *fcSnapEnv) running(t *testing.T) *fakeFC {
	t.Helper()
	fc := newFakeFC(t, e.m, e.v, "Running")
	fc.serve()
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	e.v.mu.Lock()
	e.v.proc = &osProcess{cmd.Process}
	e.v.pid = cmd.Process.Pid
	e.v.mu.Unlock()
	return fc
}

// stop simulates the VM's monitor after a stop: the VMM is gone and its root
// disk deleted.
func (e *fcSnapEnv) stop(t *testing.T) {
	t.Helper()
	e.v.mu.Lock()
	e.v.State = StateStopped
	e.v.proc = nil
	e.v.pid = 0
	select {
	case <-e.v.done:
	default:
		close(e.v.done)
	}
	e.v.mu.Unlock()
	require.NoError(t, os.Remove(e.m.rootfsPath(e.v.ID)))
}

func (e *fcSnapEnv) create(t *testing.T, name string) snapshot.Info {
	t.Helper()
	fc := e.running(t)
	info, err := e.m.SnapshotCreate(context.Background(), e.v.ID, name)
	require.NoError(t, err)
	require.Equal(t, "Running", fc.getState())
	_ = fc.server.Close()
	return info
}

func requireStagingEmpty(t *testing.T, snaps *snapshot.Store) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(snaps.Root(), ".staging"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

func requireFCNoJournal(t *testing.T, snaps *snapshot.Store) {
	t.Helper()
	ops, err := snaps.Operations()
	require.NoError(t, err)
	require.Empty(t, ops)
}

// requireRolledBack checks what every failed restore must leave: a stopped
// VM, no process, disk, socket or journal, and the tap undone if it was made.
func (e *fcSnapEnv) requireRolledBack(t *testing.T) {
	t.Helper()
	require.Equal(t, StateStopped, e.v.GetState())
	<-e.v.Done()
	require.Zero(t, vmPID(e.v))
	for _, p := range e.procs {
		require.NotNil(t, p.ProcessState, "launched Firecracker was reaped")
	}
	for _, path := range []string{e.m.rootfsPath(e.v.ID), e.m.vmSockPath(e.v.ID), fcVsockPath(e.v.ID)} {
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "%s removed", path)
	}
	require.Equal(t, e.setups, e.teardown, "every tap set up was torn down")
	requireFCNoJournal(t, e.snaps)
}

func TestLinuxSnapshotCreateCapturesMemoryStateAndDisk(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	info := e.create(t, "snap")
	require.Equal(t, "firecracker", info.Backend)
	require.Equal(t, "AA:FC:AC:1E:00:05", info.Network.MAC)
	require.Len(t, info.Components, 3)
	requireFCNoJournal(t, e.snaps)
	requireStagingEmpty(t, e.snaps)

	_, artifact, path, err := e.snaps.Verify("snap")
	require.NoError(t, err, "every component is private and matches its digest")
	disk, err := os.ReadFile(filepath.Join(path, fcSnapshotRootfs))
	require.NoError(t, err)
	require.Equal(t, "disk at capture", string(disk))
	var cfg map[string]any
	require.NoError(t, json.Unmarshal(artifact.Manifest.Config, &cfg))
	require.NotContains(t, cfg, "boot-source", "boot arguments carry the environment")
	host, err := fcArtifactHost(info.Compatibility)
	require.NoError(t, err)
	require.Equal(t, "1.16.0", host.VMMVersion)
	require.Equal(t, e.host.CPUFlags, host.CPUFlags)
}

func TestLinuxSnapshotCreateRefusesHugePagesAndForeignDisks(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	fc := e.running(t)
	fc.update(func(f *fakeFC) { f.config.Machine.HugePages = "2M" })
	_, err := e.m.SnapshotCreate(context.Background(), e.v.ID, "snap")
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
	require.ErrorContains(t, err, "huge pages")

	fc.update(func(f *fakeFC) {
		f.config.Machine.HugePages = "None"
		f.config.Drives[0].PathOnHost = "/elsewhere/rootfs.img"
	})
	_, err = e.m.SnapshotCreate(context.Background(), e.v.ID, "snap")
	require.ErrorContains(t, err, "--disk-dir")
	require.False(t, fc.called("PATCH /vm Paused"), "a refused VM is never paused")
	requireFCNoJournal(t, e.snaps)
	_, err = e.snaps.Reserve("snap", 1)
	require.NoError(t, err, "a rejected create leaves no reservation")
}

// A create that fails at any step publishes nothing, leaves no staging or
// journal and returns the guest to Running.
func TestLinuxSnapshotCreateFailureAtEachStep(t *testing.T) {
	for _, step := range []string{"PATCH /vm Paused", "PUT /snapshot/create", "PUT /snapshot/create after writing", "GET /vm/config", "GET /version"} {
		t.Run(step, func(t *testing.T) {
			e := newFCSnapEnv(t, nil)
			fc := e.running(t)
			fc.update(func(f *fakeFC) { f.fail[step] = true })
			_, err := e.m.SnapshotCreate(context.Background(), e.v.ID, "snap")
			require.ErrorContains(t, err, "injected failure")
			require.Equal(t, "Running", fc.getState())
			require.Equal(t, StateRunning, e.v.GetState())
			requireFCNoJournal(t, e.snaps)
			requireStagingEmpty(t, e.snaps)
			entries, err := e.snaps.List()
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

// A guest that cannot be resumed is force-stopped rather than reported as
// running, and the journal is kept for recovery.
func TestLinuxSnapshotCreateResumeFailureForceStops(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	fc := e.running(t)
	fc.update(func(f *fakeFC) { f.fail["PATCH /vm Resumed"] = true })
	_, err := e.m.SnapshotCreate(context.Background(), e.v.ID, "snap")
	require.ErrorContains(t, err, "was published, but resume after snapshot failed")
	require.ErrorContains(t, err, "force-stopped")
	require.Equal(t, StateStopping, e.v.GetState())
	_, err = e.snaps.Get("snap")
	require.NoError(t, err, "the capture itself is complete and published")
	ops, err := e.snaps.Operations()
	require.NoError(t, err)
	require.Len(t, ops, 1, "the capture stays journalled until the guest is settled")
}

func TestLinuxSnapshotRestoreResumesInPlace(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	e.v.Cfg.PortMaps = []PortMap{{HostPort: 18080, GuestPort: 8080, Protocol: "tcp"}}
	e.create(t, "snap")
	e.stop(t)
	published := 0
	snapshotPublishPorts = func(ip, bridge string, _ []network.PortForward) (*network.Forwarder, error) {
		require.Equal(t, "172.30.0.5", ip)
		published++
		return nil, nil
	}

	require.NoError(t, e.m.SnapshotRestore(context.Background(), e.v.ID, "snap"))
	require.Equal(t, StateRunning, e.v.GetState())
	require.Equal(t, 1, e.setups)
	require.Equal(t, 1, published)
	requireFCNoJournal(t, e.snaps)
	disk, err := os.ReadFile(e.m.rootfsPath(e.v.ID))
	require.NoError(t, err)
	require.Equal(t, "disk at capture", string(disk), "the root disk is the captured one")
	require.Equal(t, "Running", e.fc.getState())
	load := e.fc.loadBody()
	_, path, _ := strings.Cut(load["snapshot_path"].(string), e.snaps.Root())
	require.Equal(t, "/snap/vm.snapshot/vmstate", path)
	require.Equal(t, false, load["resume_vm"])
	require.NotContains(t, load, "network_overrides", "the tap is the recorded one")
	require.NotContains(t, load, "vsock_override", "the vsock socket is the recorded one")

	// The restored VMM is monitored like a started one: its exit stops the VM
	// and removes the disk.
	require.NoError(t, e.m.Kill(context.Background(), e.v.ID))
	waitDone(t, e.v)
	require.Eventually(t, func() bool { _, err := os.Stat(e.m.rootfsPath(e.v.ID)); return os.IsNotExist(err) }, 10*time.Second, 10*time.Millisecond)
}

func TestLinuxSnapshotRestoreOverridesMovedDevices(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	fc := e.running(t)
	fc.update(func(f *fakeFC) { f.config.Vsock.UDSPath = "/old/runtime/fc-vsock.sock" })
	_, err := e.m.SnapshotCreate(context.Background(), e.v.ID, "snap")
	require.NoError(t, err)
	_ = fc.server.Close()
	e.stop(t)
	require.NoError(t, e.m.SnapshotRestore(context.Background(), e.v.ID, "snap"))
	require.Equal(t, map[string]any{"uds_path": fcVsockPath(e.v.ID)}, e.fc.loadBody()["vsock_override"])
	_ = e.m.Kill(context.Background(), e.v.ID)
	waitDone(t, e.v)
}

// A restore that fails at any step rolls back to stopped and releases what
// it prepared on the host.
func TestLinuxSnapshotRestoreFailureAtEachStep(t *testing.T) {
	cases := map[string]func(e *fcSnapEnv){
		"tap": func(e *fcSnapEnv) {
			snapshotSetupTAP = func(Config) error { e.setups++; return errors.New("injected failure of the tap") }
		},
		"launch": func(e *fcSnapEnv) {
			e.m.mkCmd = func(context.Context, string, ...string) *exec.Cmd {
				return exec.Command("/nonexistent/injected failure")
			}
		},
		"version":       func(e *fcSnapEnv) { e.mkFC = func(fc *fakeFC) { fc.fail["GET /version"] = true } },
		"other version": func(e *fcSnapEnv) { e.mkFC = func(fc *fakeFC) { fc.version = "1.17.0" } },
		"metrics": func(e *fcSnapEnv) {
			e.m.metricsDir = filepath.Join(e.snaps.Root(), "..", "metrics")
			e.mkFC = func(fc *fakeFC) { fc.fail["PUT /metrics"] = true }
		},
		"load":   func(e *fcSnapEnv) { e.mkFC = func(fc *fakeFC) { fc.fail["PUT /snapshot/load"] = true } },
		"resume": func(e *fcSnapEnv) { e.mkFC = func(fc *fakeFC) { fc.fail["PATCH /vm Resumed"] = true } },
		"limits": func(e *fcSnapEnv) {
			e.v.Cfg.CPUShares = 2
			e.m.applyLimits = func(*VM, int) error { return errors.New("injected failure of the limits") }
		},
		"publish": func(e *fcSnapEnv) {
			snapshotPublishPorts = func(string, string, []network.PortForward) (*network.Forwarder, error) {
				return nil, errors.New("injected failure of the ports")
			}
		},
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			e := newFCSnapEnv(t, nil)
			// Published ports are part of the snapshot's identity, so the VM
			// has them from the capture on.
			e.v.Cfg.PortMaps = []PortMap{{HostPort: 18080, GuestPort: 8080, Protocol: "tcp"}}
			e.create(t, "snap")
			e.stop(t)
			inject(e)
			err := e.m.SnapshotRestore(context.Background(), e.v.ID, "snap")
			require.Error(t, err)
			if name == "other version" {
				require.ErrorContains(t, err, "taken with Firecracker 1.16.0; this host runs 1.17.0")
			} else if name != "launch" {
				require.ErrorContains(t, err, "injected failure")
			}
			e.requireRolledBack(t)
			require.NoError(t, e.snaps.Remove("snap"), "the snapshot is no longer in use")
		})
	}
}

func TestLinuxSnapshotRestoreRefusesIncompatibleHost(t *testing.T) {
	for name, change := range map[string]func(h *fcSnapshotHost){
		"arch":    func(h *fcSnapshotHost) { h.Arch = "arm64" },
		"vendor":  func(h *fcSnapshotHost) { h.CPUVendor = "AuthenticAMD" },
		"feature": func(h *fcSnapshotHost) { h.CPUFlags = []string{"sse4_2"} },
		"kernel":  func(h *fcSnapshotHost) { h.Kernel = "6.11" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newFCSnapEnv(t, nil)
			e.create(t, "snap")
			e.stop(t)
			change(&e.host)
			err := e.m.SnapshotRestore(context.Background(), e.v.ID, "snap")
			require.ErrorContains(t, err, "this host")
			require.Empty(t, e.procs, "nothing is launched for an incompatible snapshot")
			require.Zero(t, e.setups)
			require.Equal(t, StateStopped, e.v.GetState())
			requireFCNoJournal(t, e.snaps)
		})
	}
}

func TestLinuxSnapshotRestoreRefusesOtherDiskDir(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	e.create(t, "snap")
	e.stop(t)
	e.m.diskDir = t.TempDir()
	require.ErrorContains(t, e.m.SnapshotRestore(context.Background(), e.v.ID, "snap"), "--disk-dir")
	require.Empty(t, e.procs)
}

func TestLinuxSnapshotRestoreRejectsTamperedArtifact(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	e.create(t, "snap")
	e.stop(t)
	disk := filepath.Join(e.snaps.Root(), "snap", snapshot.ArtifactName, fcSnapshotRootfs)
	require.NoError(t, os.WriteFile(disk, []byte("disk changed later"), 0o600))
	require.ErrorIs(t, e.m.SnapshotRestore(context.Background(), e.v.ID, "snap"), snapshot.ErrIntegrity)
	require.Empty(t, e.procs)
	require.Equal(t, StateStopped, e.v.GetState())
}

// Persisting the VM's state can fail at every step of every write a restore
// makes. Whatever fails, the restore either succeeds with the running state
// on disk or rolls back, and a daemon restarted on what is on disk recovers
// to a stopped VM without help.
func TestFaults_LinuxSnapshotRestoreStateWrites(t *testing.T) {
	dir := t.TempDir()
	count := func() int {
		e := newFCSnapEnv(t, restored(t, filepath.Join(dir, "count")))
		e.create(t, "snap")
		e.stop(t)
		n := durabletest.Count(t, nil, func() { require.NoError(t, e.m.SnapshotRestore(context.Background(), e.v.ID, "snap")) })
		_ = e.m.Kill(context.Background(), e.v.ID)
		waitStoppedOnDisk(t, filepath.Join(dir, "count"), e.v.ID)
		return n
	}()
	require.Positive(t, count)
	for nth := range count {
		for _, f := range durabletest.Failures() {
			t.Run(fmt.Sprintf("write-%d/%s", nth, f.Name), func(t *testing.T) {
				storeDir := filepath.Join(t.TempDir(), "vms")
				e := newFCSnapEnv(t, restored(t, storeDir))
				require.NoError(t, e.m.store.Save(e.v))
				e.create(t, "snap")
				e.stop(t)
				require.NoError(t, e.m.store.Save(e.v))
				durabletest.Inject(t, f, nth, nil)
				err := e.m.SnapshotRestore(context.Background(), e.v.ID, "snap")
				durable.SetFault(nil)
				if err == nil {
					require.Equal(t, StateRunning, e.v.GetState())
					_ = e.m.Kill(context.Background(), e.v.ID)
					waitStoppedOnDisk(t, storeDir, e.v.ID)
					return
				}
				require.Equal(t, StateStopped, e.v.GetState())
				for _, p := range e.procs {
					require.NotNil(t, p.ProcessState, "launched Firecracker was reaped")
				}
				// A daemon restarted on what is on disk ends with the VM
				// stopped and nothing left to recover.
				after := restored(t, storeDir)
				e.m.store = after
				require.NoError(t, e.m.RecoverSnapshotOperations(context.Background()))
				got, err := after.Get(e.v.ID)
				require.NoError(t, err)
				require.Equal(t, StateStopped, got.GetState())
				requireFCNoJournal(t, e.snaps)
				requireStagingEmpty(t, e.snaps)
			})
		}
	}
}

// supervisorFor starts a process that owns the VM's API socket by its
// command line, as a restore supervisor left by a crashed daemon does.
// The process is reaped as soon as it exits, so recovery sees it gone.
func supervisorFor(t *testing.T, m *FirecrackerManager, id string) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 60; :", "--api-sock", m.vmSockPath(id))
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	require.Eventually(t, func() bool { return processOwnsVM(cmd.Process.Pid, id) }, 5*time.Second, 10*time.Millisecond)
	return cmd, exited
}

// waitStoppedOnDisk waits for the registry file to record the VM stopped:
// the monitor writes it after the VM's done channel closes.
func waitStoppedOnDisk(t *testing.T, storeDir, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(storeDir, id, "state.json"))
		var st vmState
		return err == nil && json.Unmarshal(data, &st) == nil && st.State == StateStopped
	}, 15*time.Second, 10*time.Millisecond, "the registry never recorded the stop")
}

func TestLinuxRecoverInterruptedRestore(t *testing.T) {
	for _, guest := range []string{"Running", "Paused"} {
		t.Run(guest, func(t *testing.T) {
			storeDir := filepath.Join(t.TempDir(), "vms")
			e := newFCSnapEnv(t, restored(t, storeDir))
			e.create(t, "snap")
			e.stop(t)
			require.NoError(t, os.WriteFile(e.m.rootfsPath(e.v.ID), []byte("restored disk"), 0o600))
			require.NoError(t, e.v.beginRestore())
			require.NoError(t, e.m.store.Save(e.v))
			sup, exited := supervisorFor(t, e.m, e.v.ID)
			require.NoError(t, e.snaps.WriteOperation(snapshot.Operation{Kind: snapshot.OperationRestore, VMID: e.v.ID, Snapshot: "snap", Phase: "resuming", PID: sup.Process.Pid}))
			fc := newFakeFC(t, e.m, e.v, guest)
			fc.serve()

			after := restored(t, storeDir)
			e.m.store = after
			require.NoError(t, e.m.RecoverSnapshotOperations(context.Background()))
			got, err := after.Get(e.v.ID)
			require.NoError(t, err)
			requireFCNoJournal(t, e.snaps)
			if guest == "Running" {
				require.Equal(t, StateRunning, got.GetState(), "a resumed guest is adopted")
				require.Equal(t, sup.Process.Pid, vmPID(got))
				// The adopted VM is watched: its exit is recorded.
				_ = sup.Process.Kill()
				waitStoppedOnDisk(t, storeDir, e.v.ID)
				return
			}
			require.Equal(t, StateStopped, got.GetState())
			require.True(t, got.DaemonRecovered)
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				t.Fatal("the interrupted restore's supervisor was not terminated")
			}
			_, err = os.Stat(e.m.rootfsPath(e.v.ID))
			require.True(t, os.IsNotExist(err), "the restored disk is removed")
			require.Equal(t, 1, e.teardown, "the tap is torn down")
		})
	}
}

// A process that merely reuses the PID of the crashed restore's supervisor is
// never signaled.
func TestLinuxRecoverInterruptedRestoreSparesForeignPID(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	e.create(t, "snap")
	e.stop(t)
	require.NoError(t, e.v.beginRestore())
	other := exec.Command("sleep", "60")
	require.NoError(t, other.Start())
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	require.NoError(t, e.snaps.WriteOperation(snapshot.Operation{Kind: snapshot.OperationRestore, VMID: e.v.ID, Snapshot: "snap", Phase: "loading", PID: other.Process.Pid}))
	require.NoError(t, e.m.RecoverSnapshotOperations(context.Background()))
	require.Equal(t, StateStopped, e.v.GetState())
	require.True(t, processAlive(other.Process.Pid))
}

func TestLinuxRecoverInterruptedCapture(t *testing.T) {
	e := newFCSnapEnv(t, nil)
	fc := e.running(t)
	fc.update(func(f *fakeFC) {
		f.state = "Paused"
		f.fail["PATCH /vm Resumed"] = true
	})
	require.NoError(t, e.snaps.WriteOperation(snapshot.Operation{Kind: snapshot.OperationCreate, VMID: e.v.ID, Snapshot: "snap", Phase: "capturing"}))
	res, err := e.snaps.Reserve("snap", 1)
	require.NoError(t, err)
	_ = res
	require.ErrorContains(t, e.m.RecoverSnapshotOperations(context.Background()), "injected failure")
	ops, err := e.snaps.Operations()
	require.NoError(t, err)
	require.Len(t, ops, 1, "failed recovery keeps its record for the next start")

	fc.update(func(f *fakeFC) { delete(f.fail, "PATCH /vm Resumed") })
	require.NoError(t, e.m.RecoverSnapshotOperations(context.Background()))
	require.Equal(t, "Running", fc.getState())
	requireFCNoJournal(t, e.snaps)
	requireStagingEmpty(t, e.snaps)
}

func TestCheckFCSnapshotHost(t *testing.T) {
	base := fcSnapshotHost{VMM: "firecracker", VMMVersion: "1.16.0", Arch: "amd64", Kernel: "6.8", CPUVendor: "GenuineIntel", CPUFlags: []string{"avx2", "sse4_2"}}
	more := base
	more.CPUFlags = []string{"avx2", "avx512f", "sse4_2"}
	require.NoError(t, checkFCSnapshotHost(base, base))
	require.NoError(t, checkFCSnapshotHost(base, more), "a host with more features runs the guest")
	require.ErrorContains(t, checkFCSnapshotHost(more, base), "lacks features the snapshot's guest may use (avx512f)")
	other := base
	other.VMM = "spark"
	require.ErrorContains(t, checkFCSnapshotHost(other, base), "not taken by Firecracker")
}

func TestParseCPUInfo(t *testing.T) {
	var x86 fcSnapshotHost
	parseCPUInfo(strings.NewReader("processor\t: 0\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R)\nflags\t\t: sse4_2 avx2 avx2 fpu\n\nprocessor\t: 1\nvendor_id\t: Other\n"), &x86)
	require.Equal(t, "GenuineIntel", x86.CPUVendor)
	require.Equal(t, "Intel(R) Xeon(R)", x86.CPUModel)
	require.Equal(t, []string{"avx2", "fpu", "sse4_2"}, x86.CPUFlags)

	var arm fcSnapshotHost
	parseCPUInfo(strings.NewReader("processor\t: 0\nFeatures\t: fp asimd aes\nCPU implementer\t: 0x41\nCPU part\t: 0xd0c\n\n"), &arm)
	require.Equal(t, "0x41", arm.CPUVendor)
	require.Equal(t, "part 0xd0c", arm.CPUModel)
	require.Equal(t, []string{"aes", "asimd", "fp"}, arm.CPUFlags)

	require.Equal(t, "6.8", kernelMajorMinor("6.8.0-45-generic"))
	require.Equal(t, "5.15", kernelMajorMinor("5.15.167.4-microsoft-standard-WSL2"))
	require.Equal(t, "6.12", kernelMajorMinor("6.12rc1"))
}

func TestReadFCSnapshotHost(t *testing.T) {
	h, err := readFCSnapshotHost()
	require.NoError(t, err)
	require.NotEmpty(t, h.CPUVendor)
	require.NotEmpty(t, h.CPUFlags)
	require.Regexp(t, `^\d+\.\d+$`, h.Kernel)
}

// A snapshot whose manifest config or compatibility record is malformed is
// refused as an integrity failure before anything is launched.
func TestLinuxSnapshotRestoreRejectsMalformedManifest(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "vmlinux", WithFCDiskDir(t.TempDir()))
	v := &VM{ID: "0123456789ab", Cfg: Config{Memory: "256M", CPUs: 1, IPAddress: "172.30.0.5"}}
	mac := snapshotGuestMAC(v)
	components := map[string]snapshot.Component{fcSnapshotState: {}, fcSnapshotMemory: {}, fcSnapshotRootfs: {}}
	for name, a := range map[string]snapshot.Artifact{
		"config not JSON":       {Manifest: snapshot.Manifest{Components: components, Config: []byte(`{"drives":`)}},
		"config wrong types":    {Manifest: snapshot.Manifest{Components: components, Config: []byte(`{"drives":"rootfs"}`)}},
		"no network device":     {Manifest: snapshot.Manifest{Components: components, Config: []byte(`{"drives":[{"is_root_device":true,"path_on_host":"` + m.rootfsPath(v.ID) + `"}]}`)}},
		"compat not JSON":       {Manifest: snapshot.Manifest{Components: components, Config: fcConfigJSON(m, v, mac), Compatibility: []byte(`[`)}},
		"compat flags unsorted": {Manifest: snapshot.Manifest{Components: components, Config: fcConfigJSON(m, v, mac), Compatibility: []byte(`{"vmm":"firecracker","cpu_flags":["b","a"]}`)}},
		"missing component":     {Manifest: snapshot.Manifest{Components: map[string]snapshot.Component{fcSnapshotState: {}}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, m.checkRestoreArtifact(v, a, mac))
		})
	}
}

func fcConfigJSON(m *FirecrackerManager, v *VM, mac string) []byte {
	return []byte(fmt.Sprintf(`{"machine-config":{"vcpu_count":1,"mem_size_mib":256},"drives":[{"is_root_device":true,"path_on_host":%q}],"network-interfaces":[{"iface_id":"eth0","guest_mac":%q}]}`, m.rootfsPath(v.ID), mac))
}

// FuzzParseCPUInfo: whatever /proc/cpuinfo holds, parsing never panics and
// yields a sorted, duplicate-free feature list, which restore relies on.
func FuzzParseCPUInfo(f *testing.F) {
	f.Add("processor\t: 0\nvendor_id\t: GenuineIntel\nflags\t: b a a\n\n")
	f.Add("Features\t: fp asimd\nCPU implementer\t: 0x41\nCPU part\t: 0xd0c\n")
	f.Add(":\n::\nflags:\n\n\n")
	f.Fuzz(func(t *testing.T, data string) {
		var h fcSnapshotHost
		parseCPUInfo(strings.NewReader(data), &h)
		for i := 1; i < len(h.CPUFlags); i++ {
			if h.CPUFlags[i-1] >= h.CPUFlags[i] {
				t.Fatalf("flags not sorted and unique: %q", h.CPUFlags)
			}
		}
		_ = kernelMajorMinor(data)
	})
}

// FuzzFCSnapshotRecords: the compatibility record and config read back from
// the store never panic the checks that use them.
func FuzzFCSnapshotRecords(f *testing.F) {
	f.Add([]byte(`{"vmm":"firecracker","arch":"amd64","cpu_vendor":"x","cpu_flags":["a","b"]}`), []byte(`{"drives":[],"network-interfaces":[]}`))
	f.Add([]byte(`null`), []byte(`{"machine-config":{"huge_pages":"2M"}}`))
	f.Fuzz(func(t *testing.T, compat, config []byte) {
		m := NewFirecrackerManager("firecracker", "vmlinux", WithFCDiskDir("/disks"))
		v := &VM{ID: "0123456789ab", Cfg: Config{Memory: "256M", IPAddress: "172.30.0.5"}}
		if h, err := fcArtifactHost(compat); err == nil {
			_ = checkFCSnapshotHost(h, fcSnapshotHost{VMM: "firecracker", Arch: "amd64", CPUFlags: []string{"a"}})
		}
		var cfg fcExportedConfig
		if json.Unmarshal(config, &cfg) == nil {
			_ = m.checkFCConfig(cfg, v, snapshotGuestMAC(v))
		}
	})
}
