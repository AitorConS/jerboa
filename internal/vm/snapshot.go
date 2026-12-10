//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/snapshot"
)

// Snapshot v1 is deliberately narrow on every platform: in-place create and
// restore of a VM attached to a named Jerboa network. The artifact holds RAM,
// vCPU and device state, the ephemeral root disk and a copy of each Jerboa
// volume; the daemon recreates the VM's network attachment, service DNS,
// aliases and publications from the VM's own configuration and current
// policy. A restore runs the root disk on a private copy and each volume in
// place, which the VMM allows only while the volume still holds exactly what
// the snapshot copied.
//
// This file is the lifecycle both backends share: the claim, the durable
// journal, the quota reservation, rollback and crash recovery. What differs is
// how the VMM is driven, which each platform supplies:
//
//   - snapshotBackend names the backend recorded in, and required of, a
//     snapshot;
//   - snapshotGuestMAC is the guest MAC a snapshot of the VM must carry;
//   - snapshotPlatformEligible adds the platform's own refusals;
//   - prepareSnapshotCapture checks the running VM and returns how to capture
//     it;
//   - checkRestoreArtifact ties a verified artifact to the VM and this host;
//   - prepareRestoreHost, launchRestoreSupervisor, configureRestoreSupervisor,
//     loadRestoreSnapshot and commitRestoreHost are the steps of a restore;
//   - pauseSnapshotGuest, resumeSnapshotGuest, settleSnapshotGuest,
//     awaitSnapshotGuestSettled, snapshotGuestRunning, stopRestoringGuest,
//     snapshotSupervisorOwned, terminateSnapshotSupervisor and
//     abandonRestoreHost drive and clean up the VMM.
const (
	snapshotCaptureTimeout = 10 * time.Minute
	snapshotLoadTimeout    = 10 * time.Minute
	snapshotStateTimeout   = 35 * time.Second
	snapshotTermGrace      = 5 * time.Second
	snapshotRecoverWait    = 2 * time.Minute
)

// snapshotCapture is what a platform needs to capture one running VM.
type snapshotCapture struct {
	// mac is the guest MAC recorded in the sidecar.
	mac string
	// estimate is the quota reserved before the capture.
	estimate int64
	// capture writes the artifact to dst while the guest is paused.
	capture func(ctx context.Context, dst string) error
	// finalize, when set, completes the artifact after the guest has been
	// resumed: work on the captured files that does not need a paused guest.
	finalize func(dst string) error
	// check validates the verified artifact against the VM before it is
	// published.
	check func(snapshot.Artifact) error
}

// restoreLaunch is the VMM process a restore started.
type restoreLaunch struct {
	cmd *exec.Cmd
	// cfgPath is the configuration file the monitor removes; empty when the
	// supervisor runs without one.
	cfgPath string
	// workDir is removed on rollback; empty when there is none.
	workDir string
}

