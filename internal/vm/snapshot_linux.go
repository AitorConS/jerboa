//go:build linux

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
)

// snapshotBackend is recorded in every Linux Firecracker snapshot; restore
// requires it, so a Spark snapshot is never loaded by Linux and the reverse.
//
// Upstream Firecracker writes the device and vCPU state and the guest memory
// to two files and leaves the disks to the caller. Jerboa clones the
// ephemeral root disk while the guest is still paused, so the disk matches
// the memory, and describes the three files in a manifest of the same format
// the Spark artifact uses: one store, one integrity check.
const snapshotBackend = "firecracker"

// Linux artifact components.
const (
	fcSnapshotState  = "vmstate"
	fcSnapshotMemory = "memory"
	fcSnapshotRootfs = "rootfs.img"
	fcManifestName   = "manifest.json"
)

// Host hooks, replaced by tests: guest networking needs CAP_NET_ADMIN and
// the guard, and the fingerprint is the host's own.
var (
	snapshotSetupTAP     = setupTAPNetwork
	snapshotTeardownTAP  = teardownTAPNetwork
	snapshotPublishPorts = network.PublishPorts
	snapshotHostInfo     = readFCSnapshotHost
)

func snapshotGuestMAC(v *VM) string { return guestMACFromIP(v.Cfg.IPAddress) }

func snapshotPlatformEligible(c Config) error {
	switch {
	case c.EmulateX86:
		return fmt.Errorf("%w: x86 emulation is not a Firecracker configuration", ErrSnapshotUnsupported)
	case c.IPAddress == "":
		return fmt.Errorf("%w: v1 snapshots require a VM with an address on its network", ErrSnapshotUnsupported)
	}
	return nil
}

// fcSnapshotHost is the compatibility record of a Linux snapshot. Firecracker
// restores a snapshot only on the software and hardware it was taken on, and
// Jerboa sets no CPU template, so the guest saw the host CPU's features.
type fcSnapshotHost struct {
	VMM        string   `json:"vmm"`
	VMMVersion string   `json:"vmm_version"`
	Arch       string   `json:"arch"`
	Kernel     string   `json:"host_kernel"`
	CPUVendor  string   `json:"cpu_vendor"`
	CPUModel   string   `json:"cpu_model"`
	CPUFlags   []string `json:"cpu_flags"`
}

// readFCSnapshotHost fingerprints this host: the first processor of
// /proc/cpuinfo (x86 vendor_id/model name/flags, arm64 CPU implementer/CPU
// part/Features) and the kernel's major.minor release.
func readFCSnapshotHost() (fcSnapshotHost, error) {
	h := fcSnapshotHost{VMM: "firecracker", Arch: runtime.GOARCH}
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return h, fmt.Errorf("host kernel release: %w", err)
	}
	h.Kernel = kernelMajorMinor(strings.TrimSpace(string(release)))
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return h, fmt.Errorf("host CPU: %w", err)
	}
	defer f.Close()
	parseCPUInfo(f, &h)
	if h.CPUVendor == "" || len(h.CPUFlags) == 0 {
		return h, errors.New("host CPU: /proc/cpuinfo names no vendor or features")
	}
	return h, nil
}

func parseCPUInfo(r io.Reader, h *fcSnapshotHost) {
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	var part string
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if h.CPUVendor != "" {
				break // The first processor describes the host.
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "vendor_id", "CPU implementer":
			h.CPUVendor = value
		case "model name":
			h.CPUModel = value
		case "CPU part":
			part = value
		case "flags", "Features":
			h.CPUFlags = strings.Fields(value)
		}
	}
	if h.CPUModel == "" && part != "" {
		h.CPUModel = "part " + part
	}
	slices.Sort(h.CPUFlags)
	h.CPUFlags = slices.Compact(h.CPUFlags)
}

func kernelMajorMinor(release string) string {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return release
	}
	minor := parts[1]
	if i := strings.IndexFunc(minor, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		minor = minor[:i]
	}
	return parts[0] + "." + minor
}

