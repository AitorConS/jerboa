//go:build linux || (darwin && arm64)

package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/snapshot"
)

// FCOption configures a FirecrackerManager.
type FCOption func(*FirecrackerManager)

// WithFCSecurity supplies the macOS VMM's security JSON object, which then
// states every outbound permission: nothing is added to it but the published
// ports of each VM. Without it guests reach public addresses (see
// defaultFCPolicy).
func WithFCSecurity(data []byte) FCOption {
	return func(m *FirecrackerManager) { m.fcSecurity = append([]byte(nil), data...) }
}

// WithFCDefaultDNS names the resolver ("ip:port") macOS guests use when no
// security object was supplied; empty leaves them without external DNS.
func WithFCDefaultDNS(upstream string) FCOption {
	return func(m *FirecrackerManager) { m.fcDefaultDNS = upstream }
}

// WithFCStore injects a custom Store implementation.
func WithFCStore(s Store) FCOption {
	return func(m *FirecrackerManager) { m.store = s }
}

// WithFCCommandFunc injects a custom command builder (for tests).
func WithFCCommandFunc(fn CommandFunc) FCOption {
	return func(m *FirecrackerManager) { m.mkCmd = fn }
}

// WithFCMetrics injects a sink for VM lifecycle counters (auto-restarts, errors).
func WithFCMetrics(s MetricsSink) FCOption {
	return func(m *FirecrackerManager) { m.metrics = s }
}

// WithFCMetricsDir makes each Linux Firecracker VM write its device metrics
// (per-drive bytes, operations, flushes and latency aggregates) as JSON lines
// to <dir>/fc-<id>-metrics.json for storage profiling. Empty disables it.
// Firecracker flushes metrics periodically and on the FlushMetrics action.
func WithFCMetricsDir(dir string) FCOption {
	return func(m *FirecrackerManager) { m.metricsDir = dir }
}

// WithFCTrustedImages lets VM starts skip re-hashing store disks that the
// image store has already verified.
func WithFCTrustedImages(fn TrustedImageFunc) FCOption {
	return func(m *FirecrackerManager) { m.trustedImage = fn }
}

// WithFCJerboaKernel names the Rust kernel that boots images built for it
// (image kernel "jerboa"). Empty: such images are refused.
func WithFCJerboaKernel(path string) FCOption {
	return func(m *FirecrackerManager) { m.jerboaKernel = path }
}

// WithFCDiskDir sets the directory for per-VM private root disks. It should be
// on the same filesystem as the image store so disks can be cloned instead of
// copied. Empty uses the system temp dir.
func WithFCDiskDir(dir string) FCOption {
	return func(m *FirecrackerManager) { m.diskDir = dir }
}

// FirecrackerManager implements Manager by spawning firecracker processes
// configured via a JSON config file and managed via the Firecracker REST API
// over a per-VM Unix socket.
//
// Linux limitations vs. QEMUManager (macOS uses the separate HVF adapter):
//   - TAP networking only (like QEMU now): port maps require a NetworkName and
//     are rejected at Start otherwise. Publishing is done by the userspace
//     forwarder, shared with QEMU.
//   - DiskIOPS / DiskBPS map to the root drive's token bucket rate limiter.
//   - On Windows, Firecracker runs inside WSL2; KVM must be available in WSL2.
//   - The kernel image must be a flat ELF vmlinux compatible with Firecracker
//     (different from the BIOS-bootable kernel.img used by QEMU).
type FirecrackerManager struct {
	nativeNetworkHost
	trustedImage TrustedImageFunc
	store        Store
	fcBin        string
	kernelImage  string
	// jerboaKernel is the Rust kernel, for images built for it; empty when
	// the daemon was given none.
	jerboaKernel string
	fcSecurity   json.RawMessage
	fcDefaultDNS string
	// noPeerControl records that the VMM rejected security.unix_control
	// (an older build); direct VM-to-VM links are then never offered to it.
	noPeerControl atomic.Bool //nolint:unused // only macOS VMMs take a peer control socket
	// fcCaps is what the VMM declared it can run, asked once (macOS only).
	fcCapsOnce sync.Once //nolint:unused // only macOS VMMs declare capabilities
	fcCaps     any       //nolint:unused // only macOS VMMs declare capabilities
	// peerControlOK records that the VMM accepted a config offering it.
	peerControlOK atomic.Bool //nolint:unused // only macOS VMMs take a peer control socket
	mkCmd         CommandFunc
	hchecker      *HealthChecker
	// Platform hooks for the VMM control and runtime paths.
	vmSockPath         func(id string) string            // socket path as seen by the firecracker process
	cfgPathForProcess  func(path string) string          // translates config file path for the FC process
	shutdownAPI        func(path string) error           // asks the guest to power down
	shutdownPath       func(id string) string            // endpoint handed to shutdownAPI
	rewriteConfigPaths func(cfg *fcVMConfig)             // rewrites paths inside the FC JSON config
	vmmLogPath         func(id string) string            // path for Firecracker's --log-path arg
	readVMMLog         func(path string) ([]byte, error) // reads VMM log (may use wsl on Windows)
	shutdownGrace      time.Duration                     // outer bound after requesting guest shutdown
	metrics            MetricsSink
	diskDir            string
	metricsDir         string
	// applyLimits places the firecracker process into a per-VM cgroup with the
	// requested CPU/memory limits, returning an error the caller turns into a
	// failed Start. Defaults to defaultApplyLimits; tests override it.
	applyLimits func(v *VM, pid int) error
	// claims coordinates snapshot create/restore with stop, kill, remove and
	// automatic restart; snapshots is nil when the snapshot store is disabled.
	claims    lifecycleClaims
	snapshots *snapshot.Store
}

