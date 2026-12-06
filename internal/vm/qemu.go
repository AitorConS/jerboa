//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/network"
)

// defaultCommandFunc starts VMMs with a minimal environment; on Linux it drops
// the daemon's ambient capabilities first (see childproc.ReexecArg).
var defaultCommandFunc CommandFunc = childproc.Command

const gracePeriod = 30 * time.Second

// CommandFunc builds an exec.Cmd. Defaults to exec.CommandContext; replaceable in tests.
type CommandFunc func(ctx context.Context, name string, args ...string) *exec.Cmd

// Option configures a QEMUManager.
type Option func(*QEMUManager)

// WithCommandFunc injects a custom command builder (for tests).
func WithCommandFunc(fn CommandFunc) Option {
	return func(m *QEMUManager) { m.mkCmd = fn }
}

// WithStore injects a custom Store implementation (e.g. FileStore for persistence).
func WithStore(s Store) Option {
	return func(m *QEMUManager) { m.store = s }
}

// WithTrustedImages lets VM starts skip re-hashing store disks that the image
// store has already verified.
func WithTrustedImages(fn TrustedImageFunc) Option {
	return func(m *QEMUManager) { m.trustedImage = fn }
}

// WithKernel selects the kernel QEMU loads directly: the ARM64 kernel on
// macOS, the x86 PVH kernel for compact images on Linux.
func WithKernel(path string) Option {
	return func(m *QEMUManager) { m.kernelPath = path }
}

// WithGuestDNS supplies network-scoped responses for native guest DNS.
func WithGuestDNS(fn func([]byte, string) ([]byte, error)) Option {
	return func(m *QEMUManager) { m.guestDNS = fn }
}

// WithMetrics injects a sink for VM lifecycle counters.
func WithMetrics(s MetricsSink) Option {
	return func(m *QEMUManager) { m.metrics = s }
}

// WithDiskDir sets the directory for per-VM private boot disks. It should be
// on the same filesystem as the image store so disks can be cloned instead of
// copied. Empty uses the system temp dir.
func WithDiskDir(dir string) Option {
	return func(m *QEMUManager) { m.diskDir = dir }
}

// WithGuestHostAccess lets guests on macOS open connections to the host's
// loopback through their gateway and to private and link-local addresses.
// Off by default.
func WithGuestHostAccess(allow bool) Option {
	return func(m *QEMUManager) { m.guestHostAccess = allow }
}

// QEMUManager implements Manager by spawning qemu-system-x86_64 processes.
type QEMUManager struct {
	nativeNetworkHost
	trustedImage TrustedImageFunc
	store        Store
	qemuBin      string
	kernelPath   string
	// jerboaKernel boots images built for the Rust kernel; empty: none.
	jerboaKernel string
	mkCmd        CommandFunc
	hchecker     *HealthChecker
	metrics      MetricsSink
	diskDir      string
	// guestHostAccess disables the default egress policy of native guest
	// networks (macOS); see WithGuestHostAccess.
	guestHostAccess bool
	// applyLimits places the hypervisor process into a per-VM cgroup with the
	// requested CPU/memory limits, returning an error the caller turns into a
	// failed Start. Defaults to defaultApplyLimits; tests override it.
	applyLimits func(v *VM, pid int) error
}

// NewQEMUManager returns a QEMUManager using qemuBin as the QEMU executable.
func NewQEMUManager(qemuBin string, opts ...Option) *QEMUManager {
	m := &QEMUManager{
		store:       NewMemoryStore(),
		qemuBin:     qemuBin,
		mkCmd:       defaultCommandFunc,
		hchecker:    NewHealthChecker(),
		applyLimits: defaultApplyLimits,
	}
	for _, o := range opts {
		o(m)
	}
	m.initGuestEgress()
	return m
}

// Store returns the underlying Store for lifecycle operations like Restore.
func (m *QEMUManager) Store() Store { return m.store }

// Create registers a new VM with the given config.
func (m *QEMUManager) Create(_ context.Context, cfg Config) (*VM, error) {
	if err := validateVMConfig(cfg); err != nil {
		return nil, fmt.Errorf("qemu manager create: %w", err)
	}
	v, err := m.store.Create(cfg)
	if err != nil {
		return nil, fmt.Errorf("qemu manager create: %w", err)
	}
	return v, nil
}