// checkFCSnapshotHost refuses a snapshot this host cannot run: another
// architecture, CPU vendor or host kernel series, or a CPU missing a feature
// the guest may be using.
func checkFCSnapshotHost(snap, host fcSnapshotHost) error {
	if snap.VMM != "firecracker" {
		return fmt.Errorf("snapshot was not taken by Firecracker (%q)", snap.VMM)
	}
	if snap.Arch != host.Arch {
		return fmt.Errorf("snapshot was taken on %s; this host is %s", snap.Arch, host.Arch)
	}
	if snap.CPUVendor != host.CPUVendor {
		return fmt.Errorf("snapshot was taken on a %s CPU; this host has a %s CPU. Firecracker restores snapshots only on the CPU they were taken on", snap.CPUVendor, host.CPUVendor)
	}
	var missing []string
	for _, f := range snap.CPUFlags {
		if _, ok := slices.BinarySearch(host.CPUFlags, f); !ok {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		if len(missing) > 8 {
			missing = append(missing[:8], "…")
		}
		return fmt.Errorf("this host's CPU lacks features the snapshot's guest may use (%s): snapshot taken on %q, this host has %q", strings.Join(missing, " "), snap.CPUModel, host.CPUModel)
	}
	if snap.Kernel != host.Kernel {
		return fmt.Errorf("snapshot was taken on host kernel %s; this host runs %s. Firecracker supports restore only on the host software it was taken on", snap.Kernel, host.Kernel)
	}
	return nil
}

// fcExportedConfig is the part of Firecracker's GET /vm/config a snapshot
// depends on. It is also the manifest's config: the boot source is left out
// because its arguments carry the VM's environment.
type fcExportedConfig struct {
	Machine struct {
		CPUs      int    `json:"vcpu_count"`
		Memory    int    `json:"mem_size_mib"`
		HugePages string `json:"huge_pages,omitempty"`
	} `json:"machine-config"`
	Drives []struct {
		DriveID    string `json:"drive_id"`
		PathOnHost string `json:"path_on_host"`
		IsRoot     bool   `json:"is_root_device"`
	} `json:"drives"`
	Networks []struct {
		IfaceID     string `json:"iface_id"`
		HostDevName string `json:"host_dev_name"`
		GuestMAC    string `json:"guest_mac"`
	} `json:"network-interfaces"`
	Vsock *struct {
		GuestCID uint32 `json:"guest_cid"`
		UDSPath  string `json:"uds_path"`
	} `json:"vsock,omitempty"`
}

// checkFCConfig ties a Firecracker configuration to the VM: one root drive at
// this daemon's disk path, one eth0 on the VM's tap with the VM's MAC, and
// the VM's CPU and memory shape. Firecracker reopens the drive at the path
// recorded in the snapshot, so a daemon that keeps its disks elsewhere cannot
// restore it.
func (m *FirecrackerManager) checkFCConfig(c fcExportedConfig, v *VM, mac string) error {
	if len(c.Drives) != 1 || !c.Drives[0].IsRoot {
		return fmt.Errorf("%w: v1 snapshots contain only the ephemeral root disk", ErrSnapshotUnsupported)
	}
	if want := m.rootfsPath(v.ID); c.Drives[0].PathOnHost != want {
		return fmt.Errorf("snapshot root disk is %s but this daemon keeps it at %s; restore with the --disk-dir the snapshot was taken with", c.Drives[0].PathOnHost, want)
	}
	if len(c.Networks) != 1 || c.Networks[0].IfaceID != "eth0" || !strings.EqualFold(c.Networks[0].GuestMAC, mac) {
		return fmt.Errorf("snapshot network device is not the VM's eth0 with MAC %s", mac)
	}
	mem, err := parseMiB(v.Cfg.Memory)
	if err != nil {
		return err
	}
	if c.Machine.CPUs != max(v.Cfg.CPUs, 1) || c.Machine.Memory != mem {
		return fmt.Errorf("snapshot CPU/memory shape does not match the VM")
	}
	if hp := c.Machine.HugePages; hp != "" && hp != "None" {
		return fmt.Errorf("%w: guest memory is backed by huge pages (%s); Firecracker restores such snapshots only through a page-fault handler Jerboa does not run", ErrSnapshotUnsupported, hp)
	}
	return nil
}

func snapshotTap(v *VM) string {
	c := v.Cfg
	if c.TapName == "" {
		c.TapName = tapDeviceName(v.ID)
	}
	return c.tapDevice()
}

func (m *FirecrackerManager) prepareSnapshotCapture(ctx context.Context, v *VM, socket string) (snapshotCapture, error) {
	var plan snapshotCapture
	if state, err := fcInstanceState(ctx, socket); err != nil {
		return plan, fmt.Errorf("guest state: %w", err)
	} else if state != "Running" {
		return plan, fmt.Errorf("guest is not Running (state %q)", state)
	}
	var cfg fcExportedConfig
	if err := fcGetJSON(ctx, socket, "/vm/config", &cfg); err != nil {
		return plan, err
	}
	mac := snapshotGuestMAC(v)
	if err := m.checkFCConfig(cfg, v, mac); err != nil {
		return plan, err
	}
	if cfg.Networks[0].HostDevName != snapshotTap(v) {
		return plan, fmt.Errorf("guest network is on tap %s, not the VM's %s", cfg.Networks[0].HostDevName, snapshotTap(v))
	}
	var version struct {
		Version string `json:"firecracker_version"`
	}
	if err := fcGetJSON(ctx, socket, "/version", &version); err != nil {
		return plan, err
	}
	host, err := snapshotHostInfo()
	if err != nil {
		return plan, err
	}
	host.VMMVersion = version.Version
	rootfs := m.rootfsPath(v.ID)
	plan = snapshotCapture{
		mac:      mac,
		estimate: int64(cfg.Machine.Memory)<<20 + fileSize(rootfs) + 1<<20,
		capture: func(ctx context.Context, dst string) error {
			if err := os.Mkdir(dst, 0o700); err != nil {
				return fmt.Errorf("capture: %w", err)
			}
			ctx, cancel := context.WithTimeout(ctx, snapshotCaptureTimeout)
			defer cancel()
			body := map[string]string{
				"snapshot_type": "Full",
				"snapshot_path": filepath.Join(dst, fcSnapshotState),
				"mem_file_path": filepath.Join(dst, fcSnapshotMemory),
			}
			if err := fcRequest(ctx, socket, http.MethodPut, "/snapshot/create", body); err != nil {
				return fmt.Errorf("capture: %w", err)
			}
			// Firecracker has flushed the drive to the host file; the guest
			// is still paused, so the clone matches the captured memory.
			if _, err := diskclone.Clone(filepath.Join(dst, fcSnapshotRootfs), rootfs); err != nil {
				return fmt.Errorf("capture root disk: %w", err)
			}
			return nil
		},
		finalize: func(dst string) error { return writeFCManifest(dst, host, cfg) },
		check: func(a snapshot.Artifact) error {
			return m.checkRestoreArtifact(v, a, mac)
		},
	}
	return plan, nil
}

// writeFCManifest makes the captured files private, hashes them and writes
// the manifest, flushing every file so a published entry survives a power
// loss. It runs after the guest has resumed.
func writeFCManifest(dir string, host fcSnapshotHost, cfg fcExportedConfig) error {
	components := map[string]snapshot.Component{}
	for _, name := range []string{fcSnapshotState, fcSnapshotMemory, fcSnapshotRootfs} {
		path := filepath.Join(dir, name)
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("snapshot %s: %w", name, err)
		}
		if err := syncPath(path); err != nil {
			return fmt.Errorf("snapshot %s: %w", name, err)
		}
		sum, err := diskclone.HashFile(path)
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", name, err)
		}
		components[name] = snapshot.Component{Size: fileSize(path), SHA256: strings.TrimPrefix(sum, "sha256:")}
	}
	compat, err := json.Marshal(host)
	if err != nil {
		return fmt.Errorf("snapshot manifest: %w", err)
	}
	config, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("snapshot manifest: %w", err)
	}
	data, err := json.MarshalIndent(snapshot.Manifest{FormatVersion: 1, Compatibility: compat, Config: config, Components: components}, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot manifest: %w", err)
	}
	path := filepath.Join(dir, fcManifestName)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("snapshot manifest: %w", err)
	}
	if err := syncPath(path); err != nil {
		return fmt.Errorf("snapshot manifest: %w", err)
	}
	return syncPath(dir)
}