// NewFirecrackerManager returns a FirecrackerManager.
// fcBin is the path to the firecracker binary.
// kernelImage is the path to a Firecracker-compatible vmlinux ELF kernel.
func NewFirecrackerManager(fcBin, kernelImage string, opts ...FCOption) *FirecrackerManager {
	m := &FirecrackerManager{
		store:              NewMemoryStore(),
		fcBin:              fcBin,
		kernelImage:        kernelImage,
		mkCmd:              defaultCommandFunc,
		hchecker:           NewHealthChecker(),
		vmSockPath:         fcSocketPath,
		cfgPathForProcess:  func(p string) string { return p },
		shutdownAPI:        fcRequestPowerdown,
		shutdownPath:       fcVsockPath,
		rewriteConfigPaths: func(*fcVMConfig) {},
		vmmLogPath:         func(id string) string { return filepath.Join(qmpRuntimeDir(), "fc-"+id+"-vmm.log") },
		readVMMLog:         os.ReadFile,
		shutdownGrace:      fcStopGracePeriod,
		applyLimits:        defaultApplyLimits,
	}
	platformInitFC(m)
	for _, o := range opts {
		o(m)
	}
	return m
}

// Store returns the underlying Store.
func (m *FirecrackerManager) Store() Store { return m.store }

// Create registers a new VM with the given config.
func (m *FirecrackerManager) Create(_ context.Context, cfg Config) (*VM, error) {
	if err := validateVMConfig(cfg); err != nil {
		return nil, fmt.Errorf(vmmName+" create: %w", err)
	}
	v, err := m.store.Create(cfg)
	if err != nil {
		return nil, fmt.Errorf(vmmName+" create: %w", err)
	}
	return v, nil
}