// Start launches the QEMU process for the VM identified by id.
// The ctx parameter controls the command lifecycle; canceling ctx will kill
// the QEMU process via exec.CommandContext.
func (m *QEMUManager) Start(ctx context.Context, id string) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("qemu start %s: %w", id, err)
	}
	// Until the transition below is won, another Start of the same VM may be
	// past it and filling in the config (tap name, native socket), so the
	// checks read a copy taken under the lock those writes hold.
	v.mu.RLock()
	cfg := v.Cfg
	v.mu.RUnlock()
	jerboa := cfg.ImageKernel == imageKernelJerboa
	bootKernel := m.kernelPath
	if jerboa {
		if err := m.validateJerboaKernel(); err != nil {
			return fmt.Errorf("qemu start %s: %w", id, err)
		}
		bootKernel = m.jerboaKernel
	}
	if err := validateHostConfig(cfg, bootKernel); err != nil {
		return fmt.Errorf("qemu start %s: %w", id, err)
	}
	if err := validatePortNetwork(cfg); err != nil {
		return fmt.Errorf("qemu start %s: %w", id, err)
	}
	// The QMP socket (and, on macOS, the network socket) live in the private
	// runtime dir; without one the VM is not started.
	if _, err := vmRuntimeDir(); err != nil {
		return fmt.Errorf("qemu start %s: %w", id, err)
	}
	if err := v.transition(StateStarting); err != nil {
		return fmt.Errorf("qemu start %s: %w", id, err)
	}

	// QMP travels over a per-VM Unix domain socket (instead of OS signals) for
	// graceful shutdown and exec signal delivery. A Unix socket is bound
	// directly by QEMU, eliminating the TCP ephemeral-port race where another
	// process could grab the port between probing it and QEMU binding.
	qmpAddr := "unix:" + qmpSocketPath(v.ID)
	removeQMPSocket(qmpAddr) // clear any stale socket from a previous run

	// Give this VM its own uniquely named TAP device. Several VMs can share a
	// network (and its bridge), but a TAP can be enslaved to only one VM, so the
	// device name must be per-VM rather than per-network.
	if v.Cfg.NetworkName != "" && v.Cfg.TapName == "" {
		v.mu.Lock()
		v.Cfg.TapName = tapDeviceName(v.ID)
		v.mu.Unlock()
	}

	cleanup, err := m.prepareHostVM(v)
	if err != nil {
		_ = v.transition(StateStopped)
		return fmt.Errorf("qemu native setup: %w", err)
	}
	launched := false
	defer func() {
		if !launched && cleanup != nil {
			cleanup()
		}
	}()
	bootCfg := v.Cfg
	if bootCfg.ImageDigest != "" {
		bootPath := m.bootDiskPath(v.ID)
		if err := prepareBootDisk(bootPath, bootCfg.ImagePath, bootCfg.ImageDigest, bootCfg.MinDiskSize, m.trustedImage); err != nil {
			_ = v.transition(StateStopped)
			return fmt.Errorf("qemu boot image: %w", err)
		}
		go func(done <-chan struct{}) { <-done; _ = os.Remove(bootPath) }(v.Done())
		bootCfg.ImagePath = bootPath
		bootCfg.privateBootDisk = true
	}
	// The guest environment can hold secrets (-e TOKEN=...). On QEMU's command
	// line any local user could read them with ps, so they reach QEMU through
	// a 0600 file in the private runtime dir instead, removed when the VM exits.
	// The Rust kernel takes it on the control channel instead.
	if len(bootCfg.Env) > 0 && !jerboa {
		envPath := guestEnvFilePath(v.ID)
		if err := writeGuestEnvFile(envPath, bootCfg.Env); err != nil {
			_ = v.transition(StateStopped)
			return fmt.Errorf("qemu start %s: %w", id, err)
		}
		defer func() {
			if !launched {
				removeGuestEnvFile(v.ID)
			}
		}()
		bootCfg.envFile = envPath
	}
	var cmd *exec.Cmd
	var control *controlHost
	if jerboa {
		ctlCfg, err := jerboaControlConfig(bootCfg)
		if err != nil {
			_ = v.transition(StateStopped)
			return fmt.Errorf("qemu start %s: %w", id, err)
		}
		ctlPath := controlSocketPath(v.ID)
		_ = os.Remove(ctlPath)
		cmd, err = m.buildJerboaCmd(ctx, bootCfg, qmpAddr, ctlPath)
		if err == nil {
			control, err = listenControl(ctlPath, v.ID, ctlCfg, &v.logBuf)
		}
		if err != nil {
			_ = v.transition(StateStopped)
			return fmt.Errorf("qemu start %s: %w", id, err)
		}
		defer func() {
			if !launched {
				control.Close()
				_ = os.Remove(ctlPath)
			}
		}()
	} else {
		cmd = m.buildCmd(ctx, bootCfg, qmpAddr)
	}

	// Wire the tap into the bridge before launching QEMU. QEMU runs with
	// script=no,downscript=no, so it will not create or bridge the tap itself;
	// the device must already exist, be enslaved to the bridge, and be up by
	// the time the guest brings its interface online. Doing this after
	// cmd.Start() raced QEMU's own tap creation and left the tap down and
	// unbridged, so the guest's static IP was never reachable.
	if v.Cfg.NetworkName != "" && runtime.GOOS == "linux" {
		if err := setupTAPNetwork(v.Cfg); err != nil {
			slog.Warn("qemu start: tap network setup failed", "vm_id", id, "err", err)
		}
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
	// Keep QEMU's own stderr in a dedicated buffer so the monitor can tell a
	// clean guest exit(0) from QEMU's own exit(1) — both surface as process
	// status 1 because isa-debug-exit calls exit((code<<1)|1) directly, with no
	// QMP SHUTDOWN event, so only QEMU's error diagnostic on stderr distinguishes
	// them. Still tee stderr into the shared log/attach stream so the diagnostics
	// stay visible to `jerboa logs` and `--attach` exactly as before.
	cmd.Stderr = io.MultiWriter(stdout, &v.qemuErrBuf)
	if err := cmd.Start(); err != nil {
		if tErr := v.transition(StateStopped); tErr != nil {
			return fmt.Errorf("qemu start %s: launch: %w; also failed to stop: %w", id, err, tErr)
		}
		return fmt.Errorf("qemu start %s: launch: %w", id, err)
	}
	launched = true
	now := time.Now()
	v.mu.Lock()
	v.proc = &osProcess{cmd.Process}
	v.pid = cmd.Process.Pid
	v.StartedAt = &now
	v.qmpAddr = qmpAddr
	v.control = control
	v.mu.Unlock()
	if newStatsCollector != nil {
		collector := newStatsCollector(cmd.Process.Pid, v)
		v.SetStatsProvider(collector.Collect)
	}

	// abort tears down a process whose post-launch setup failed, before the VM is
	// committed as a monitored "running" instance. It reuses the normal monitor
	// with the explicit-stop flag set so teardown (tap, cgroup) and
	// restart-suppression match a clean stop; the failure is returned to the
	// caller instead of being swallowed as a WARN. The monitor runs to
	// completion before Start returns, so the caller finds the VM stopped and
	// can remove it.
	abort := func() {
		v.SetExplicitStop()
		_ = cmd.Process.Kill()
		m.monitor(v, cmd)
	}

	// Resource limits are applied only when explicitly requested. If they cannot
	// be honored the run FAILS rather than launching a VM without the isolation
	// the user asked for (a silent over-commit that can starve the host).
	if v.Cfg.CPUShares > 0 || v.Cfg.MemoryMax > 0 {
		if err := m.applyLimits(v, cmd.Process.Pid); err != nil {
			abort()
			return fmt.Errorf("qemu start %s: %w", id, err)
		}
	}
	if err := v.transition(StateRunning); err != nil {
		// Tear the process down through the same monitor path as the other
		// post-launch failures: a bare Kill would leave cmd.Wait unrun (zombie)
		// and leak the QMP socket, the tap device, and the cgroup applied above.
		abort()
		return fmt.Errorf("qemu start %s: %w", id, err)
	}
	// A running VM the registry has no record of is an orphan after the next
	// daemon start: nothing would know its process, tap or disk. If the state
	// cannot be written (a full disk), the start fails and the process goes.
	if err := m.store.Save(v); err != nil {
		abort()
		return fmt.Errorf("qemu start %s: record running state: %w", id, err)
	}

	// A published port that never binds is a broken run, so a port-forwarder
	// start failure (host port already in use, permission denied, …) FAILS the
	// run instead of leaving a "running" VM whose published port silently does
	// not work.
	if len(v.Cfg.PortMaps) > 0 && runtime.GOOS != "darwin" {
		fwd, fwdErr := network.PublishPorts(v.Cfg.IPAddress, v.Cfg.bridge(), toNetworkPortForwards(v.Cfg.PortMaps))
		if fwdErr != nil {
			abort()
			return fmt.Errorf("qemu start %s: publish ports: %w", id, fwdErr)
		}
		v.mu.Lock()
		v.portFwd = fwd
		v.mu.Unlock()
	}

	go m.monitor(v, cmd)
	m.hchecker.Start(ctx, v)
	// Watch the boot log for a volume that fails to mount, so the silent
	// data-loss case surfaces as a visible warning instead of vanishing writes.
	if len(v.Cfg.Volumes) > 0 {
		go watchVolumeMounts(ctx, v)
	}
	return nil
}

