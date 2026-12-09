//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
)

// snapshotBackend is recorded in every Spark snapshot; restore requires it.
// The fork captures RAM, vCPU/GIC, VirtIO state and the ephemeral root disk
// into its own artifact; the daemon recreates the switch link, service DNS,
// aliases and publications.
const snapshotBackend = "firecracker-hvf"

func snapshotGuestMAC(v *VM) string { return nativeGuestMAC(v.ID) }

// snapshotPlatformEligible refuses what Spark cannot snapshot, from what it
// says in --capabilities on this host.
func snapshotPlatformEligible(c Config, caps fcCapabilities) error {
	if c.EmulateX86 {
		return fmt.Errorf("%w: x86 emulation is not a Spark configuration", ErrSnapshotUnsupported)
	}
	// A VM recorded before the C kernel was removed no longer starts, and a
	// snapshot of one would restore a kernel Jerboa no longer runs.
	if c.ImageKernel != imageKernelJerboa {
		return fmt.Errorf("%w: a VM of the C kernel, which Jerboa no longer runs; rebuild its image and create the VM again", ErrSnapshotUnsupported)
	}
	// A snapshot holds the registers of a GICv3. Spark refuses one on a host
	// whose VMs get a GICv2 (the GIC-400 of a Raspberry Pi 4 or 5), though
	// it still says it offers snapshots; saying so here names the host as
	// the reason before the VM is paused.
	if caps.GIC == "v2" {
		return fmt.Errorf("%w: this host gives VMs a GICv2 interrupt controller, and Spark snapshots only a GICv3", ErrSnapshotUnsupported)
	}
	if !snapshotsQualifiedHere {
		return fmt.Errorf("%w: snapshots of a VM of the jerboa kernel are not yet qualified on Windows", ErrSnapshotUnsupported)
	}
	return nil
}

// requireSnapshotsOffered asks the running supervisor of a VM whether it
// captures one on this host: Spark says so in its API's /capabilities, not
// in --capabilities. A GICv2 host still says yes and refuses the capture, so
// snapshotPlatformEligible checks the GIC as well. Restore has no running
// supervisor to ask; Spark refuses the load itself where it cannot.
func requireSnapshotsOffered(ctx context.Context, socket string) error {
	client, transport := nativeFCStateClient(socket)
	defer transport.CloseIdleConnections()
	// Its own bound, longer than the status client's: a supervisor busy for a
	// moment (a loaded host, a guest just resumed) is not a refusal.
	client.Timeout = snapshotCapsTimeout
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/capabilities", nil)
	if err != nil {
		return fmt.Errorf("build capabilities request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ask the VMM for its capabilities: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: this Spark build does not offer snapshots on this host (its API has no /capabilities)", ErrSnapshotUnsupported)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ask the VMM for its capabilities: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, snapshotCapsMaxBytes))
	if err != nil {
		return fmt.Errorf("read the VMM's capabilities: %w", err)
	}
	offered, err := parseSnapshotsCapability(body)
	if err != nil {
		return err
	}
	if !offered {
		return fmt.Errorf("%w: this Spark build does not offer snapshots on this host", ErrSnapshotUnsupported)
	}
	return nil
}

// snapshotsQualifiedHere is whether Spark's snapshot of a v1 guest of the
// Rust kernel, with its control channel and network, has been qualified on
// this platform: it has on macOS (HVF) and Linux (KVM). On Windows (WHP) the
// qualification has not run yet, so snapshots are refused there with that
// reason. VMs with volumes are refused on every platform (snapshotEligible):
// Spark restores a drive as a private copy, so the guest's writes after a
// restore would not reach the volume.
var snapshotsQualifiedHere = runtime.GOOS != "windows"

// snapshotCapsTimeout bounds the question; tests shorten it.
var snapshotCapsTimeout = 5 * time.Second

// snapshotCapsMaxBytes bounds the answer read from the VMM.
const snapshotCapsMaxBytes = 1 << 20

// parseSnapshotsCapability reads "snapshots" from a VMM's /capabilities. Only
// the JSON value true under exactly that key offers them (a struct field
// would also match "Snapshots" or "SNAPSHOTS"); a missing key or any other
// value does not.
func parseSnapshotsCapability(body []byte) (bool, error) {
	var caps map[string]json.RawMessage
	if err := json.Unmarshal(body, &caps); err != nil {
		return false, fmt.Errorf("decode the VMM's capabilities: %w", err)
	}
	return string(caps["snapshots"]) == "true", nil
}