// Start writes a Firecracker config file and launches the firecracker process.
// The VM boots immediately upon process start (no separate InstanceStart call needed).
func (m *FirecrackerManager) Start(ctx context.Context, id string) error {
	v, release, err := m.claimVM(id, "start")
	if err != nil {
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	defer release()
	if err := m.validateFCPlatform(v.Cfg); err != nil {
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	if err := validatePortNetwork(v.Cfg); err != nil {
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	// The API and vsock sockets, the config file and the VMM log live in the
	// private runtime dir; without one the VM is not started.
	if _, err := vmRuntimeDir(); err != nil {
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	if err := v.transition(StateStarting); err != nil {
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}

	// Give this VM its own uniquely named TAP device. Several VMs can share a
	// network (and its bridge), but a TAP can be enslaved to only one VM, so the
	// device name must be per-VM rather than per-network.
	if runtime.GOOS != "darwin" && v.Cfg.NetworkName != "" && v.Cfg.TapName == "" {
		v.Cfg.TapName = tapDeviceName(v.ID)
	}

	// Firecracker, unlike QEMU, does not create the tap or wire the bridge: it
	// opens an existing tap by name. Set up the persistent tap + bridge here,
	// before launching, so the guest is reachable on the host network.
	if runtime.GOOS != "darwin" && v.Cfg.NetworkName != "" {
		if err := setupTAPNetwork(v.Cfg); err != nil {
			slog.Warn(vmmName+" start: network setup failed", "vm_id", id, "err", err)
		}
	}

	// Boot off a private per-VM clone of the base image. Firecracker opens the
	// root drive read-write with no copy-on-write, so pointing several VMs at the
	// shared store image would corrupt it; the clone gives each VM ephemeral
	// scratch space and leaves the base pristine. Attached volumes stay shared
	// and persistent — only the rootfs is cloned.
	rootfs := m.rootfsPath(id)
	if err := prepareBootDisk(rootfs, v.Cfg.ImagePath, v.Cfg.ImageDigest, v.Cfg.MinDiskSize, m.trustedImage); err != nil {
		_ = v.transition(StateStopped)
		return fmt.Errorf(vmmName+" start %s: copy rootfs: %w", id, err)
	}

	cleanup, err := m.prepareFCHost(v)
	if err != nil {
		_ = v.transition(StateStopped)
		_ = os.Remove(rootfs)
		return fmt.Errorf(vmmName+" host network: %w", err)
	}
	hostOwned := true
	defer func() {
		if hostOwned && cleanup != nil {
			cleanup()
		}
	}()
	sockPath := m.vmSockPath(id)
	cfgPath, err := m.writeFCConfig(id, v.Cfg, rootfs)
	if err != nil {
		_ = v.transition(StateStopped)
		_ = os.Remove(rootfs)
		return fmt.Errorf(vmmName+" start %s: write config: %w", id, err)
	}
	configOwned := true
	defer func() {
		if configOwned {
			cleanupFCConfig(cfgPath)
		}
	}()

	// --log-path separates Linux Firecracker's VMM log lines from stdout so
	// only the VM serial console reaches logBuf. The macOS adapter writes its
	// diagnostics to stderr, which is captured below, and has no --log-path.
	vmmLog := m.vmmLogPath(id)
	// Firecracker opens --log-path without O_CREAT and aborts if the file is
	// missing ("Could not initialize logger: ... No such file or directory"),
	// so create it before launching on Linux. The macOS adapter does not use it.
	if runtime.GOOS != "darwin" {
		if err := ensureFile(vmmLog); err != nil {
			_ = v.transition(StateStopped)
			_ = os.Remove(cfgPath)
			_ = os.Remove(rootfs)
			return fmt.Errorf(vmmName+" start %s: create vmm log: %w", id, err)
		}
	}
	if err := m.preflightFCConfig(ctx, v.Cfg, cfgPath); err != nil {
		_ = v.transition(StateStopped)
		_ = os.Remove(rootfs)
		_ = os.Remove(vmmLog)
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	args := []string{"--api-sock", sockPath, "--config-file", m.cfgPathForProcess(cfgPath), "--log-path", vmmLog}
	if v.Cfg.ImageKernel == imageKernelJerboa {
		// The Rust kernel finds its devices on PCI only.
		args = append(args, "--enable-pci")
	}
	cmd := m.mkCmd(ctx, m.fcBin, args...)
	if runtime.GOOS == "darwin" {
		cmd = m.mkCmd(ctx, m.fcBin, "--api-sock", sockPath, "--config-file", cfgPath)
	}

	var stdout io.Writer = &v.logBuf
	if v.Cfg.Attach {
		// Never blocks: the VM is reaped whether or not anyone reads its console.
		pipe := newAttachPipe()
		v.mu.Lock()
		v.logPipeReader = pipe
		v.logPipeWriter = pipe
		v.mu.Unlock()
		stdout = io.MultiWriter(&v.logBuf, pipe)
	}
	cmd.Stdout = stdout
	cmd.Stderr = io.Discard
	if runtime.GOOS == "darwin" {
		cmd.Stderr = &v.logBuf
	}

	// The guest connects as it boots: the daemon listens first.
	control, err := m.listenFCControl(v)
	if err != nil {
		_ = v.transition(StateStopped)
		_ = os.Remove(rootfs)
		_ = os.Remove(vmmLog)
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	if err := cmd.Start(); err != nil {
		if control != nil {
			control.Close()
			_ = os.Remove(fcControlPath(v.ID))
		}
		_ = v.transition(StateStopped)
		_ = os.Remove(cfgPath)
		_ = os.Remove(rootfs)
		return fmt.Errorf(vmmName+" start %s: launch: %w", id, err)
	}
	configOwned = false
	hostOwned = false
	exit := watchFCExit(cmd)

	now := time.Now()
	v.mu.Lock()
	v.proc = &osProcess{cmd.Process}
	v.pid = cmd.Process.Pid
	v.StartedAt = &now
	v.control = control
	v.mu.Unlock()

	// Wire per-VM runtime stats from the firecracker process PID + tap device,
	// same as the QEMU backend. Without this the VM reported the "fallback"
	// source with zero CPU/mem/net counters.
	if newStatsCollector != nil {
		collector := newStatsCollector(cmd.Process.Pid, v)
		v.SetStatsProvider(collector.Collect)
	}

	// abort tears down a process whose post-launch setup failed, before the VM is
	// committed as a monitored "running" instance. It reuses the normal monitor
	// with explicit-stop set so teardown (tap, temp files) and restart-suppression
	// match a clean stop; the failure is returned to the caller, not swallowed.
	// The monitor runs to completion before Start returns: the VM is then
	// stopped, so the caller can remove it (run --rm, or the cleanup of a failed
	// run). The process was killed, so the wait is short; an explicit stop never
	// restarts.
	abort := func() {
		v.SetExplicitStop()
		_ = cmd.Process.Kill()
		m.monitor(v, cmd, exit, sockPath, cfgPath, vmmLog, rootfs)
	}
	if err := awaitFCReady(ctx, sockPath, exit); err != nil {
		// Before abort: the monitor deletes the config the VMM is asked about.
		err = m.explainFCStart(ctx, cfgPath, err)
		abort()
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}

	// Resource limits are applied only when explicitly requested. If they cannot
	// be honored the run FAILS rather than launching a VM without the isolation
	// the user asked for.
	if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
		if err := m.applyLimits(v, cmd.Process.Pid); err != nil {
			abort()
			return fmt.Errorf(vmmName+" start %s: %w", id, err)
		}
	}

	if err := v.transition(StateRunning); err != nil {
		// Tear down through monitor like the other post-launch failures: a bare
		// Kill would leave cmd.Wait unrun (zombie) and leak the rootfs copy, the
		// config file, the VMM log, the API socket, and the tap device.
		abort()
		return fmt.Errorf(vmmName+" start %s: %w", id, err)
	}
	// A running VM the registry has no record of is an orphan after the next
	// daemon start: nothing would know its process, tap or disk. If the state
	// cannot be written (a full disk), the start fails and the process goes.
	if err := m.store.Save(v); err != nil {
		abort()
		return fmt.Errorf(vmmName+" start %s: record running state: %w", id, err)
	}

	// A published port that never binds is a broken run, so a port-forwarder start
	// failure FAILS the run instead of leaving a "running" VM whose published port
	// silently does not work.
	if len(v.Cfg.PortMaps) > 0 && runtime.GOOS == "linux" {
		fwd, fwdErr := network.PublishPorts(v.Cfg.IPAddress, v.Cfg.bridge(), toNetworkPortForwards(v.Cfg.PortMaps))
		if fwdErr != nil {
			abort()
			return fmt.Errorf(vmmName+" start %s: publish ports: %w", id, fwdErr)
		}
		v.mu.Lock()
		v.portFwd = fwd
		v.mu.Unlock()
	}

	prepareNativeFCHealth(v)
	m.hchecker.Start(ctx, v)
	go m.monitor(v, cmd, exit, sockPath, cfgPath, vmmLog, rootfs)
	// Watch the boot log for a volume that fails to mount, so the silent
	// data-loss case surfaces as a visible warning instead of vanishing writes.
	if len(v.Cfg.Volumes) > 0 {
		go watchVolumeMounts(ctx, v)
	}
	return nil
}

// Stop asks the guest to power down and waits up to shutdownGrace for the VMM to
// exit, then kills it. A guest that cannot take the request (a kernel without
// the vsock power-down handler, or one that has not brought vsock up yet) gets
// SIGTERM to the VMM instead, as before.
func (m *FirecrackerManager) Stop(ctx context.Context, id string) error {
	v, release, err := m.claimVM(id, "stop")
	if err != nil {
		return fmt.Errorf(vmmName+" stop %s: %w", id, err)
	}
	defer release()
	// Stopping an already-stopped VM is a no-op (idempotent), like `docker stop`.
	if v.GetState() == StateStopped {
		return nil
	}
	if err := v.transition(StateStopping); err != nil {
		return fmt.Errorf(vmmName+" stop %s: %w", id, err)
	}
	_ = m.store.Save(v)
	m.hchecker.Stop(v.ID)
	v.SetExplicitStop()

	v.mu.RLock()
	proc := v.proc
	control := v.control
	v.mu.RUnlock()
	if proc == nil {
		return nil
	}

	// The Rust kernel is asked on its control channel: it signals the
	// program, waits for it and settles the disks before it powers off.
	if control != nil && control.Shutdown(fcJerboaGrace(m.shutdownGrace), uint8(syscall.SIGTERM)) {
		select {
		case <-v.Done():
			return nil
		case <-time.After(m.shutdownGrace):
		case <-ctx.Done():
		}
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf(vmmName+" stop %s: kill after grace: %w", id, err)
		}
		return nil
	}

	// Ask the guest to shut down: Nanos sends SIGTERM to its processes, waits
	// for them, and syncs its filesystems before powering off. On Linux the
	// request goes over vsock (upstream Firecracker has no power button and its
	// SendCtrlAltDel only exists on x86); the macOS VMM raises a power button.
	// If the guest cannot take the request, terminate the VMM directly instead
	// of waiting out the grace period: the root disk is a per-VM clone
	// discarded on exit, and volume writes the guest already flushed are on
	// host storage (volumes default to cache_type Writeback).
	//
	// id may be a name or ID prefix; the endpoint is named after the resolved ID.
	if err := m.shutdownAPI(m.shutdownPath(v.ID)); err != nil {
		slog.Info(vmmName+" stop: guest did not accept the shutdown request, terminating the VMM", "vm_id", v.ID, "err", err)
		if sigErr := proc.signal(syscall.SIGTERM); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
			_ = proc.kill()
			return nil
		}
	}

	select {
	case <-v.Done():
		return nil
	case <-time.After(m.shutdownGrace):
	case <-ctx.Done():
	}
	if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf(vmmName+" stop %s: kill after grace: %w", id, err)
	}
	return nil
}

// Kill immediately terminates the firecracker process.
func (m *FirecrackerManager) Kill(_ context.Context, id string) error {
	v, release, err := m.claimVM(id, "kill")
	if err != nil {
		return fmt.Errorf(vmmName+" kill %s: %w", id, err)
	}
	defer release()
	// Killing an already-stopped VM is a no-op (idempotent).
	if v.GetState() == StateStopped {
		return nil
	}
	if err := v.transition(StateStopping); err != nil {
		return fmt.Errorf(vmmName+" kill %s: %w", id, err)
	}
	_ = m.store.Save(v)
	m.hchecker.Stop(v.ID)
	v.SetExplicitStop()

	v.mu.RLock()
	proc := v.proc
	v.mu.RUnlock()
	if proc != nil {
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf(vmmName+" kill %s: %w", id, err)
		}
	}
	return nil
}

// Signal sends sig to the VM. SIGKILL kills the host process immediately;
// all other signals use the normal graceful Stop lifecycle, including its
// exclusive claim, stopping state, timeout and OS-level fallback.
func (m *FirecrackerManager) Signal(ctx context.Context, id string, sig os.Signal) error {
	if sig == syscall.SIGKILL {
		return m.Kill(ctx, id)
	}
	// The Rust kernel raises the signal on the program itself.
	if n, ok := sig.(syscall.Signal); ok && n > 0 && n < 65 {
		if v, err := m.store.Resolve(id); err == nil {
			v.mu.RLock()
			control := v.control
			v.mu.RUnlock()
			if control != nil && control.Signal(uint8(n)) {
				return nil
			}
		}
	}
	return m.Stop(ctx, id)
}

// Remove deletes a stopped VM from the registry.
func (m *FirecrackerManager) Remove(_ context.Context, id string) error {
	v, release, err := m.claimVM(id, "remove")
	if err != nil {
		return fmt.Errorf(vmmName+" remove %s: %w", id, err)
	}
	defer release()
	return m.removeClaimed(id, v)
}

// RemoveVM deletes v only while it is still the registration under v.ID.
func (m *FirecrackerManager) RemoveVM(_ context.Context, v *VM) error {
	release, err := m.claimExact(v, "remove")
	if err != nil {
		return fmt.Errorf(vmmName+" remove %s: %w", v.ID, err)
	}
	defer release()
	return m.removeClaimed(v.ID, v)
}

// removeClaimed removes v, on which the caller holds the remove claim.
func (m *FirecrackerManager) removeClaimed(id string, v *VM) error {
	if st := v.GetState(); st != StateStopped && st != StateCreated {
		return fmt.Errorf(vmmName+" remove %s: vm is %s, must be stopped first", id, st)
	}
	m.hchecker.Stop(v.ID)
	if err := m.store.Remove(v.ID); err != nil {
		return fmt.Errorf(vmmName+" remove %s: %w", id, err)
	}
	return nil
}

// Get returns the VM with the given id, name, or ID prefix.
func (m *FirecrackerManager) Get(id string) (*VM, error) {
	v, err := m.store.Resolve(id)
	if err != nil {
		return nil, fmt.Errorf(vmmName+" get %s: %w", id, err)
	}
	return v, nil
}

// List returns all registered VMs.
func (m *FirecrackerManager) List() []*VM {
	return m.store.List()
}

// setupTAPNetwork creates the persistent tap device and (idempotently) the
// bridge, attaching the tap so the guest's static IP is reachable from the
// host. Both hypervisors must do this before the process launches: the tap has
// to exist and be bridged before the guest brings its interface up. (QEMU is
// told script=no,downscript=no so it consumes this pre-made tap instead of
// running /etc/qemu-ifup.)
func setupTAPNetwork(cfg Config) error {
	if cfg.GatewayIP != "" {
		// Fail closed: a guest is never put on a bridge the guard does not
		// protect. Checked before anything is created on the host.
		if err := network.RequireGuard(); err != nil {
			return err
		}
	}
	if err := network.CreateTAPDevice(cfg.tapDevice()); err != nil {
		return err
	}
	if cfg.GatewayIP == "" {
		return nil
	}
	bridgeName := cfg.bridge()
	mask := cfg.SubnetMask
	if mask == "" {
		mask = "24"
	}
	if err := network.EnsureBridge(network.BridgeConfig{Name: bridgeName, CIDR: cfg.GatewayIP + "/" + mask}); err != nil {
		return err
	}
	if cfg.IPAddress != "" {
		// Bind the tap to the guest's MAC and IP before the guest can send.
		if err := network.GuardTap(cfg.tapDevice(), guestMACFromIP(cfg.IPAddress), cfg.IPAddress); err != nil {
			return err
		}
	}
	return network.AttachTAP(cfg.tapDevice(), bridgeName)
}

// teardownTAPNetwork undoes setupTAPNetwork for one VM. The bridge is left in
// place: it may be shared by other VMs and belongs to the network.
func teardownTAPNetwork(cfg Config, vmID, who string) {
	tap := cfg.tapDevice()
	if err := network.DetachTAP(tap); err != nil {
		slog.Debug(who+": detach tap", "vm_id", vmID, "err", err)
	}
	if err := network.DeleteTAPDevice(tap); err != nil {
		slog.Debug(who+": delete tap", "vm_id", vmID, "err", err)
	}
	if cfg.IPAddress != "" {
		network.UnguardTap(tap, guestMACFromIP(cfg.IPAddress), cfg.IPAddress)
	}
}

// Preserve supervisor failures even after the guest has emitted normal output.
// The attached stream must receive the diagnostic before its writer closes.
func recordFCExit(log io.Writer, attached io.Writer, err error) {
	if err == nil {
		return
	}
	message := fmt.Sprintf("["+vmmName+" error] %v\n", err)
	_, _ = io.WriteString(log, message)
	if attached != nil {
		_, _ = io.WriteString(attached, message)
	}
}

// fcExit is the VMM process's exit. It is waited for once, when the process
// starts, so that both the wait for the guest to boot and the monitor see it.
type fcExit struct {
	done chan struct{}
	err  error // valid once done is closed
}

func watchFCExit(cmd *exec.Cmd) *fcExit {
	e := &fcExit{done: make(chan struct{})}
	go func() {
		e.err = cmd.Wait()
		close(e.done)
	}()
	return e
}

func (m *FirecrackerManager) monitor(v *VM, cmd *exec.Cmd, exit *fcExit, sockPath, cfgPath, vmmLog, rootfs string) {
	defer recoverGoroutine(vmmName+" monitor", v.ID)
	exitErr := waitFCProcess(cmd, exit, sockPath)
	// Whether the run failed: the VMM's own failure, or the program's status
	// the Rust kernel says on its channel, where Firecracker ends with 0
	// whatever it was.
	failure := exitErr
	if code, known := closeFCControl(v); known && code != 0 && failure == nil {
		failure = fmt.Errorf("guest exited with code %d", code)
	}
	now := time.Now()
	v.mu.Lock()
	explicitStop := v.explicitStop
	var logWriter io.Writer
	if v.logPipeWriter != nil {
		logWriter = v.logPipeWriter
	}
	v.mu.Unlock()
	if !explicitStop {
		recordFCExit(&v.logBuf, logWriter, exitErr)
	}
	v.mu.Lock()
	v.StoppedAt = &now
	if v.logPipeWriter != nil {
		if explicitStop {
			_ = v.logPipeWriter.Close()
		} else {
			_ = v.logPipeWriter.CloseWithError(failure)
		}
	}
	fwd := v.portFwd
	v.portFwd = nil
	v.mu.Unlock()
	if fwd != nil {
		fwd.Close()
	}
	if v.Cfg.NetworkName != "" {
		teardownTAPNetwork(v.Cfg, v.ID, vmmName+" monitor")
	}

	// If the VM died with no serial output (e.g. Firecracker couldn't start the
	// microVM), surface the VMM log so `jerboa logs` shows the actual error.
	if exitErr != nil && len(v.logBuf.Bytes()) == 0 {
		if data, err := m.readVMMLog(vmmLog); err == nil && len(data) > 0 {
			_, _ = v.logBuf.Write([]byte("[" + vmmName + " error]\n"))
			_, _ = v.logBuf.Write(data)
		}
	}

	v.mu.Lock()
	cleanup := v.hostCleanup
	v.hostCleanup = nil
	v.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	_ = os.Remove(sockPath)
	if runtime.GOOS != "darwin" {
		_ = os.Remove(fcVsockPath(v.ID))
	}
	cleanupFCConfig(cfgPath)
	_ = os.Remove(vmmLog)
	_ = os.Remove(rootfs)

	if err := v.transition(StateStopped); err != nil {
		slog.Debug(vmmName+" monitor: transition to stopped", "vm_id", v.ID, "err", err)
	}
	if err := m.store.Save(v); err != nil {
		// Not fatal: the next daemon start finds the process gone and marks
		// the VM stopped. Until then the registry on disk says it runs.
		slog.Warn("monitor: record stopped state", "vm_id", v.ID, "err", err)
	}
	m.hchecker.Stop(v.ID)

	if explicitStop {
		return
	}
	if v.Cfg.Restart.Policy == RestartNever || v.Cfg.Restart.Policy == "" {
		return
	}
	// Firecracker has no isa-debug-exit channel, so there is no guest-exit-code
	// encoding to recover (that decoding is QEMU-specific — applying it here would
	// misread a plain Firecracker exit(1) as a clean guest exit(0)). The failure
	// signal is simply the raw hypervisor result: any abnormal (non-nil) exit is a
	// failure. QEMU, wired with isa-debug-exit, gets the precise clean-vs-crash
	// decision from isFailureExit instead.
	shouldRestart := v.Cfg.Restart.Policy == RestartAlways ||
		(v.Cfg.Restart.Policy == RestartOnFailure && failure != nil)
	if !shouldRestart {
		return
	}
	if max := v.Cfg.Restart.MaxRetries; max > 0 {
		v.mu.RLock()
		count := v.RestartCount
		v.mu.RUnlock()
		if count >= max {
			slog.Info(vmmName+" monitor: max retries reached", "vm_id", v.ID, "retries", count)
			return
		}
	}
	// Visible to snapshot restore during the backoff so a restore cannot race
	// the replacement for the same IP and name.
	m.claims.setRestartPending(v.ID, true)
	go m.restartVM(v)
}

func (m *FirecrackerManager) restartVM(old *VM) {
	old.mu.RLock()
	restartCount := old.RestartCount
	old.mu.RUnlock()

	backoff := restartBackoff(restartCount)
	slog.Info(vmmName+" monitor: restarting vm", "vm_id", old.ID, "attempt", restartCount+1, "backoff", backoff)
	time.Sleep(backoff)

	defer m.claims.setRestartPending(old.ID, false)
	_, release, err := m.claimVM(old.ID, opRestart)
	if err != nil {
		slog.Info(vmmName+" monitor: restart skipped", "vm_id", old.ID, "err", err)
		return
	}
	defer release()
	if st := old.GetState(); st != StateStopped {
		slog.Info(vmmName+" monitor: restart skipped; vm is no longer stopped", "vm_id", old.ID, "state", st)
		return
	}

	if m.metrics != nil {
		m.metrics.RecordRestart()
	}

	ctx := context.Background()
	newVM, err := m.store.Create(old.Cfg)
	if err != nil {
		slog.Error(vmmName+" monitor: failed to create replacement vm", "vm_id", old.ID, "err", err)
		if m.metrics != nil {
			m.metrics.RecordError()
		}
		return
	}
	newVM.mu.Lock()
	newVM.RestartCount = restartCount + 1
	newVM.mu.Unlock()
	_ = m.store.Save(newVM)

	if err := m.Start(ctx, newVM.ID); err != nil {
		slog.Error(vmmName+" monitor: failed to start replacement vm", "vm_id", newVM.ID, "err", err)
		if m.metrics != nil {
			m.metrics.RecordError()
		}
		return
	}
	slog.Info(vmmName+" monitor: replacement vm started", "old_id", old.ID, "new_id", newVM.ID)
	if err := m.store.Remove(old.ID); err != nil {
		slog.Warn(vmmName+" monitor: failed to remove old vm", "vm_id", old.ID, "err", err)
	}
}

// writeFCConfig generates and writes the Firecracker JSON config file for v.
// Returns the path to the written file.
func (m *FirecrackerManager) writeFCConfig(id string, cfg Config, rootfsPath string) (string, error) {
	if runtime.GOOS == "darwin" {
		return m.writeNativeFCConfig(id, cfg, rootfsPath)
	}
	memMiB, err := parseMiB(cfg.Memory)
	if err != nil {
		return "", fmt.Errorf("parse memory %q: %w", cfg.Memory, err)
	}
	cpus := cfg.CPUs
	if cpus <= 0 {
		cpus = 1
	}

	kernel, bootArgs := m.kernelImage, buildFCBootArgs(cfg)
	if cfg.ImageKernel == imageKernelJerboa {
		// The Rust kernel takes its configuration on the control channel;
		// it ignores what Firecracker puts on its command line.
		kernel, bootArgs = m.jerboaKernel, "jerboa"
	}

	fcCfg := fcVMConfig{
		BootSource: fcBootSource{
			KernelImagePath: kernel,
			BootArgs:        bootArgs,
		},
		Drives: []fcDrive{
			{
				DriveID:      "rootfs",
				PathOnHost:   rootfsPath,
				IsRootDevice: true,
				IsReadOnly:   false,
				// The root disk is a private per-VM clone deleted on exit, so
				// guest flushes buy no durability there.
				CacheType:   fcCacheUnsafe,
				IoEngine:    fcIOEngine(cfg),
				RateLimiter: fcRootRateLimiter(cfg),
			},
		},
		MachineConfig: fcMachineConfig{
			VcpuCount:  cpus,
			MemSizeMib: memMiB,
			HugePages:  fcHugePages(memMiB),
		},
		Balloon: fcBalloonConfig(),
	}

	for i, vol := range cfg.Volumes {
		fcCfg.Drives = append(fcCfg.Drives, fcDrive{
			DriveID:      fmt.Sprintf("vol%d", i),
			PathOnHost:   vol.DiskPath,
			IsRootDevice: false,
			IsReadOnly:   vol.ReadOnly,
			CacheType:    fcVolumeCacheType(cfg),
			IoEngine:     fcIOEngine(cfg),
		})
	}

	if cfg.NetworkName != "" {
		fcCfg.NetworkInterfaces = []fcNetworkInterface{
			{
				IfaceID:     "eth0",
				HostDevName: cfg.tapDevice(),
				// Firecracker leaves the guest NIC MAC unset otherwise, and Nanos
				// ends up with an all-zero MAC that bridges drop (ARP never
				// resolves). Assign a stable locally-administered MAC, like ops.
				GuestMAC: guestMACFromIP(cfg.IPAddress),
			},
		}
	}

	// The vsock device carries jerboa stop's power-down request to the guest,
	// and the Rust kernel's control channel.
	// Firecracker binds the socket itself and refuses an existing path, which a
	// VMM that was killed leaves behind.
	vsockPath := fcVsockPath(id)
	if err := os.Remove(vsockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove stale "+vmmName+" vsock socket: %w", err)
	}
	fcCfg.Vsock = &fcVsock{GuestCID: fcGuestCID, UDSPath: vsockPath}

	if m.metricsDir != "" {
		// Firecracker opens an existing metrics file; it does not create one.
		if err := os.MkdirAll(m.metricsDir, 0o700); err != nil {
			return "", fmt.Errorf("create "+vmmName+" metrics dir: %w", err)
		}
		metricsPath := filepath.Join(m.metricsDir, "fc-"+id+"-metrics.json")
		f, err := os.OpenFile(metricsPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return "", fmt.Errorf("create "+vmmName+" metrics file: %w", err)
		}
		_ = f.Close()
		fcCfg.Metrics = &fcMetrics{MetricsPath: metricsPath}
	}

	m.rewriteConfigPaths(&fcCfg)
	data, err := json.MarshalIndent(fcCfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal "+vmmName+" config: %w", err)
	}
	cfgPath := fcConfigPath(id)
	if err := os.WriteFile(cfgPath, data, 0600); err != nil {
		return "", fmt.Errorf("write "+vmmName+" config: %w", err)
	}
	return cfgPath, nil
}

// buildFCBootArgs constructs the kernel boot_args string for Nanos on Firecracker.
// Nanos reads environment variables and network config from kernel boot arguments
// (unlike QEMU where fw_cfg is used).
func buildFCBootArgs(cfg Config) string {
	// Standard args required by Firecracker + Nanos.
	args := "console=ttyS0 reboot=k panic=1 pci=off"

	// Environment variables: Nanos reads "environment.KEY=VALUE" from boot args.
	for _, kv := range cfg.Env {
		args += " environment." + kv
	}

	// Static network config via boot args (TAP only), using the interface-scoped
	// form ops uses: "en1.ipaddr=… en1.netmask=… en1.gateway=…". Nanos'
	// cmdline_apply turns the "en1." prefix into a nested en1 tuple that
	// init_network_iface looks up directly (the bare root-level form only hits a
	// deprecated fallback that assigns the address but does not fully bring the
	// interface up). The mask must be dotted-quad, not a CIDR suffix.
	if cfg.NetworkName != "" && cfg.IPAddress != "" {
		mask := cfg.SubnetMask
		if mask == "" {
			mask = "24"
		}
		args += fmt.Sprintf(" en1.ipaddr=%s en1.netmask=%s", cfg.IPAddress, cidrToNetmask(mask))
		if cfg.GatewayIP != "" {
			args += fmt.Sprintf(" en1.gateway=%s", cfg.GatewayIP)
		}
		// The bridge's MTU; Nanos sizes its RX buffers and TCP segments from it.
		args += fmt.Sprintf(" en1.mtu=%d", netconst.BridgeMTU)
	}

	// Volume mount points: Nanos reads "mounts.LABEL=/path" from boot args and,
	// via cmdline_apply, builds a nested "mounts" tuple that storage_set_mountpoints
	// consumes (init.c, applied before the unix process starts). Each attached
	// volume is matched to a mount by its TFS label. No fw_cfg is needed on
	// Firecracker — the cmdline is delivered directly, unlike QEMU.
	for _, vol := range cfg.Volumes {
		if vol.Label == "" || vol.GuestPath == "" {
			continue
		}
		args += fmt.Sprintf(" mounts.%s=%s", vol.Label, vol.GuestPath)
	}

	return args
}

// guestMACFromIP derives a stable, locally-administered unicast MAC from a
// guest IPv4 address (e.g. 10.100.0.6 -> "AA:FC:0A:64:00:06"). The AA:FC prefix
// is locally administered (matching ops' convention); the four IPv4 octets keep
// it unique per VM. Falls back to a fixed MAC if the IP cannot be parsed.
func guestMACFromIP(ip string) string {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return "AA:FC:00:00:00:01"
	}
	octets := make([]int, 4)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return "AA:FC:00:00:00:01"
		}
		octets[i] = n
	}
	return fmt.Sprintf("AA:FC:%02X:%02X:%02X:%02X", octets[0], octets[1], octets[2], octets[3])
}

