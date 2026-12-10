//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
	"github.com/AitorConS/jerboa/internal/volume"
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
// snapshotPlatformEligible checks the GIC as well.
func requireSnapshotsOffered(ctx context.Context, socket string) error {
	offered, err := askVMMCapability(ctx, socket, "snapshots")
	if err != nil {
		return err
	}
	if !offered {
		return fmt.Errorf("%w: this Spark build does not offer snapshots on this host", ErrSnapshotUnsupported)
	}
	return nil
}

// requireDriveOverridesOffered asks a restore's supervisor whether its
// snapshot load opens a drive in place (drive_overrides, Spark 0.2.0). One
// that does not would run each volume on a private copy and drop every write
// the restored guest makes to it, so a VM with volumes is not restored there.
func requireDriveOverridesOffered(ctx context.Context, socket string) error {
	offered, err := askVMMCapability(ctx, socket, "snapshot_drive_overrides")
	if err != nil {
		return err
	}
	if !offered {
		return fmt.Errorf("%w: this Spark build cannot restore a VM's volumes in place (it does not offer snapshot_drive_overrides); update Spark to 0.2.0 or later", ErrSnapshotUnsupported)
	}
	return nil
}

// askVMMCapability asks a running supervisor's /capabilities whether it
// offers key. An API without /capabilities offers nothing, which is a
// refusal (ErrSnapshotUnsupported); a supervisor that cannot answer is an
// error that is not.
func askVMMCapability(ctx context.Context, socket, key string) (bool, error) {
	client, transport := nativeFCStateClient(socket)
	defer transport.CloseIdleConnections()
	// Its own bound, longer than the status client's: a supervisor busy for a
	// moment (a loaded host, a guest just resumed) is not a refusal.
	client.Timeout = snapshotCapsTimeout
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/capabilities", nil)
	if err != nil {
		return false, fmt.Errorf("build capabilities request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("ask the VMM for its capabilities: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return false, fmt.Errorf("%w: this Spark build does not offer %s on this host (its API has no /capabilities)", ErrSnapshotUnsupported, key)
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("ask the VMM for its capabilities: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, snapshotCapsMaxBytes))
	if err != nil {
		return false, fmt.Errorf("read the VMM's capabilities: %w", err)
	}
	return parseVMMCapability(body, key)
}

// snapshotsQualifiedHere is whether Spark's snapshot of a v1 guest of the
// Rust kernel, with its control channel, network and volumes, has been
// qualified on this platform: it has on macOS (HVF) and Linux (KVM). On
// Windows (WHP) the qualification has not run yet, so snapshots are refused
// there with that reason.
var snapshotsQualifiedHere = runtime.GOOS != "windows"

// snapshotCapsTimeout bounds the question; tests shorten it.
var snapshotCapsTimeout = 5 * time.Second

// snapshotCapsMaxBytes bounds the answer read from the VMM.
const snapshotCapsMaxBytes = 1 << 20

// parseSnapshotsCapability reads "snapshots" from a VMM's /capabilities.
func parseSnapshotsCapability(body []byte) (bool, error) {
	return parseVMMCapability(body, "snapshots")
}

// parseVMMCapability reads key from a VMM's /capabilities. Only the JSON
// value true under exactly that key offers it (a struct field would also
// match "Snapshots" or "SNAPSHOTS"); a missing key or any other value does
// not.
func parseVMMCapability(body []byte, key string) (bool, error) {
	var caps map[string]json.RawMessage
	if err := json.Unmarshal(body, &caps); err != nil {
		return false, fmt.Errorf("decode the VMM's capabilities: %w", err)
	}
	return string(caps[key]) == "true", nil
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
	// Spark copies every drive into the snapshot, the volumes too.
	estimate := int64(mem)<<20 + fileSize(m.rootfsPath(v.ID)) + fileSize(m.kernelImage) + 1<<20
	for _, vol := range cfg.Volumes {
		estimate += fileSize(vol.DiskPath)
	}
	return snapshotCapture{
		mac:      mac,
		estimate: estimate,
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

// snapshotLoad is the body of PUT /snapshot/load.
type snapshotLoad struct {
	SnapshotPath   string          `json:"snapshot_path"`
	DriveOverrides []driveOverride `json:"drive_overrides,omitempty"`
}

// driveOverride opens one drive of a snapshot in place on a host file.
type driveOverride struct {
	DriveID    string `json:"drive_id"`
	PathOnHost string `json:"path_on_host"`
}

// restoreLoadRequest is the load of a VM's snapshot: every volume is opened
// in place, so what the restored guest writes reaches the volume. The root
// disk is left on Spark's private copy of the snapshot's: it is per run and
// removed when the VM stops.
func restoreLoadRequest(c Config, artifactPath string) (snapshotLoad, error) {
	req := snapshotLoad{SnapshotPath: artifactPath}
	for i, vol := range c.Volumes {
		p, err := filepath.Abs(vol.DiskPath)
		if err != nil {
			return req, fmt.Errorf("resolve volume path %s: %w", vol.DiskPath, err)
		}
		req.DriveOverrides = append(req.DriveOverrides, driveOverride{DriveID: volumeDriveID(i), PathOnHost: p})
	}
	return req, nil
}

// snapshotLoadTimeoutFor bounds a load. Spark reads every volume opened in
// place whole, to compare it with the snapshot's copy, before the VM is
// Paused: the bound grows with them, as if read at snapshotHashRate.
func snapshotLoadTimeoutFor(c Config) time.Duration {
	var size int64
	for _, vol := range c.Volumes {
		size += fileSize(vol.DiskPath)
	}
	return snapshotLoadTimeout + time.Duration(size/snapshotHashRate)*time.Second
}

// snapshotHashRate is the slowest rate, in bytes per second, at which a
// load is expected to read a volume.
const snapshotHashRate = 32 << 20

func (m *FirecrackerManager) loadRestoreSnapshot(ctx context.Context, v *VM, socket, artifactPath string, a snapshot.Artifact, opts RestoreOptions) error {
	req, err := restoreLoadRequest(v.Cfg, artifactPath)
	if err != nil {
		return err
	}
	if len(req.DriveOverrides) > 0 {
		if err := requireDriveOverridesOffered(ctx, socket); err != nil {
			return err
		}
	}
	// Last, after every check that can refuse the restore: nothing is
	// overwritten for a restore that would be refused anyway.
	if opts.DiscardVolumeChanges {
		if err := discardVolumeChanges(ctx, v.Cfg, artifactPath, a); err != nil {
			return err
		}
	}
	op, err := nativeFCAccepted(ctx, socket, "/snapshot/load", req)
	if err != nil {
		return err
	}
	if err := waitNativeFCOperation(ctx, socket, op, snapshotLoadTimeoutFor(v.Cfg)); err != nil {
		return fmt.Errorf("load: %w", volumeChanged(err, v.Cfg, opts.DiscardVolumeChanges))
	}
	if err := waitNativeFCState(ctx, socket, snapshotStateTimeout, "Paused"); err != nil {
		return fmt.Errorf("load: %w", volumeChanged(err, v.Cfg, opts.DiscardVolumeChanges))
	}
	return nil
}

// snapshotVolumeComponent is the file of a Spark snapshot that holds the
// copy of the i-th volume: Spark copies the drives as disk-N.bin, the root
// disk first, then the others in their order.
func snapshotVolumeComponent(i int) string { return "disk-" + strconv.Itoa(i+1) + ".bin" }

// discardVolumeChanges puts back in every writable volume the copy the
// snapshot holds of it, so the load finds each one as the snapshot left it.
// Every copy is staged beside its volume and checked against the manifest
// before any volume is replaced: a failure while staging leaves them all as
// they were. A read-only volume is never overwritten; Spark still checks it,
// and the restore is refused if it changed.
func discardVolumeChanges(ctx context.Context, c Config, artifactPath string, a snapshot.Artifact) (err error) {
	var staged []*volume.StagedDisk
	var names []string
	defer func() {
		for _, s := range staged {
			s.Abort()
		}
	}()
	// A read-only volume is never overwritten, so one that changed refuses
	// the restore here, before any writable volume is, rather than in the
	// load after they all were.
	for i, vol := range c.Volumes {
		if !vol.ReadOnly {
			continue
		}
		name := snapshotVolumeComponent(i)
		comp, ok := a.Manifest.Components[name]
		if !ok {
			return fmt.Errorf("discard changes to volume %q: the snapshot holds no %s", vol.Name(), name)
		}
		if err := volume.DiskMatches(ctx, vol.DiskPath, comp.Size, comp.SHA256); err != nil {
			if errors.Is(err, volume.ErrDiskDiffers) {
				return readOnlyVolumeChanged(vol, "no volume was modified")
			}
			return fmt.Errorf("discard changes to volume %q: %w", vol.Name(), err)
		}
	}
	for i, vol := range c.Volumes {
		if vol.ReadOnly {
			continue
		}
		name := snapshotVolumeComponent(i)
		comp, ok := a.Manifest.Components[name]
		if !ok {
			return fmt.Errorf("discard changes to volume %q: the snapshot holds no %s", vol.Name(), name)
		}
		s, err := volume.StageDisk(ctx, vol.DiskPath, filepath.Join(artifactPath, name), comp.Size, comp.SHA256)
		if err != nil {
			return fmt.Errorf("discard changes to volume %q: %w", vol.Name(), err)
		}
		staged = append(staged, s)
		names = append(names, vol.Name())
	}
	err = commitStagedVolumes(staged, names)
	staged = nil
	if err != nil {
		return err
	}
	for _, vol := range c.Volumes {
		if !vol.ReadOnly {
			slog.Warn("snapshot restore: volume changes discarded", "volume", vol.Name())
		}
	}
	return nil
}

// commitStagedVolumes renames each staged copy over its volume, in order.
// Each rename is atomic, but the set is not: a failure (or a crash) after the
// first leaves some volumes back at the snapshot's content and the rest as
// they were. The error names the volumes already replaced; running the
// restore again with --discard-volume-changes stages and replaces them all
// again, which completes the discard. The copies not committed are removed.
func commitStagedVolumes(staged []*volume.StagedDisk, names []string) error {
	for i, s := range staged {
		if err := s.Commit(); err != nil {
			for _, rest := range staged[i+1:] {
				rest.Abort()
			}
			if i == 0 {
				return fmt.Errorf("discard changes to volume %q: %w; no volume was replaced", names[i], err)
			}
			return fmt.Errorf("discard changes to volume %q: %w; volumes %s were already put back to the snapshot's content and the others were not: run the restore again with --discard-volume-changes to put back all of them", names[i], err, quoteNames(names[:i]))
		}
	}
	return nil
}

func quoteNames(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}

// sparkDriveChanged is how Spark says a drive opened in place no longer
// holds what the snapshot copied.
var sparkDriveChanged = regexp.MustCompile(`drive "([^"]*)" changed since the snapshot`)

// volumeChanged names the volume when err is Spark refusing a drive that
// changed since the snapshot; any other error is returned as it is.
// discarded says the writable volumes were put back to the snapshot's
// content before the load, so the message does not claim nothing changed.
func volumeChanged(err error, c Config, discarded bool) error {
	match := sparkDriveChanged.FindStringSubmatch(err.Error())
	if match == nil {
		return err
	}
	modified := "the volume was not modified"
	if discarded {
		modified = "the VM's writable volumes were already put back to the snapshot's content (--discard-volume-changes)"
	}
	for i, vol := range c.Volumes {
		if volumeDriveID(i) != match[1] {
			continue
		}
		if vol.ReadOnly {
			return readOnlyVolumeChanged(vol, modified)
		}
		what := volumeChangedWhat(vol, modified)
		if discarded {
			return fmt.Errorf("%w: %s. It changed again after it was put back: make sure no other process writes to it, and run the restore again", ErrSnapshotVolumeChanged, what)
		}
		return fmt.Errorf("%w: %s. To restore anyway, run the restore again with --discard-volume-changes: it puts the snapshot's copy back in the volume and discards everything written to the volume since the snapshot", ErrSnapshotVolumeChanged, what)
	}
	return err
}

func volumeChangedWhat(vol VolumeMount, modified string) string {
	return fmt.Sprintf("volume %q (mounted at %s) was written after the snapshot was taken (a graceful stop writes to it too, as the guest unmounts it), so the snapshot no longer matches it; the VM stays stopped and %s", vol.Name(), vol.GuestPath, modified)
}

func readOnlyVolumeChanged(vol VolumeMount, modified string) error {
	return fmt.Errorf("%w: %s. The VM mounts it read-only, and a read-only volume is never overwritten, not even with --discard-volume-changes", ErrSnapshotVolumeChanged, volumeChangedWhat(vol, modified))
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
// with the exact MAC, the root disk followed by the VM's volumes in their
// order and modes, and the VM's CPU/memory shape.
func checkSnapshotManifest(a snapshot.Artifact, c Config, mac string) error {
	nets := a.Config.Networks
	if len(nets) != 1 || nets[0].Backend != "unix-stream" || nets[0].IfaceID != "eth0" || !strings.EqualFold(nets[0].GuestMAC, mac) {
		return fmt.Errorf("snapshot network device is not the VM's unix-stream eth0 with MAC %s", mac)
	}
	if err := checkSnapshotDrives(a.Config.Drives, c.Volumes); err != nil {
		return err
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

// checkSnapshotDrives requires the drives a restore names in drive_overrides
// to be the VM's volumes: the root disk first, then each volume under its
// id and in its mode.
func checkSnapshotDrives(raw []json.RawMessage, vols []VolumeMount) error {
	if len(raw) != 1+len(vols) {
		return fmt.Errorf("snapshot holds %d drives; the VM has a root disk and %d volumes", len(raw), len(vols))
	}
	for i, data := range raw {
		var d struct {
			ID       string `json:"drive_id"`
			ReadOnly bool   `json:"is_read_only"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			return fmt.Errorf("snapshot drive %d: %w", i, err)
		}
		want, readOnly := rootDriveID, false
		if i > 0 {
			want, readOnly = volumeDriveID(i-1), vols[i-1].ReadOnly
		}
		if d.ID != want || d.ReadOnly != readOnly {
			return fmt.Errorf("snapshot drive %d is %q (read-only %t), not the VM's %q (read-only %t)", i, d.ID, d.ReadOnly, want, readOnly)
		}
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