func syncPath(path string) error {
	f, err := os.Open(path) //nolint:gosec // a path inside the private store
	if err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("sync %s: %w", filepath.Base(path), err)
	}
	return nil
}

func (m *FirecrackerManager) pauseSnapshotGuest(ctx context.Context, socket string) error {
	if err := fcRequest(ctx, socket, http.MethodPatch, "/vm", map[string]string{"state": "Paused"}); err != nil {
		return err
	}
	if err := waitFCInstanceState(ctx, socket, snapshotStateTimeout, "Paused"); err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	return nil
}

func (m *FirecrackerManager) resumeSnapshotGuest(ctx context.Context, socket string) error {
	if err := fcRequest(ctx, socket, http.MethodPatch, "/vm", map[string]string{"state": "Resumed"}); err != nil {
		return err
	}
	return waitFCInstanceState(ctx, socket, snapshotStateTimeout, "Running")
}

// settleSnapshotGuest returns a guest a capture paused to Running. Upstream
// Firecracker's API is synchronous: the guest is Running or Paused.
func (m *FirecrackerManager) settleSnapshotGuest(ctx context.Context, socket string) error {
	state, err := fcInstanceState(ctx, socket)
	if err != nil {
		return err
	}
	switch state {
	case "Running":
		return nil
	case "Paused":
		return m.resumeSnapshotGuest(ctx, socket)
	}
	return fmt.Errorf("guest is %q", state)
}