// cidrToNetmask converts a CIDR prefix string (e.g. "24") to a dotted-quad
// netmask (e.g. "255.255.255.0"). Invalid input falls back to a /24 mask.
func cidrToNetmask(cidr string) string {
	n, err := strconv.Atoi(cidr)
	if err != nil || n < 0 || n > 32 {
		n = 24
	}
	var mask uint32 = 0xffffffff << (32 - n)
	if n == 0 {
		mask = 0
	}
	return fmt.Sprintf("%d.%d.%d.%d", byte(mask>>24), byte(mask>>16), byte(mask>>8), byte(mask))
}

// parseMiB converts a QEMU-style memory string ("256M", "1G", "512") to MiB.
func parseMiB(mem string) (int, error) {
	mem = strings.TrimSpace(mem)
	if mem == "" {
		return 128, nil
	}
	suffix := mem[len(mem)-1]
	switch suffix {
	case 'M', 'm':
		n, err := strconv.Atoi(mem[:len(mem)-1])
		if err != nil {
			return 0, fmt.Errorf("parseMiB: %w", err)
		}
		return n, nil
	case 'G', 'g':
		n, err := strconv.Atoi(mem[:len(mem)-1])
		if err != nil {
			return 0, fmt.Errorf("parseMiB: %w", err)
		}
		return n * 1024, nil
	case 'K', 'k':
		n, err := strconv.Atoi(mem[:len(mem)-1])
		if err != nil {
			return 0, fmt.Errorf("parseMiB: %w", err)
		}
		if n < 1024 {
			return 0, fmt.Errorf("parseMiB: %q is less than 1 MiB", mem)
		}
		return n / 1024, nil
	default:
		n, err := strconv.Atoi(mem)
		if err != nil {
			return 0, fmt.Errorf("parseMiB: %w", err)
		}
		return n, nil
	}
}