// Stop gracefully shuts down the VM: sends SIGTERM, waits up to gracePeriod,
// then kills if still running.
func (m *QEMUManager) Stop(ctx context.Context, id string) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("qemu stop %s: %w", id, err)
	}
	// Stopping an already-stopped VM is a no-op (idempotent), like `docker stop`.
	if v.GetState() == StateStopped {
		return nil
	}
	if err := v.transition(StateStopping); err != nil {
		return fmt.Errorf("qemu stop %s: %w", id, err)
	}
	_ = m.store.Save(v)
	m.hchecker.Stop(v.ID)
	v.SetExplicitStop()
	v.mu.RLock()
	proc := v.proc
	qmpAddr := v.qmpAddr
	control := v.control
	v.mu.RUnlock()
	if proc == nil {
		return nil
	}

	// Try graceful guest shutdown via QMP (cross-platform: TCP-based).
	// Falls back to OS SIGTERM → kill for backwards compat with old VMs / test fakes.
	// The Rust kernel is asked on its control channel: it signals the
	// program, waits for it and settles the disks before it powers off.
	qmpOK := control != nil && control.Shutdown(jerboaStopGrace, uint8(syscall.SIGTERM))
	if !qmpOK && qmpAddr != "" {
		if err := qmpDo(qmpAddr, "system_powerdown"); err == nil {
			qmpOK = true
		} else {
			slog.Debug("qemu stop: qmp powerdown failed, using OS signal", "vm_id", id, "err", err)
		}
	}
	if !qmpOK {
		if err := proc.signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			// SIGTERM not supported on this platform (e.g. Windows); fall back to kill.
			slog.Debug("qemu stop: sigterm unsupported, falling back to kill", "vm_id", id, "err", err)
			if killErr := proc.kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				return fmt.Errorf("qemu stop %s: kill after failed sigterm: %w", id, killErr)
			}
			return nil
		}
	}
	select {
	case <-v.Done():
		return nil
	case <-time.After(gracePeriod):
	case <-ctx.Done():
	}
	if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("qemu stop %s: kill after grace: %w", id, err)
	}
	return nil
}