func (m *FirecrackerManager) awaitSnapshotGuestSettled(ctx context.Context, socket string, timeout time.Duration) error {
	return waitFCInstanceState(ctx, socket, timeout, "Paused", "Running")
}

func (m *FirecrackerManager) snapshotGuestRunning(ctx context.Context, socket string) bool {
	state, err := fcInstanceState(ctx, socket)
	return err == nil && state == "Running"
}

// stopRestoringGuest has nothing to do: the guest lives in the Firecracker
// process, which the caller terminates.
func (m *FirecrackerManager) stopRestoringGuest(string) {}

// snapshotSupervisorOwned matches the Firecracker started with this VM's API
// socket, as the store does when it re-adopts a running VM.
func snapshotSupervisorOwned(pid int, id string) bool { return processOwnsVM(pid, id) }

func (m *FirecrackerManager) terminateSnapshotSupervisor(pid int, socket string) {
	terminateSupervisorPID(pid, socket)
}

func (m *FirecrackerManager) checkRestoreArtifact(v *VM, a snapshot.Artifact, mac string) error {
	for _, name := range []string{fcSnapshotState, fcSnapshotMemory, fcSnapshotRootfs} {
		if _, ok := a.Manifest.Components[name]; !ok {
			return fmt.Errorf("%w: snapshot has no %s", snapshot.ErrIntegrity, name)
		}
	}
	if len(a.Manifest.Components) != 3 {
		return fmt.Errorf("%w: snapshot has unexpected components", snapshot.ErrIntegrity)
	}
	var cfg fcExportedConfig
	if err := json.Unmarshal(a.Manifest.Config, &cfg); err != nil {
		return fmt.Errorf("%w: parse snapshot config: %w", snapshot.ErrIntegrity, err)
	}
	if err := m.checkFCConfig(cfg, v, mac); err != nil {
		return err
	}
	snap, err := fcArtifactHost(a.Manifest.Compatibility)
	if err != nil {
		return err
	}
	host, err := snapshotHostInfo()
	if err != nil {
		return err
	}
	return checkFCSnapshotHost(snap, host)
}

func fcArtifactHost(raw json.RawMessage) (fcSnapshotHost, error) {
	var h fcSnapshotHost
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, fmt.Errorf("%w: parse snapshot compatibility: %w", snapshot.ErrIntegrity, err)
	}
	if !slices.IsSorted(h.CPUFlags) {
		return h, fmt.Errorf("%w: snapshot CPU features are not sorted", snapshot.ErrIntegrity)
	}
	return h, nil
}