func (m *FirecrackerManager) prepareSnapshotCapture(ctx context.Context, v *VM, socket string) (snapshotCapture, error) {
	mac := v.Cfg.nativeMAC
	if mac == "" || mac != nativeGuestMAC(v.ID) {
		return snapshotCapture{}, fmt.Errorf("shared network link is not prepared")
	}
	if err := requireSnapshotsOffered(ctx, socket); err != nil {
		return snapshotCapture{}, err
	}
	s, err := readNativeFCState(ctx, socket)
	if err != nil {
		return snapshotCapture{}, fmt.Errorf("guest is not Running: %w", err)
	}
	if s.State != "Running" {
		return snapshotCapture{}, fmt.Errorf("guest is not Running (state %q)", s.State)
	}
	mem, err := parseMiB(v.Cfg.Memory)
	if err != nil {
		return snapshotCapture{}, err
	}
	cfg := v.Cfg
	return snapshotCapture{
		mac:      mac,
		estimate: int64(mem)<<20 + fileSize(m.rootfsPath(v.ID)) + fileSize(m.kernelImage) + 1<<20,
		capture: func(ctx context.Context, dst string) error {
			op, err := nativeFCAccepted(ctx, socket, "/snapshot/create", map[string]string{"snapshot_path": dst})
			if err != nil {
				return err
			}
			if err := waitNativeFCOperation(ctx, socket, op, snapshotCaptureTimeout); err != nil {
				return fmt.Errorf("capture: %w", err)
			}
			return nil
		},
		check: func(a snapshot.Artifact) error { return checkSnapshotManifest(a, cfg, mac) },
	}, nil
}

func (m *FirecrackerManager) pauseSnapshotGuest(ctx context.Context, socket string) error {
	if _, err := nativeFCAccepted(ctx, socket, "/actions", map[string]string{"action_type": "Pause"}); err != nil {
		return err
	}
	if err := waitNativeFCState(ctx, socket, snapshotStateTimeout, "Paused"); err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	return nil
}

func (m *FirecrackerManager) resumeSnapshotGuest(ctx context.Context, socket string) error {
	if _, err := nativeFCAccepted(ctx, socket, "/actions", map[string]string{"action_type": "Resume"}); err != nil {
		return err
	}
	return waitNativeFCState(ctx, socket, snapshotStateTimeout, "Running")
}

// settleSnapshotGuest returns a guest a capture paused to Running.
func (m *FirecrackerManager) settleSnapshotGuest(ctx context.Context, socket string) error {
	s, err := readNativeFCState(ctx, socket)
	if err != nil {
		return err
	}
	switch s.State {
	case "Running":
		return nil
	case "Paused":
	default:
		// A capture canceled by our own timeout still settles to Paused.
		if err := waitNativeFCState(ctx, socket, snapshotCaptureTimeout, "Paused", "Running"); err != nil {
			return err
		}
		if s, err = readNativeFCState(ctx, socket); err == nil && s.State == "Running" {
			return nil
		}
	}
	return m.resumeSnapshotGuest(ctx, socket)
}

func (m *FirecrackerManager) awaitSnapshotGuestSettled(ctx context.Context, socket string, timeout time.Duration) error {
	return waitNativeFCState(ctx, socket, timeout, "Paused", "Running")
}

func (m *FirecrackerManager) snapshotGuestRunning(ctx context.Context, socket string) bool {
	s, err := readNativeFCState(ctx, socket)
	return err == nil && s.State == "Running"
}

func (m *FirecrackerManager) stopRestoringGuest(socket string) { stopNativeGuest(socket) }

func snapshotSupervisorOwned(pid int, id string) bool { return processIsNativeFCSupervisor(pid, id) }

func (m *FirecrackerManager) checkRestoreArtifact(v *VM, a snapshot.Artifact, mac string) error {
	return checkSnapshotManifest(a, v.Cfg, mac)
}