// SnapshotCreate pauses a running VM, captures it into the private store and
// resumes it. The guest is paused for the whole capture.
func (m *FirecrackerManager) SnapshotCreate(ctx context.Context, id, name string) (info snapshot.Info, err error) {
	if m.snapshots == nil {
		return info, fmt.Errorf("%w: the snapshot store is not configured", ErrSnapshotUnsupported)
	}
	if err := snapshot.ValidateName(name); err != nil {
		return info, err
	}
	v, releaseVM, err := m.claimVM(id, opSnapshotCreate)
	if err != nil {
		return info, fmt.Errorf("snapshot create: %w", err)
	}
	defer releaseVM()
	if st := v.GetState(); st != StateRunning {
		return info, fmt.Errorf("snapshot create %s: vm is %s; a running VM is required", v.ID, st)
	}
	if err := snapshotEligible(v.Cfg, m.fcCapabilities()); err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	socket := m.vmSockPath(v.ID)
	plan, err := m.prepareSnapshotCapture(ctx, v, socket)
	if err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	res, err := m.snapshots.Reserve(name, plan.estimate)
	if err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	defer func() {
		if err != nil {
			res.Abort()
		}
	}()
	journal := func(phase string) error {
		return m.snapshots.WriteOperation(snapshot.Operation{Kind: snapshot.OperationCreate, VMID: v.ID, Snapshot: name, Phase: phase})
	}
	if err = journal("pausing"); err != nil {
		return info, err
	}
	// Even a failed HTTP response may have delivered Pause. Settle the guest
	// before deleting its recovery record, including ambiguous request failures.
	defer func() {
		if rerr := m.resumeAfterSnapshot(v, socket); rerr != nil {
			if err != nil {
				err = fmt.Errorf("%w; %w", err, rerr)
			} else {
				err = fmt.Errorf("snapshot %s was published, but %w", name, rerr)
			}
			return
		}
		if rerr := m.snapshots.RemoveOperation(v.ID); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	if err = m.pauseSnapshotGuest(ctx, socket); err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	if err = journal("capturing"); err != nil {
		return info, err
	}
	if err = plan.capture(ctx, res.ArtifactPath()); err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	if err = journal("publishing"); err != nil {
		return info, err
	}
	if plan.finalize != nil {
		// The artifact is complete: shorten the pause. A failure here is
		// retried, and reported, by the deferred settle.
		_ = m.settleSnapshotGuest(ctx, socket)
		if err = plan.finalize(res.ArtifactPath()); err != nil {
			return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
		}
	}
	subnet, err := snapshotSubnet(v.Cfg)
	if err != nil {
		return info, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	info = snapshot.Info{
		CreatedAt:    time.Now().UTC(),
		VMID:         v.ID,
		VMName:       v.Cfg.Name,
		Backend:      snapshotBackend,
		Image:        v.Cfg.ImageRef,
		ImageDigest:  v.Cfg.ImageDigest,
		Memory:       v.Cfg.Memory,
		CPUs:         max(v.Cfg.CPUs, 1),
		ConfigSHA256: snapshotConfigDigest(v),
		Network: snapshot.NetworkInfo{
			Name:    v.Cfg.NetworkName,
			Subnet:  subnet,
			Gateway: v.Cfg.GatewayIP,
			IP:      v.Cfg.IPAddress,
			MAC:     plan.mac,
			Aliases: append([]string(nil), v.Cfg.NetworkAliases...),
		},
		Ports: snapshotPorts(v.Cfg.PortMaps),
	}
	info, err = res.Publish(info, plan.check)
	if err != nil {
		return snapshot.Info{}, fmt.Errorf("snapshot create %s: %w", v.ID, err)
	}
	slog.Info("snapshot created", "vm_id", v.ID, "snapshot", name, "bytes", info.SizeBytes)
	return info, nil
}

// resumeAfterSnapshot always tries to return the guest to Running. If that is
// impossible the VM is force-stopped so Jerboa never reports a paused guest as
// running.
func (m *FirecrackerManager) resumeAfterSnapshot(v *VM, socket string) error {
	ctx, cancel := context.WithTimeout(context.Background(), snapshotCaptureTimeout)
	defer cancel()
	err := m.settleSnapshotGuest(ctx, socket)
	if err == nil {
		return nil
	}
	if st := v.GetState(); st != StateRunning {
		return fmt.Errorf("resume after snapshot failed: %w (VM is %s)", err, st)
	}
	v.AddWarning("snapshot resume failed; the VM was force-stopped instead of reporting a paused guest as running")
	if terr := v.transition(StateStopping); terr == nil {
		_ = m.store.Save(v)
	}
	m.hchecker.Stop(v.ID)
	v.SetExplicitStop()
	v.mu.RLock()
	proc := v.proc
	v.mu.RUnlock()
	if proc != nil {
		_ = proc.kill()
	}
	return fmt.Errorf("resume after snapshot failed: %w; VM %s was force-stopped so a paused guest is not reported as running", err, v.ID)
}

// RestoreOptions are the choices of one snapshot restore.
type RestoreOptions struct {
	// DiscardVolumeChanges puts the snapshot's copy of each writable volume
	// back in the volume before the load, discarding everything written to
	// it since the snapshot, instead of refusing a volume that changed.
	DiscardVolumeChanges bool
}

// SnapshotRestore restores a stopped VM in place. The VM keeps its ID, MAC,
// IP, name, aliases and published ports; the network policy is the daemon's
// current one. Any failure rolls back to stopped; a daemon crash is finished
// by RecoverSnapshotOperations.
func (m *FirecrackerManager) SnapshotRestore(ctx context.Context, id, name string, opts RestoreOptions) (err error) {
	if m.snapshots == nil {
		return fmt.Errorf("%w: the snapshot store is not configured", ErrSnapshotUnsupported)
	}
	if err := snapshot.ValidateName(name); err != nil {
		return err
	}
	v, releaseVM, err := m.claimVM(id, opSnapshotRestore)
	if err != nil {
		return fmt.Errorf("snapshot restore: %w", err)
	}
	defer releaseVM()
	if m.claims.restartPending(v.ID) {
		return fmt.Errorf("snapshot restore %s: %w: automatic restart pending", v.ID, ErrVMBusy)
	}
	if st := v.GetState(); st != StateStopped {
		return fmt.Errorf("snapshot restore %s: vm is %s; restore is in place and requires a stopped VM", v.ID, st)
	}
	if err := snapshotEligible(v.Cfg, m.fcCapabilities()); err != nil {
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}
	if _, err := vmRuntimeDir(); err != nil {
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}
	release, err := m.snapshots.Acquire(name)
	if err != nil {
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}
	defer release()
	info, artifact, artifactPath, err := m.snapshots.Verify(name)
	if err != nil {
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}
	if err := m.validateRestoreTarget(v, info, artifact); err != nil {
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}

	pid := 0
	journal := func(phase string) error {
		return m.snapshots.WriteOperation(snapshot.Operation{Kind: snapshot.OperationRestore, VMID: v.ID, Snapshot: name, Phase: phase, PID: pid})
	}
	if err := journal("validated"); err != nil {
		return err
	}
	if err := v.beginRestore(); err != nil {
		_ = m.snapshots.RemoveOperation(v.ID)
		return fmt.Errorf("snapshot restore %s: %w", v.ID, err)
	}
	var (
		launch    restoreLaunch
		cleanup   func()
		committed bool
		socket    = m.vmSockPath(v.ID)
	)
	defer func() {
		if committed {
			return
		}
		if rerr := m.rollbackRestore(v, launch.cmd, socket, cleanup, launch.workDir); rerr != nil {
			err = errors.Join(err, rerr)
			return // Keep the journal until rollback is durable.
		}
		if rerr := m.snapshots.RemoveOperation(v.ID); rerr != nil {
			slog.Warn("snapshot restore: remove journal after rollback", "vm_id", v.ID, "err", rerr)
		}
		slog.Warn("snapshot restore rolled back", "vm_id", v.ID, "snapshot", name, "err", err)
	}()
	fail := func(format string, args ...any) error {
		return fmt.Errorf("snapshot restore %s: "+format, append([]any{v.ID}, args...)...)
	}
	if err = m.store.Save(v); err != nil {
		return fail("persist restoring state: %w", err)
	}
	cleanup, err = m.prepareRestoreHost(v, info, artifactPath)
	if err != nil {
		return fail("%w", err)
	}
	if err = journal("host-prepared"); err != nil {
		return err
	}
	if launch, err = m.launchRestoreSupervisor(ctx, v, name, socket); err != nil {
		return fail("%w", err)
	}
	pid = launch.cmd.Process.Pid
	v.mu.Lock()
	v.proc = &osProcess{launch.cmd.Process}
	v.pid = pid
	v.mu.Unlock()
	if err = journal("supervisor-started"); err != nil {
		return err
	}
	_ = m.store.Save(v)
	if err = m.configureRestoreSupervisor(ctx, v, socket, info); err != nil {
		return fail("%w", err)
	}
	if err = journal("loading"); err != nil {
		return err
	}
	if err = m.loadRestoreSnapshot(ctx, v, socket, artifactPath, artifact, opts); err != nil {
		return fail("%w", err)
	}
	if err = journal("resuming"); err != nil {
		return err
	}
	if err = m.resumeSnapshotGuest(ctx, socket); err != nil {
		return fail("resume: %w", err)
	}
	now := time.Now()
	v.mu.Lock()
	v.StartedAt = &now
	v.StoppedAt = nil
	v.mu.Unlock()
	if newStatsCollector != nil {
		v.SetStatsProvider(newStatsCollector(pid, v).Collect)
	}
	if err = m.commitRestoreHost(v, pid); err != nil {
		return fail("%w", err)
	}
	if err = m.persistRestoreRunning(v); err != nil {
		return fail("%w", err)
	}
	committed = true
	if rerr := m.snapshots.RemoveOperation(v.ID); rerr != nil {
		slog.Warn("snapshot restore: remove journal", "vm_id", v.ID, "err", rerr)
	}
	prepareNativeFCHealth(v)
	m.hchecker.Start(ctx, v)
	go m.monitor(v, launch.cmd, watchFCExit(launch.cmd), socket, launch.cfgPath, m.vmmLogPath(v.ID), m.rootfsPath(v.ID))
	slog.Info("snapshot restored", "vm_id", v.ID, "snapshot", name, "pid", pid)
	return nil
}

func (m *FirecrackerManager) persistRestoreRunning(v *VM) error {
	if err := v.transition(StateRunning); err != nil {
		return err
	}
	if err := m.store.Save(v); err != nil {
		return fmt.Errorf("persist running state: %w", err)
	}
	return nil
}

// rollbackRestore stops only the supervisor this restore launched, releases
// what the restore prepared on the host and returns the VM to stopped.
func (m *FirecrackerManager) rollbackRestore(v *VM, cmd *exec.Cmd, socket string, cleanup func(), workDir string) error {
	if cmd != nil && cmd.Process != nil {
		m.stopRestoringGuest(socket)
		_ = terminateProcess(cmd.Process)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(snapshotTermGrace):
			_ = cmd.Process.Kill()
			<-done
		}
	}
	if cleanup != nil {
		cleanup()
	}
	now := time.Now()
	v.mu.Lock()
	v.hostCleanup = nil
	v.proc = nil
	v.pid = 0
	v.StoppedAt = &now
	v.mu.Unlock()
	_ = os.Remove(socket)
	if workDir != "" {
		_ = os.RemoveAll(workDir)
	}
	// The guest may already have reached Running before persistence failed.
	v.mu.Lock()
	v.State = StateStopped
	select {
	case <-v.done:
	default:
		close(v.done)
	}
	v.mu.Unlock()
	if err := m.store.Save(v); err != nil {
		return fmt.Errorf("snapshot restore rollback: persist: %w", err)
	}
	return nil
}

// RecoverSnapshotOperations finishes lifecycles interrupted by a daemon crash.
// Call it after the VM store is restored and before RestoreHostRuntime: a
// restore whose guest is already Running is adopted, every other restore is
// rolled back to stopped, and a paused capture is resumed. Incomplete staging
// data is removed last.
func (m *FirecrackerManager) RecoverSnapshotOperations(ctx context.Context) error {
	if m.snapshots == nil {
		return nil
	}
	ops, err := m.snapshots.Operations()
	if err != nil {
		return fmt.Errorf("snapshot recovery: %w", err)
	}
	handled := map[string]bool{}
	for _, op := range ops {
		handled[op.VMID] = true
		slog.Info("snapshot recovery: interrupted operation", "kind", op.Kind, "vm_id", op.VMID, "snapshot", op.Snapshot, "phase", op.Phase)
		switch op.Kind {
		case snapshot.OperationRestore:
			err = m.recoverRestore(ctx, op)
		case snapshot.OperationCreate:
			err = m.recoverCreate(ctx, op)
		default:
			err = fmt.Errorf("unknown operation kind %q", op.Kind)
		}
		if err != nil {
			return fmt.Errorf("snapshot recovery %s: %w", op.VMID, err)
		}
		if err := m.snapshots.RemoveOperation(op.VMID); err != nil {
			return fmt.Errorf("snapshot recovery: %w", err)
		}
	}
	for _, v := range m.List() {
		if v.GetState() == StateRestoring && !handled[v.ID] {
			if err := m.abandonRestore(v); err != nil {
				return err
			}
		}
	}
	removed, err := m.snapshots.RecoverStaging()
	if len(removed) > 0 {
		slog.Info("snapshot recovery: removed incomplete staging entries", "entries", removed)
	}
	return err
}

func (m *FirecrackerManager) recoverRestore(ctx context.Context, op snapshot.Operation) error {
	socket := m.vmSockPath(op.VMID)
	pid := op.PID
	owned := pid > 0 && processAlive(pid) && snapshotSupervisorOwned(pid, op.VMID)
	if pid <= 0 {
		// The supervisor is launched after the journal names no pid and
		// before it names one: a daemon that died in between left one that
		// only its socket identifies.
		pid = findNativeFCSupervisor(op.VMID)
		owned = pid > 0
	}
	v, err := m.store.Get(op.VMID)
	if err != nil {
		if owned {
			m.terminateSnapshotSupervisor(pid, socket)
		}
		return nil
	}
	switch v.GetState() {
	case StateRunning:
		// Committed and persisted before the journal was removed; the store
		// already re-adopted (or marked stopped) the supervisor by PID.
		return m.store.Save(v)
	case StateRestoring:
		if owned {
			if m.snapshotGuestRunning(ctx, socket) {
				p, _ := os.FindProcess(pid)
				now := time.Now()
				v.mu.Lock()
				v.State = StateRunning
				v.pid = pid
				v.proc = &osProcess{p}
				if v.StartedAt == nil {
					v.StartedAt = &now
				}
				v.mu.Unlock()
				if err := m.store.Save(v); err != nil {
					return err
				}
				go adoptMonitor(m.store, v)
				slog.Info("snapshot recovery: adopted restored guest", "vm_id", v.ID, "pid", pid)
				return nil
			}
			m.terminateSnapshotSupervisor(pid, socket)
		}
		return m.abandonRestore(v)
	default:
		if owned {
			m.terminateSnapshotSupervisor(pid, socket)
		}
	}
	return m.store.Save(v)
}

func (m *FirecrackerManager) abandonRestore(v *VM) error {
	now := time.Now()
	v.mu.Lock()
	if v.State != StateRestoring {
		v.mu.Unlock()
		return nil
	}
	v.State = StateStopped
	v.StoppedAt = &now
	v.DaemonRecovered = true
	v.pid = 0
	v.proc = nil
	close(v.done)
	v.mu.Unlock()
	m.abandonRestoreHost(v)
	v.AddWarning("snapshot restore was interrupted by a daemon restart and rolled back; the VM is stopped")
	if err := m.store.Save(v); err != nil {
		return fmt.Errorf("snapshot recovery: persist rolled-back vm: %w", err)
	}
	slog.Info("snapshot recovery: rolled back interrupted restore", "vm_id", v.ID)
	return nil
}

func (m *FirecrackerManager) recoverCreate(ctx context.Context, op snapshot.Operation) error {
	v, err := m.store.Get(op.VMID)
	if err != nil || v.GetState() != StateRunning {
		return nil
	}
	socket := m.vmSockPath(v.ID)
	wait, cancel := context.WithTimeout(ctx, snapshotRecoverWait)
	defer cancel()
	if err := m.awaitSnapshotGuestSettled(wait, socket, snapshotRecoverWait); err != nil {
		return fmt.Errorf("confirm interrupted capture state: %w", err)
	}
	if m.snapshotGuestRunning(wait, socket) {
		return nil
	}
	if err := m.resumeSnapshotGuest(wait, socket); err != nil {
		return fmt.Errorf("resume interrupted capture: %w", err)
	}
	slog.Info("snapshot recovery: resumed guest paused by interrupted capture", "vm_id", v.ID)
	return nil
}

// terminateSupervisorPID stops a VMM process this daemon no longer parents:
// SIGTERM, then SIGKILL after snapshotTermGrace. Callers must have verified
// ownership by PID and VM-specific socket.
func terminateSupervisorPID(pid int, socket string) {
	terminatePID(pid)
	deadline := time.Now().Add(snapshotTermGrace)
	for processAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if processAlive(pid) {
		killPID(pid)
	}
	_ = os.Remove(socket)
	if !processAlive(pid) {
		slog.Info("snapshot recovery: terminated orphan restore supervisor", "pid", pid)
	}
}

// SnapshotList returns every store entry, including invalid ones.
func (m *FirecrackerManager) SnapshotList() ([]snapshot.Entry, error) {
	if m.snapshots == nil {
		return nil, fmt.Errorf("%w: the snapshot store is not configured", ErrSnapshotUnsupported)
	}
	return m.snapshots.List()
}

// SnapshotInspect reads a sidecar without hashing components.
func (m *FirecrackerManager) SnapshotInspect(name string) (snapshot.Info, error) {
	if m.snapshots == nil {
		return snapshot.Info{}, fmt.Errorf("%w: the snapshot store is not configured", ErrSnapshotUnsupported)
	}
	return m.snapshots.Get(name)
}

// SnapshotRemove deletes an entry not used by a restore.
func (m *FirecrackerManager) SnapshotRemove(name string) error {
	if m.snapshots == nil {
		return fmt.Errorf("%w: the snapshot store is not configured", ErrSnapshotUnsupported)
	}
	return m.snapshots.Remove(name)
}

func snapshotEligible(c Config, caps fcCapabilities) error {
	if c.NetworkName == "" {
		return fmt.Errorf("%w: v1 snapshots require a VM attached to a named Jerboa network", ErrSnapshotUnsupported)
	}
	return snapshotPlatformEligible(c, caps)
}

// validateRestoreTarget checks that the snapshot was taken of this VM, in its
// current configuration and network identity, by this backend, and lets the
// platform check the artifact itself.
func (m *FirecrackerManager) validateRestoreTarget(v *VM, info snapshot.Info, a snapshot.Artifact) error {
	c := v.Cfg
	if info.VMID != v.ID {
		return fmt.Errorf("snapshot %s belongs to VM %s; v1 restores only into the same VM", info.Name, info.VMID)
	}
	if info.Backend != snapshotBackend {
		return fmt.Errorf("snapshot backend %q is not %s", info.Backend, snapshotBackend)
	}
	if info.ConfigSHA256 != snapshotConfigDigest(v) {
		return fmt.Errorf("VM configuration differs from the snapshot (its image, resources, network, environment or volumes changed)")
	}
	subnet, err := snapshotSubnet(c)
	if err != nil {
		return err
	}
	n := info.Network
	if n.Name != c.NetworkName || n.IP != c.IPAddress || n.Gateway != c.GatewayIP || n.Subnet != subnet ||
		!slices.Equal(n.Aliases, nonNil(c.NetworkAliases)) && (len(n.Aliases) != 0 || len(c.NetworkAliases) != 0) {
		return fmt.Errorf("snapshot network identity does not match the VM")
	}
	if !slices.Equal(info.Ports, snapshotPorts(c.PortMaps)) && (len(info.Ports) != 0 || len(c.PortMaps) != 0) {
		return fmt.Errorf("snapshot published ports do not match the VM")
	}
	mac := snapshotGuestMAC(v)
	if n.MAC != mac {
		return fmt.Errorf("snapshot MAC %s does not match the VM MAC %s", n.MAC, mac)
	}
	return m.checkRestoreArtifact(v, a, mac)
}

// snapshotVolume is what the digest records of one volume: a restore opens
// that file in place as the drive at that position, mounted there, in that
// mode.
type snapshotVolume struct {
	DiskPath, GuestPath, Label string
	ReadOnly                   bool
}

// snapshotConfigDigest fingerprints the configuration a restore depends on.
// Environment values are hashed, never stored in the sidecar. VolumeSet is
// omitted when the VM has no volume, so the digest of such a VM is the one
// earlier versions recorded.
func snapshotConfigDigest(v *VM) string {
	c := v.Cfg
	env := sha256.Sum256([]byte(strings.Join(c.Env, "\x00")))
	var vols []snapshotVolume
	for _, vol := range c.Volumes {
		vols = append(vols, snapshotVolume{DiskPath: filepath.Clean(vol.DiskPath), GuestPath: vol.GuestPath, Label: vol.Label, ReadOnly: vol.ReadOnly})
	}
	doc := struct {
		ID, Architecture, ImagePath, ImageDigest, Memory string
		CPUs                                             int
		EmulateX86                                       bool
		Network, IP, Gateway, Mask                       string
		Aliases                                          []string
		Ports                                            []snapshot.PortInfo
		EnvSHA256                                        string
		Volumes                                          int
		DiskIOPS                                         uint64
		DiskBPS                                          int64
		VolumeSet                                        []snapshotVolume `json:",omitempty"`
	}{v.ID, c.Architecture, c.ImagePath, c.ImageDigest, c.Memory, max(c.CPUs, 1), c.EmulateX86,
		c.NetworkName, c.IPAddress, c.GatewayIP, c.SubnetMask, nonNil(c.NetworkAliases), nonNil(snapshotPorts(c.PortMaps)),
		hex.EncodeToString(env[:]), len(c.Volumes), c.DiskIOPS, c.DiskBPS, vols}
	data, _ := json.Marshal(doc)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func snapshotPorts(pms []PortMap) []snapshot.PortInfo {
	var out []snapshot.PortInfo
	for _, p := range pms {
		out = append(out, snapshot.PortInfo{HostPort: p.HostPort, GuestPort: p.GuestPort, Protocol: string(p.Protocol), BindAddr: p.BindAddr})
	}
	return out
}

func snapshotSubnet(c Config) (string, error) {
	mask := c.SubnetMask
	if mask == "" {
		mask = "24"
	}
	_, n, err := net.ParseCIDR(c.IPAddress + "/" + mask)
	if err != nil {
		return "", fmt.Errorf("invalid VM network address: %w", err)
	}
	return n.String(), nil
}

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// vmmDo sends one request to a VMM's API on its Unix socket and returns the
// status and at most 1 MiB of the response body. ctx bounds the whole call.
func vmmDo(ctx context.Context, socket, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("encode request: %w", err)
		}
		rd = bytes.NewReader(data)
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, rd)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, data, fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, data, nil
}

// vmmFault formats an error response of a Firecracker-style API.
func vmmFault(prefix, path string, code int, data []byte) error {
	var f struct {
		Code    string `json:"fault_code"`
		Message string `json:"fault_message"`
	}
	_ = json.Unmarshal(data, &f)
	msg := f.Message
	if msg == "" {
		msg = string(bytes.TrimSpace(data))
	}
	return fmt.Errorf("%s %s: HTTP %d: %s", prefix, path, code, msg)
}