// prepareRestoreHost puts the snapshot's root disk back where Firecracker
// will reopen it and recreates the VM's tap on its bridge. The returned
// cleanup undoes everything the restore set up on the host.
func (m *FirecrackerManager) prepareRestoreHost(v *VM, _ snapshot.Info, artifactPath string) (func(), error) {
	if v.Cfg.TapName == "" {
		v.Cfg.TapName = tapDeviceName(v.ID)
	}
	cfg := v.Cfg
	rootfs := m.rootfsPath(v.ID)
	tapTouched := false
	cleanup := func() {
		v.mu.Lock()
		fwd := v.portFwd
		v.portFwd = nil
		v.mu.Unlock()
		if fwd != nil {
			fwd.Close()
		}
		if tapTouched {
			snapshotTeardownTAP(cfg, v.ID, "snapshot restore rollback")
		}
		_ = os.Remove(rootfs)
		_ = os.Remove(fcVsockPath(v.ID))
		_ = os.Remove(m.vmmLogPath(v.ID))
	}
	if err := os.MkdirAll(filepath.Dir(rootfs), 0o700); err != nil {
		return cleanup, fmt.Errorf("restore root disk: %w", err)
	}
	if _, err := diskclone.Clone(rootfs, filepath.Join(artifactPath, fcSnapshotRootfs)); err != nil {
		return cleanup, fmt.Errorf("restore root disk: %w", err)
	}
	tapTouched = true
	if err := snapshotSetupTAP(cfg); err != nil {
		return cleanup, fmt.Errorf("host network: %w", err)
	}
	// Firecracker binds the vsock socket itself and refuses an existing path.
	if err := os.Remove(fcVsockPath(v.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return cleanup, fmt.Errorf("remove stale vsock socket: %w", err)
	}
	return cleanup, nil
}

func (m *FirecrackerManager) launchRestoreSupervisor(ctx context.Context, v *VM, _, socket string) (restoreLaunch, error) {
	var launch restoreLaunch
	vmmLog := m.vmmLogPath(v.ID)
	// As at Start: Firecracker opens --log-path without O_CREAT.
	if err := ensureFile(vmmLog); err != nil {
		return launch, fmt.Errorf("create vmm log: %w", err)
	}
	_ = os.Remove(socket)
	cmd := m.mkCmd(ctx, m.fcBin, "--api-sock", socket, "--log-path", vmmLog)
	cmd.Stdout = &v.logBuf
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return launch, fmt.Errorf("launch "+vmmName+": %w", err)
	}
	launch.cmd = cmd
	return launch, nil
}

// configureRestoreSupervisor waits for the fresh Firecracker, refuses a
// version other than the one that took the snapshot, and configures what a
// snapshot does not carry (metrics).
func (m *FirecrackerManager) configureRestoreSupervisor(ctx context.Context, v *VM, socket string, info snapshot.Info) error {
	if err := waitFCInstanceState(ctx, socket, 5*time.Second, "Not started"); err != nil {
		return fmt.Errorf(vmmName+" unavailable: %w", err)
	}
	snap, err := fcArtifactHost(info.Compatibility)
	if err != nil {
		return err
	}
	var version struct {
		Version string `json:"firecracker_version"`
	}
	if err := fcGetJSON(ctx, socket, "/version", &version); err != nil {
		return err
	}
	if version.Version != snap.VMMVersion {
		return fmt.Errorf("snapshot was taken with Firecracker %s; this host runs %s. Firecracker restores only snapshots of its own version: take a new snapshot after upgrading", snap.VMMVersion, version.Version)
	}
	if m.metricsDir != "" {
		if err := os.MkdirAll(m.metricsDir, 0o700); err != nil {
			return fmt.Errorf("create "+vmmName+" metrics dir: %w", err)
		}
		path := filepath.Join(m.metricsDir, "fc-"+v.ID+"-metrics.json")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // daemon-owned metrics path
		if err != nil {
			return fmt.Errorf("create "+vmmName+" metrics file: %w", err)
		}
		_ = f.Close()
		if err := fcRequest(ctx, socket, http.MethodPut, "/metrics", map[string]string{"metrics_path": path}); err != nil {
			return err
		}
	}
	return nil
}