const (
	// fcGuestCID is the guest's vsock context ID; 0-2 are reserved.
	fcGuestCID = 3
	// fcVsockPowerdownPort must match VIRTIO_SOCK_POWERDOWN_PORT in
	// kernel/src/virtio/virtio_socket.c. A host connection to it makes Nanos
	// run its power button shutdown path.
	fcVsockPowerdownPort = 0x4a425057
	// fcStopGracePeriod leaves room for Nanos' own 30-second SIGTERM grace
	// period (UNIX_SHUTDOWN_TIMEOUT_SECS) plus the final filesystem sync before
	// the VMM is killed, matching the macOS backend.
	fcStopGracePeriod = 40 * time.Second
)

// fcVsockHandshakeTimeout bounds the power-down handshake. The guest answers
// from its virtio interrupt handler, so only a guest without a running vsock
// driver comes close to it. A variable so tests can shorten it.
var fcVsockHandshakeTimeout = 3 * time.Second

// fcVsockPath is the host socket backing the VM's vsock device.
func fcVsockPath(id string) string {
	return filepath.Join(qmpRuntimeDir(), "fc-"+id+"-vsock.sock")
}

// fcRequestPowerdown asks the guest to power down through Firecracker's vsock
// device, using its host-initiated connection protocol: write "CONNECT <port>"
// and read "OK <host port>" once the guest accepts. A kernel without the
// handler resets the connection, which Firecracker reports by closing the
// socket without a reply.
func fcRequestPowerdown(udsPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), fcVsockHandshakeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", udsPath)
	if err != nil {
		return fmt.Errorf("fc power-down: connect vsock: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(fcVsockHandshakeTimeout)); err != nil {
		return fmt.Errorf("fc power-down: %w", err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", fcVsockPowerdownPort); err != nil {
		return fmt.Errorf("fc power-down: send request: %w", err)
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, 64)).ReadString('\n')
	if err != nil {
		return fmt.Errorf("fc power-down: guest did not accept the request: %w", err)
	}
	if !strings.HasPrefix(reply, "OK ") {
		return fmt.Errorf("fc power-down: unexpected reply %q", strings.TrimSpace(reply))
	}
	return nil
}