// Kill immediately sends SIGKILL to the VM process.
func (m *QEMUManager) Kill(_ context.Context, id string) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("qemu kill %s: %w", id, err)
	}
	// Killing an already-stopped VM is a no-op (idempotent).
	if v.GetState() == StateStopped {
		return nil
	}
	if err := v.transition(StateStopping); err != nil {
		return fmt.Errorf("qemu kill %s: %w", id, err)
	}
	_ = m.store.Save(v)
	m.hchecker.Stop(v.ID)
	v.SetExplicitStop()
	v.mu.RLock()
	proc := v.proc
	v.mu.RUnlock()
	if proc != nil {
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("qemu kill %s: %w", id, err)
		}
	}
	return nil
}

// Signal sends sig to the VM. SIGKILL terminates the QEMU host process immediately
// (cross-platform). All other signals request graceful guest shutdown via QEMU QMP
// (system_powerdown sends an ACPI power-button event); if QMP is unavailable the
// call falls back to an OS-level signal (Linux/macOS only).
func (m *QEMUManager) Signal(_ context.Context, id string, sig os.Signal) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("qemu signal %s: %w", id, err)
	}
	v.mu.RLock()
	proc := v.proc
	qmpAddr := v.qmpAddr
	control := v.control
	v.mu.RUnlock()
	if proc == nil {
		return fmt.Errorf("qemu signal %s: no process", id)
	}
	// The Rust kernel raises the signal on the program itself.
	if n, ok := sig.(syscall.Signal); ok && control != nil && sig != syscall.SIGKILL && n > 0 && n < 65 {
		if control.Signal(uint8(n)) {
			return nil
		}
	}
	// SIGKILL: immediately terminate the QEMU host process.
	// os.Process.Kill() is cross-platform (TerminateProcess on Windows).
	if sig == syscall.SIGKILL {
		if err := proc.kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("qemu signal %s: %w", id, err)
		}
		return nil
	}
	// For all other signals, try QMP system_powerdown (cross-platform).
	if qmpAddr != "" {
		if err := qmpDo(qmpAddr, "system_powerdown"); err == nil {
			return nil
		}
		slog.Debug("qemu signal: qmp failed, falling back to OS signal", "vm_id", id)
	}
	// Fallback: OS-level signal (Linux/macOS). Fails on Windows for non-Kill signals.
	if err := proc.signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("qemu signal %s: %w", id, err)
	}
	return nil
}

// Remove deletes a stopped VM from the registry.
func (m *QEMUManager) Remove(_ context.Context, id string) error {
	v, err := m.store.Resolve(id)
	if err != nil {
		return fmt.Errorf("qemu remove %s: %w", id, err)
	}
	return m.removeResolved(id, v)
}

// RemoveVM deletes v only while it is still the registration under v.ID.
func (m *QEMUManager) RemoveVM(_ context.Context, v *VM) error {
	if cur, err := m.store.Get(v.ID); err != nil || cur != v {
		return fmt.Errorf("qemu remove %s: %w", v.ID, ErrVMReplaced)
	}
	return m.removeResolved(v.ID, v)
}

func (m *QEMUManager) removeResolved(id string, v *VM) error {
	if st := v.GetState(); st != StateStopped && st != StateCreated {
		return fmt.Errorf("qemu remove %s: vm is %s, must be stopped first", id, st)
	}
	m.hchecker.Stop(v.ID)
	if err := m.store.Remove(v.ID); err != nil {
		return fmt.Errorf("qemu remove %s: %w", id, err)
	}
	return nil
}

// Get returns the VM with the given id, name, or ID prefix.
func (m *QEMUManager) Get(id string) (*VM, error) {
	v, err := m.store.Resolve(id)
	if err != nil {
		return nil, fmt.Errorf("qemu get %s: %w", id, err)
	}
	return v, nil
}