// loadRestoreSnapshot loads the snapshot paused. The tap and the vsock socket
// are overridden only when they differ from what the snapshot recorded, so
// the request stays valid for every Firecracker that can take the snapshot.
func (m *FirecrackerManager) loadRestoreSnapshot(ctx context.Context, v *VM, socket, artifactPath string, a snapshot.Artifact) error {
	var cfg fcExportedConfig
	if err := json.Unmarshal(a.Manifest.Config, &cfg); err != nil {
		return fmt.Errorf("%w: parse snapshot config: %w", snapshot.ErrIntegrity, err)
	}
	body := map[string]any{
		"snapshot_path": filepath.Join(artifactPath, fcSnapshotState),
		"mem_backend":   map[string]string{"backend_type": "File", "backend_path": filepath.Join(artifactPath, fcSnapshotMemory)},
		"resume_vm":     false,
	}
	if tap := snapshotTap(v); cfg.Networks[0].HostDevName != tap {
		body["network_overrides"] = []map[string]string{{"iface_id": "eth0", "host_dev_name": tap}}
	}
	if cfg.Vsock != nil && cfg.Vsock.UDSPath != fcVsockPath(v.ID) {
		body["vsock_override"] = map[string]string{"uds_path": fcVsockPath(v.ID)}
	}
	load, cancel := context.WithTimeout(ctx, snapshotLoadTimeout)
	defer cancel()
	if err := fcRequest(load, socket, http.MethodPut, "/snapshot/load", body); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	if err := waitFCInstanceState(ctx, socket, snapshotStateTimeout, "Paused"); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	return nil
}

// commitRestoreHost applies what Start applies after launch: the requested
// resource limits and the published ports.
func (m *FirecrackerManager) commitRestoreHost(v *VM, pid int) error {
	if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
		if err := m.applyLimits(v, pid); err != nil {
			return err
		}
	}
	if len(v.Cfg.PortMaps) == 0 {
		return nil
	}
	fwd, err := snapshotPublishPorts(v.Cfg.IPAddress, v.Cfg.bridge(), toNetworkPortForwards(v.Cfg.PortMaps))
	if err != nil {
		return fmt.Errorf("publish ports: %w", err)
	}
	v.mu.Lock()
	v.portFwd = fwd
	v.mu.Unlock()
	return nil
}

// abandonRestoreHost removes what an interrupted restore left on the host:
// the crashed daemon could not tear down the tap, the disk or the sockets.
func (m *FirecrackerManager) abandonRestoreHost(v *VM) {
	cfg := v.Cfg
	if cfg.TapName == "" {
		cfg.TapName = tapDeviceName(v.ID)
	}
	snapshotTeardownTAP(cfg, v.ID, "snapshot recovery")
	for _, p := range []string{m.vmSockPath(v.ID), fcVsockPath(v.ID), m.vmmLogPath(v.ID), m.rootfsPath(v.ID)} {
		_ = os.Remove(p)
	}
}

// fcRequest sends a request Firecracker answers with 204 No Content.
func fcRequest(ctx context.Context, socket, method, path string, body any) error {
	code, data, err := vmmDo(ctx, socket, method, path, body)
	if err != nil {
		return fmt.Errorf(vmmName+" %s: %w", path, err)
	}
	if code != http.StatusNoContent && code != http.StatusOK {
		return vmmFault(vmmName, path, code, data)
	}
	return nil
}

func fcGetJSON(ctx context.Context, socket, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	code, data, err := vmmDo(ctx, socket, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf(vmmName+" %s: %w", path, err)
	}
	if code != http.StatusOK {
		return vmmFault(vmmName, path, code, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf(vmmName+" %s: %w", path, err)
	}
	return nil
}

// fcInstanceState is the state GET / reports: "Not started", "Running" or
// "Paused".
func fcInstanceState(ctx context.Context, socket string) (string, error) {
	var info struct {
		State string `json:"state"`
	}
	err := fcGetJSON(ctx, socket, "/", &info)
	return info.State, err
}

func waitFCInstanceState(ctx context.Context, socket string, timeout time.Duration, want ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last string
	var lastErr error
	for {
		last, lastErr = fcInstanceState(ctx, socket)
		if lastErr == nil && slices.Contains(want, last) {
			return nil
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("waiting for %s: %w", strings.Join(want, "/"), lastErr)
			}
			return fmt.Errorf("waiting for %s (last %q): %w", strings.Join(want, "/"), last, ctx.Err())
		case <-ticker.C:
		}
	}
}