// ensureFile creates an empty file at path (and any missing parent dirs) if it
// does not already exist.
func ensureFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create dir for %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // daemon-owned runtime log path
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

func fcSocketPath(id string) string {
	return filepath.Join(qmpRuntimeDir(), "fc-"+id+".sock")
}

func fcConfigPath(id string) string {
	return filepath.Join(qmpRuntimeDir(), "fc-"+id+"-config.json")
}

// rootfsPath returns the per-VM ephemeral root disk path. Firecracker has no
// QEMU-style snapshot=on copy-on-write, so each VM boots off a private clone of
// the base image instead of the shared store image. This keeps the base image
// pristine and lets several VMs run from the same image at once without both
// guests writing to the same backing file (silent filesystem corruption).
func (m *FirecrackerManager) rootfsPath(id string) string {
	return filepath.Join(bootDiskDir(m.diskDir), fcRootfsPrefix+id+fcRootfsSuffix)
}

// Firecracker VM config JSON types.

type fcVMConfig struct {
	BootSource        fcBootSource         `json:"boot-source"`
	Drives            []fcDrive            `json:"drives"`
	MachineConfig     fcMachineConfig      `json:"machine-config"`
	NetworkInterfaces []fcNetworkInterface `json:"network-interfaces,omitempty"`
	Vsock             *fcVsock             `json:"vsock,omitempty"`
	Metrics           *fcMetrics           `json:"metrics,omitempty"`
	Balloon           *fcBalloon           `json:"balloon,omitempty"`
}