func (m *FirecrackerManager) prepareRestoreHost(v *VM, info snapshot.Info, _ string) (func(), error) {
	cleanup, err := m.prepareFCHost(v)
	if err != nil {
		return cleanup, fmt.Errorf("host network: %w", err)
	}
	if v.Cfg.nativeMAC != info.Network.MAC {
		return cleanup, fmt.Errorf("prepared MAC %s does not match snapshot MAC %s", v.Cfg.nativeMAC, info.Network.MAC)
	}
	return cleanup, nil
}

func nativeRestoreNetwork(v *VM, noPeerControl bool) ([]nativeFCNetwork, map[string]any) {
	netCfg := []nativeFCNetwork{{IfaceID: "eth0", Backend: "unix-stream", GuestMAC: v.Cfg.nativeMAC, SocketPath: v.Cfg.nativeSocket}}
	security := map[string]any{"version": 1, "unix_stream": v.Cfg.nativeSocket}
	if v.Cfg.nativeControl != "" && !noPeerControl {
		security["unix_control"] = v.Cfg.nativeControl
	}
	return netCfg, security
}

func (m *FirecrackerManager) launchRestoreSupervisor(ctx context.Context, v *VM, name, socket string) (restoreLaunch, error) {
	var launch restoreLaunch
	netCfg, security := nativeRestoreNetwork(v, m.noPeerControl.Load())
	workDir, err := os.MkdirTemp("", "jerboa-fc-"+v.ID+"-")
	if err != nil {
		return launch, fmt.Errorf("supervisor work dir: %w", err)
	}
	launch.workDir = workDir
	launch.cfgPath = filepath.Join(workDir, "config.json")
	record, _ := json.MarshalIndent(map[string]any{"snapshot": name, "network-interfaces": netCfg, "security": security}, "", "  ")
	if err := os.WriteFile(launch.cfgPath, record, 0o600); err != nil {
		return launch, fmt.Errorf("supervisor record: %w", err)
	}
	_ = os.Remove(socket)
	cmd := m.mkCmd(ctx, m.fcBin, "--api-sock", socket)
	cmd.Stdout = &v.logBuf
	cmd.Stderr = &v.logBuf
	if err := cmd.Start(); err != nil {
		return launch, fmt.Errorf("launch supervisor: %w", err)
	}
	launch.cmd = cmd
	return launch, nil
}

func (m *FirecrackerManager) configureRestoreSupervisor(ctx context.Context, v *VM, socket string, _ snapshot.Info) error {
	if err := awaitFCReachable(ctx, socket); err != nil {
		return err
	}
	netCfg, security := nativeRestoreNetwork(v, m.noPeerControl.Load())
	if err := nativeFCConfigure(ctx, socket, "/network-interfaces", netCfg); err != nil {
		return err
	}
	return nativeFCConfigure(ctx, socket, "/security", security)
}

func (m *FirecrackerManager) loadRestoreSnapshot(ctx context.Context, _ *VM, socket, artifactPath string, _ snapshot.Artifact) error {
	op, err := nativeFCAccepted(ctx, socket, "/snapshot/load", map[string]string{"snapshot_path": artifactPath})
	if err != nil {
		return err
	}
	if err := waitNativeFCOperation(ctx, socket, op, snapshotLoadTimeout); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	if err := waitNativeFCState(ctx, socket, snapshotStateTimeout, "Paused"); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	return nil
}

// commitRestoreHost has nothing to add on macOS: the link and publications
// were prepared with the host network.
func (m *FirecrackerManager) commitRestoreHost(_ *VM, _ int) error { return nil }

func (m *FirecrackerManager) abandonRestoreHost(v *VM) {
	// The crashed daemon could not unlink its switch listener or the peer
	// control socket beside it; the API socket belonged to the supervisor
	// recovery just stopped.
	_ = os.Remove(m.vmSockPath(v.ID))
	stream := filepath.Join(runtimeDirPath(), "net-"+v.ID+".sock")
	_ = os.Remove(stream)
	_ = os.Remove(network.PeerControlPath(stream))
}