// List returns all registered VMs.
func (m *QEMUManager) List() []*VM {
	return m.store.List()
}

// bootDiskPath returns the private boot disk path for VM id.
func (m *QEMUManager) bootDiskPath(id string) string {
	return filepath.Join(bootDiskDir(m.diskDir), qemuBootDiskPrefix+id+qemuBootDiskSuffix)
}

// bootDiskSnapshotOpt returns the QEMU -drive suffix for the boot disk.
//
// The root filesystem is ephemeral scratch space: guest writes must never reach
// the shared store image, several VMs may boot the same image, and runtime
// state such as a database's postmaster.pid must not persist into the next
// boot. A private boot disk (cloned per start and deleted on exit) already
// guarantees all of that, so it is opened directly. Only a shared image, used
// when no digest is recorded, needs snapshot=on, which keeps guest writes in a
// temporary overlay that QEMU discards on exit. Attached volumes are separate
// -drive entries without snapshot, so their data persists either way.
func bootDiskSnapshotOpt(cfg Config) string {
	if cfg.privateBootDisk {
		return ""
	}
	return ",snapshot=on"
}

func (m *QEMUManager) buildCmd(ctx context.Context, cfg Config, qmpAddr string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		return m.buildNativeCmd(ctx, cfg, qmpAddr)
	}
	driveArg := "file=" + qemuOptValue(cfg.ImagePath) + ",format=raw,if=virtio" + bootDiskSnapshotOpt(cfg) + qemuDriveIOOpts(cfg)
	if cfg.DiskIOPS > 0 {
		driveArg += fmt.Sprintf(",throttling.iops-total=%d", cfg.DiskIOPS)
	}
	if cfg.DiskBPS > 0 {
		driveArg += fmt.Sprintf(",throttling.bps-total=%d", cfg.DiskBPS)
	}
	args := []string{
		"-m", cfg.Memory,
		"-drive", driveArg,
		"-nographic",
		"-no-reboot",
		// isa-debug-exit surfaces the GUEST's exit code to the host. Nanos writes
		// the process exit status to port 0x501 (QEMU_HALT) on shutdown; with this
		// device QEMU then terminates with process status (guestCode<<1)|1, so the
		// monitor can tell a clean guest exit from a crash. Without it a guest
		// exit(N) just powers the VM off and QEMU exits 0, hiding the crash and
		// making --restart on-failure never fire. See guestExitCode.
		"-device", "isa-debug-exit,iobase=0x501,iosize=1",
	}
	// A compact image has no boot code: load the kernel directly. The x86
	// Nanos kernel is a PVH ELF, which QEMU boots without the BIOS.
	if cfg.ImageLayout == imageLayoutCompact && m.kernelPath != "" {
		args = append(args, "-kernel", m.kernelPath)
	}
	args = append(args, kvmAccelArgs()...)
	args = append(args, qemuSandboxArgs(m.qemuBin)...)
	if cfg.CPUs > 0 {
		args = append(args, "-smp", fmt.Sprintf("%d", cfg.CPUs))
	}

	args = append(args, buildNetArgs(cfg)...)
	args = append(args, buildEnvArgs(cfg.envFile)...)
	args = append(args, buildNetworkCfgArgs(cfg)...)
	args = append(args, buildVolumeArgs(cfg)...)
	args = append(args, buildMountArgs(cfg.Volumes)...)
	args = append(args, qemuBalloonArgs(m.qemuBin)...)
	if qmpAddr != "" {
		// qmpAddr already carries its scheme ("unix:<path>" or "tcp:host:port").
		args = append(args, "-qmp", qmpAddr+",server,nowait")
	}

	cmd := m.mkCmd(ctx, m.qemuBin, args...)
	return cmd
}

var (
	kvmProbeOnce sync.Once
	kvmProbeArgs []string
)

// kvmAccelArgs returns the QEMU acceleration arguments, probed once per
// process. Opening /dev/kvm is the authoritative check — the node can exist
// while being inaccessible to the daemon. With KVM the guest runs with
// hardware virtualization and the host CPU model; without it QEMU silently
// falls back to TCG software emulation, which is an order of magnitude slower
// for guest CPU work.
// qemuSandboxArgs enables QEMU's seccomp sandbox on Linux when the binary
// supports it: the VMM then cannot spawn processes, gain privileges or use
// obsolete system calls. JERBOA_QEMU_SANDBOX=off disables it.
func qemuSandboxArgs(qemuBin string) []string {
	if runtime.GOOS != "linux" || os.Getenv("JERBOA_QEMU_SANDBOX") == "off" {
		return nil
	}
	sandboxProbe.Do(func() {
		probe := exec.Command(qemuBin, "-help") //nolint:gosec,noctx // configured QEMU binary, short probe
		probe.Env = childproc.Minimal()
		out, err := probe.Output()
		if err != nil || !strings.Contains(string(out), "-sandbox") {
			slog.Warn("QEMU has no seccomp sandbox support; VMs run without it", "qemu", qemuBin)
			return
		}
		sandboxArgs = []string{"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny"}
	})
	return sandboxArgs
}