// fcVsock is the Linux guest's virtio-vsock device. Firecracker listens on
// UDSPath for host-initiated connections ("CONNECT <port>\n").
type fcVsock struct {
	GuestCID uint32 `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

type fcMetrics struct {
	MetricsPath string `json:"metrics_path"`
}

type fcBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args,omitempty"`
}

// fcDrive is shared with the macOS VMM, whose schema rejects unknown fields:
// the optional fields must stay omitempty and are only set on Linux.
type fcDrive struct {
	DriveID      string         `json:"drive_id"`
	PathOnHost   string         `json:"path_on_host"`
	IsRootDevice bool           `json:"is_root_device"`
	IsReadOnly   bool           `json:"is_read_only"`
	CacheType    string         `json:"cache_type,omitempty"`
	IoEngine     string         `json:"io_engine,omitempty"`
	RateLimiter  *fcRateLimiter `json:"rate_limiter,omitempty"`
}

// fcRateLimiter is Firecracker's per-drive token bucket rate limiter.
type fcRateLimiter struct {
	Bandwidth *fcTokenBucket `json:"bandwidth,omitempty"`
	Ops       *fcTokenBucket `json:"ops,omitempty"`
}

// fcTokenBucket allows Size tokens (bytes or operations) per RefillTime ms.
type fcTokenBucket struct {
	Size       int64 `json:"size"`
	RefillTime int64 `json:"refill_time"`
}

type fcMachineConfig struct {
	VcpuCount  int    `json:"vcpu_count"`
	MemSizeMib int    `json:"mem_size_mib"`
	SMT        bool   `json:"smt"`
	HugePages  string `json:"huge_pages,omitempty"`
}

type fcNetworkInterface struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
	GuestMAC    string `json:"guest_mac,omitempty"`
}