// checkSnapshotManifest ties the fork artifact to the VM: one unix-stream eth0
// with the exact MAC, only the root disk, and the VM's CPU/memory shape.
func checkSnapshotManifest(a snapshot.Artifact, c Config, mac string) error {
	nets := a.Config.Networks
	if len(nets) != 1 || nets[0].Backend != "unix-stream" || nets[0].IfaceID != "eth0" || !strings.EqualFold(nets[0].GuestMAC, mac) {
		return fmt.Errorf("snapshot network device is not the VM's unix-stream eth0 with MAC %s", mac)
	}
	if len(a.Config.Drives) != 1 {
		return fmt.Errorf("%w: v1 snapshots contain only the ephemeral root disk", ErrSnapshotUnsupported)
	}
	mem, err := parseMiB(c.Memory)
	if err != nil {
		return err
	}
	if a.Config.Machine.CPUs != max(c.CPUs, 1) || a.Config.Machine.Memory != mem {
		return fmt.Errorf("snapshot CPU/memory shape does not match the VM")
	}
	return nil
}

// nativeGuestMAC is the deterministic MAC prepareHostVM assigns to a VM ID.
func nativeGuestMAC(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
}

func nativeFCDo(ctx context.Context, socket, method, path string, body any) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return vmmDo(ctx, socket, method, path, body)
}

func nativeFCFault(path string, code int, data []byte) error {
	return vmmFault("HVF", path, code, data)
}

func nativeFCAccepted(ctx context.Context, socket, path string, body any) (uint64, error) {
	code, data, err := nativeFCDo(ctx, socket, http.MethodPut, path, body)
	if err != nil {
		return 0, fmt.Errorf("HVF %s: %w", path, err)
	}
	if code != http.StatusAccepted && code != http.StatusOK && code != http.StatusNoContent {
		return 0, nativeFCFault(path, code, data)
	}
	var r struct {
		ID uint64 `json:"operation_id"`
	}
	_ = json.Unmarshal(data, &r)
	return r.ID, nil
}

func nativeFCConfigure(ctx context.Context, socket, path string, body any) error {
	code, data, err := nativeFCDo(ctx, socket, http.MethodPut, path, body)
	if err != nil {
		return fmt.Errorf("HVF %s: %w", path, err)
	}
	if code != http.StatusNoContent {
		return nativeFCFault(path, code, data)
	}
	return nil
}

func waitNativeFCState(ctx context.Context, socket string, timeout time.Duration, want ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last nativeFCState
	var lastErr error
	for {
		last, lastErr = readNativeFCState(ctx, socket)
		if lastErr == nil {
			if slices.Contains(want, last.State) {
				return nil
			}
			if last.State == "Failed" || last.State == "Exited" {
				return fmt.Errorf("guest is %s: %s", last.State, last.LastError)
			}
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("waiting for %s (last error: %w): %w", strings.Join(want, "/"), lastErr, ctx.Err())
			}
			return fmt.Errorf("waiting for %s (last %q): %w", strings.Join(want, "/"), last.State, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitNativeFCOperation(ctx context.Context, socket string, id uint64, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	path := "/operations/" + strconv.FormatUint(id, 10)
	for {
		code, data, err := nativeFCDo(ctx, socket, http.MethodGet, path, nil)
		if err == nil && code == http.StatusOK {
			var op struct {
				Status string          `json:"status"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(data, &op) == nil {
				switch op.Status {
				case "succeeded":
					return nil
				case "failed", "cancelled": //nolint:misspell // Spark's operation status, spelled as the API sends it
					var f struct {
						Message string `json:"fault_message"`
					}
					_ = json.Unmarshal(op.Result, &f)
					return fmt.Errorf("operation %d %s: %s", id, op.Status, f.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation %d: %w", id, ctx.Err())
		case <-ticker.C:
		}
	}
}

// stopNativeGuest asks the supervisor to kill any restoring or restored child
// and waits briefly for it to settle; it is best-effort.
func stopNativeGuest(socket string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := nativeFCAccepted(ctx, socket, "/actions", map[string]string{"action_type": "ForceStop"}); err != nil {
		return
	}
	_ = waitNativeFCState(ctx, socket, 10*time.Second, "Exited", "NotStarted", "Failed")
}

// terminateSnapshotSupervisor stops a supervisor this daemon no longer
// parents. Callers must have verified ownership by PID and VM-specific socket.
func (m *FirecrackerManager) terminateSnapshotSupervisor(pid int, socket string) {
	stopNativeGuest(socket)
	terminateSupervisorPID(pid, socket)
}