var (
	sandboxProbe sync.Once
	sandboxArgs  []string
)

func kvmAccelArgs() []string {
	kvmProbeOnce.Do(func() {
		f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			slog.Warn("KVM unavailable; falling back to TCG emulation", "err", err)
			return
		}
		_ = f.Close()
		kvmProbeArgs = []string{"-enable-kvm", "-cpu", "host"}
	})
	return kvmProbeArgs
}

// validatePortNetwork rejects port maps without a TAP network and guest IP.
// Port publishing requires a guest IP on a TAP interface (handled by the
// userspace forwarder); there is no SLIRP fallback, so PortMaps without a
// NetworkName cannot work, and without an IPAddress the forwarder has no
// dial target. Failing here surfaces the misconfiguration at Start instead
// of booting a VM whose published ports silently never listen.
func validatePortNetwork(cfg Config) error {
	if runtime.GOOS == "darwin" {
		return nil
	}
	if len(cfg.PortMaps) == 0 {
		return nil
	}
	if cfg.NetworkName == "" {
		return fmt.Errorf("--port requires --network <name>: SLIRP user-mode networking is no longer supported")
	}
	if cfg.IPAddress == "" {
		return fmt.Errorf("port publishing requires a guest IP: pass one explicitly or let the daemon allocate it from network %q", cfg.NetworkName)
	}
	return nil
}

// buildNetArgs returns the QEMU network arguments for cfg.
// Networking is TAP only (explicit NetworkName); otherwise the VM has no
// network. Port publishing is handled by a userspace forwarder, not SLIRP, so
// QEMU and Firecracker share one networking model. PortMaps require a TAP
// network and are rejected earlier (Start) when NetworkName is empty.
func buildNetArgs(cfg Config) []string {
	if cfg.NetworkName != "" {
		dev := "virtio-net-pci,netdev=net0"
		// Give each VM a stable, unique MAC derived from its IP. QEMU's default
		// is a fixed MAC, which collides when several VMs share a bridge.
		if cfg.IPAddress != "" {
			dev += ",mac=" + guestMACFromIP(cfg.IPAddress)
		}
		return []string{
			// script=no/downscript=no: the daemon wires the tap into the bridge
			// itself, so QEMU must not run /etc/qemu-ifup (which fails with
			// "no bridge found"). Matches ops' TAP setup.
			"-netdev", "tap,id=net0,ifname=" + cfg.tapDevice() + ",script=no,downscript=no",
			"-device", dev,
		}
	}
	return []string{"-net", "none"}
}

// qemuOptValue escapes a value for a QEMU option list, where a comma
// separates options and ",," stands for a literal comma.
func qemuOptValue(v string) string {
	return strings.ReplaceAll(v, ",", ",,")
}

// buildVolumeArgs appends extra virtio-blk drives for each volume mount.
// Each volume gets its own drive index (starting at 1; index 0 is the boot disk).
func buildVolumeArgs(cfg Config) []string {
	var args []string
	for i, vol := range cfg.Volumes {
		drive := fmt.Sprintf("file=%s,format=raw,if=virtio,index=%d", qemuOptValue(vol.DiskPath), i+1)
		if vol.ReadOnly {
			drive += ",readonly=on"
		}
		drive += qemuVolumeCacheOpts(cfg) + qemuDriveIOOpts(cfg)
		args = append(args, "-drive", drive)
	}
	return args
}

// buildMountArgs encodes volume mount points as a QEMU fw_cfg entry. The guest
// kernel reads "opt/uni/mounts" (mounts_inject_from_fw_cfg) and mounts each
// volume — matched by its TFS label — at the requested guest path. Format: one
// "LABEL:/path" entry per line. Volumes without a label or guest path are
// attached as bare block devices only and skipped here.
func buildMountArgs(vols []VolumeMount) []string {
	var entries []string
	for _, vol := range vols {
		if vol.Label == "" || vol.GuestPath == "" {
			continue
		}
		entries = append(entries, vol.Label+":"+vol.GuestPath)
	}
	if len(entries) == 0 {
		return nil
	}
	encoded := strings.Join(entries, "\n")
	return []string{"-fw_cfg", "name=opt/uni/mounts,string=" + escapeFwCfgValue(encoded)}
}

// buildEnvArgs passes the guest environment to QEMU as the fw_cfg file
// "opt/uni/env", read by the guest kernel (env_inject_from_fw_cfg). envFile is
// written by writeGuestEnvFile; the values themselves never appear on the
// command line, where any local user could read them. No file, no argument.
func buildEnvArgs(envFile string) []string {
	if envFile == "" {
		return nil
	}
	return []string{"-fw_cfg", "name=opt/uni/env,file=" + escapeFwCfgValue(envFile)}
}

// guestEnvFilePath is where a QEMU VM's guest environment is kept while it
// runs: in the private (0700) runtime dir, next to its QMP socket.
func guestEnvFilePath(id string) string {
	return filepath.Join(qmpRuntimeDir(), "env-"+id)
}

// writeGuestEnvFile writes env as "KEY=VALUE" lines joined by '\n', the bytes
// QEMU used to get from "string=" (QEMU adds no terminator to either), with
// mode 0600. A file left by an earlier run is replaced, never followed.
func writeGuestEnvFile(path string, env []string) error {
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // path is in the daemon's private runtime dir
	if err != nil {
		return fmt.Errorf("write guest environment: %w", err)
	}
	_, werr := f.WriteString(strings.Join(env, "\n"))
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write guest environment %s: %w", path, errors.Join(werr, cerr))
	}
	return nil
}

// removeGuestEnvFile deletes a VM's guest environment file, if any. QEMU reads
// it once at startup, so it goes when the VM's process does.
func removeGuestEnvFile(id string) {
	_ = os.Remove(guestEnvFilePath(id))
}

// escapeFwCfgValue escapes a value for use inside a QEMU -fw_cfg "string=" field.
// QEMU's option parser treats commas as separators, so a literal comma must be
// doubled; QEMU collapses ",," back to "," before exposing the value to the
// guest. Without this, a value like "10.0.0.2/24,10.0.0.1" is split and the part
// after the comma is rejected as an invalid option.
func escapeFwCfgValue(s string) string {
	return strings.ReplaceAll(s, ",", ",,")
}

// buildNetworkCfgArgs encodes static network configuration as a QEMU fw_cfg entry.
// The guest kernel reads it from the "opt/uni/network" key.
// Format: "IP/CIDR,GATEWAY" (e.g. "10.0.0.2/24,10.0.0.1").
// Only populated when IPAddress is set (TAP networking with static IP).
func buildNetworkCfgArgs(cfg Config) []string {
	if cfg.IPAddress == "" || cfg.GatewayIP == "" {
		return nil
	}
	netMask := cfg.SubnetMask
	if netMask == "" {
		netMask = "24"
	}
	netCfg := cfg.IPAddress + "/" + netMask + "," + cfg.GatewayIP
	return []string{"-fw_cfg", "name=opt/uni/network,string=" + escapeFwCfgValue(netCfg)}
}

func (m *QEMUManager) monitor(v *VM, cmd *exec.Cmd) {
	defer recoverGoroutine("qemu monitor", v.ID)
	exitErr := cmd.Wait()
	now := time.Now()
	v.mu.Lock()
	v.StoppedAt = &now
	explicitStop := v.explicitStop
	var terminalErr error
	control := v.control
	v.control = nil
	if control != nil {
		control.Close()
		_ = os.Remove(controlSocketPath(v.ID))
	}
	ctlCode, ctlKnown := controlExitCode(control)
	if code, ok := ctlCode, ctlKnown; ok && !explicitStop {
		// The Rust kernel says the program's status on its channel, where
		// QEMU's own status does not carry it (ARM64 powers off with 0).
		if code != 0 {
			terminalErr = fmt.Errorf("guest exited with code %d", code)
		}
	} else if !explicitStop && isFailureExit(exitErr, string(v.qemuErrBuf.Bytes())) {
		if code, ok := guestExitCode(exitErr); ok && code != 0 {
			terminalErr = fmt.Errorf("guest exited with code %d", code)
		} else {
			terminalErr = fmt.Errorf("QEMU exited: %w", exitErr)
		}
	}
	if v.logPipeWriter != nil {
		_ = v.logPipeWriter.CloseWithError(terminalErr)
	}
	qmpAddr := v.qmpAddr
	cleanup := v.hostCleanup
	v.hostCleanup = nil
	fwd := v.portFwd
	v.portFwd = nil
	v.mu.Unlock()
	removeQMPSocket(qmpAddr)
	removeGuestEnvFile(v.ID)
	if cleanup != nil {
		cleanup()
	}
	if fwd != nil {
		fwd.Close()
	}
	v.mu.RLock()
	cg := v.cgroupMgr
	v.mu.RUnlock()
	if cg != nil {
		if err := cg.Remove(); err != nil {
			slog.Warn("qemu monitor: cgroup remove failed", "vm_id", v.ID, "err", err)
		}
	}
	if v.Cfg.NetworkName != "" && runtime.GOOS == "linux" {
		// Mirror setupTAPNetwork's creation: detach and delete the persistent
		// tap. The bridge is intentionally left in place — it may be shared by
		// other VMs and (for `jerboa network`-managed bridges) is owned by the
		// network's lifecycle, not the VM's.
		teardownTAPNetwork(v.Cfg, v.ID, "qemu monitor")
	}
	if err := v.transition(StateStopped); err != nil {
		slog.Debug("monitor: transition to stopped", "vm_id", v.ID, "err", err)
	}
	if err := m.store.Save(v); err != nil {
		// Not fatal: the next daemon start finds the process gone and marks
		// the VM stopped. Until then the registry on disk says it runs.
		slog.Warn("monitor: record stopped state", "vm_id", v.ID, "err", err)
	}
	m.hchecker.Stop(v.ID)

	if explicitStop {
		slog.Info("monitor: vm stopped explicitly, not restarting", "vm_id", v.ID)
		return
	}
	if v.Cfg.Restart.Policy == RestartNever || v.Cfg.Restart.Policy == "" {
		return
	}
	shouldRestart := false
	switch v.Cfg.Restart.Policy {
	case RestartAlways:
		shouldRestart = true
	case RestartOnFailure:
		// qemuErrBuf holds QEMU's own stderr, used to disambiguate a guest
		// exit(0) from QEMU's own exit(1) (both surface as process status 1).
		switch {
		case ctlKnown:
			shouldRestart = ctlCode != 0
		case runtime.GOOS == "darwin" && !v.Cfg.EmulateX86:
			shouldRestart = exitErr != nil
		default:
			shouldRestart = isFailureExit(exitErr, string(v.qemuErrBuf.Bytes()))
		}
	}
	if !shouldRestart {
		slog.Info("monitor: vm exited normally, not restarting", "vm_id", v.ID, "policy", v.Cfg.Restart.Policy)
		return
	}
	maxRetries := v.Cfg.Restart.MaxRetries
	if maxRetries > 0 {
		v.mu.Lock()
		restartCount := v.RestartCount
		v.mu.Unlock()
		if restartCount >= maxRetries {
			slog.Info("monitor: max retries reached, not restarting", "vm_id", v.ID, "retries", restartCount, "max", maxRetries)
			return
		}
	}
	go m.restartVM(v)
}

// maxRestartBackoff caps the delay between restart attempts.
const maxRestartBackoff = 30 * time.Second

// restartBackoff returns the delay before restart attempt restartCount+1:
// 2^restartCount seconds, capped at maxRestartBackoff. The exponent is clamped
// before shifting, since the restart count is unbounded (MaxRetries 0) and an
// unclamped shift overflows int64 nanoseconds from 34 on, wrapping to a
// negative or zero delay that would restart a crash-looping guest at once.
func restartBackoff(restartCount int) time.Duration {
	if restartCount < 0 {
		restartCount = 0
	}
	// 2^5 s already exceeds the cap; never shift further than that.
	if restartCount >= 5 {
		return maxRestartBackoff
	}
	return time.Duration(1<<uint(restartCount)) * time.Second
}

// restartVM creates a replacement VM with the same config, removes the old
// one, and starts the replacement. Uses exponential backoff capped at 30s.
func (m *QEMUManager) restartVM(old *VM) {
	old.mu.Lock()
	restartCount := old.RestartCount
	old.mu.Unlock()

	backoff := restartBackoff(restartCount)
	slog.Info("monitor: restarting vm", "vm_id", old.ID, "attempt", restartCount+1, "backoff", backoff)
	time.Sleep(backoff)

	// The user may have removed the crashed VM during the backoff; a removed
	// VM must not come back as a replacement.
	if cur, err := m.store.Get(old.ID); err != nil || cur != old {
		slog.Info("monitor: restart skipped; vm was removed", "vm_id", old.ID)
		return
	}

	if m.metrics != nil {
		m.metrics.RecordRestart()
	}

	ctx := context.Background()
	cfg := old.Cfg
	newVM, err := m.store.Create(cfg)
	if err != nil {
		slog.Error("monitor: failed to create replacement vm", "vm_id", old.ID, "err", err)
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
		slog.Error("monitor: failed to start replacement vm", "vm_id", newVM.ID, "err", err)
		if m.metrics != nil {
			m.metrics.RecordError()
		}
		return
	}
	slog.Info("monitor: replacement vm started", "old_id", old.ID, "new_id", newVM.ID)
	if err := m.store.Remove(old.ID); err != nil {
		slog.Warn("monitor: failed to remove old vm from store", "vm_id", old.ID, "err", err)
	}
}
func toNetworkPortForwards(pms []PortMap) []network.PortForward {
	out := make([]network.PortForward, len(pms))
	for i, pm := range pms {
		out[i] = network.PortForward{
			HostPort:  pm.HostPort,
			GuestPort: pm.GuestPort,
			Protocol:  string(pm.Protocol),
			BindAddr:  pm.BindAddr,
		}
	}
	return out
}

// osProcess wraps *os.Process to implement the package-private process interface.
type osProcess struct{ p *os.Process }

func (o *osProcess) kill() error {
	if err := o.p.Kill(); err != nil {
		return fmt.Errorf("kill process %d: %w", o.p.Pid, err)
	}
	return nil
}

func (o *osProcess) signal(sig os.Signal) error {
	if err := o.p.Signal(sig); err != nil {
		return fmt.Errorf("signal process %d (%v): %w", o.p.Pid, sig, err)
	}
	return nil
}
