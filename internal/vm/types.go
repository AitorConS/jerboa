//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AitorConS/jerboa/internal/network"
)

// ErrInvalidTransition is returned by (*VM).transition when the requested state
// edge is not allowed. It is a sentinel so callers and tests can classify an
// illegal transition with errors.Is instead of matching on message text.
var ErrInvalidTransition = errors.New("invalid transition")

// State represents a VM lifecycle state.
type State string

const (
	// StateCreated is the initial state after registration.
	StateCreated State = "created"
	// StateStarting means the QEMU process is being launched.
	StateStarting State = "starting"
	// StateRunning means the QEMU process is alive.
	StateRunning State = "running"
	// StateStopping means a kill signal has been sent.
	StateStopping State = "stopping"
	// StateStopped means the QEMU process has exited.
	StateStopped State = "stopped"
	// StateRestoring means a stopped VM is being restored in place from a
	// snapshot. It is persisted so daemon recovery can finish or roll back.
	StateRestoring State = "restoring"
)

// validTransitions defines the allowed state machine edges. Stopped→restoring
// is only taken by (*VM).beginRestore, which also renews the done channel.
var validTransitions = map[State][]State{
	StateCreated:   {StateStarting},
	StateStarting:  {StateRunning, StateStopped},
	StateRunning:   {StateStopping, StateStopped},
	StateStopping:  {StateStopped},
	StateStopped:   {StateRestoring},
	StateRestoring: {StateRunning, StateStopped},
}

// VolumeMount describes a volume attached to a VM.
type VolumeMount struct {
	// DiskPath is the absolute path to the raw disk image on the host.
	DiskPath string
	// GuestPath is the mount point inside the VM. The hypervisor passes
	// "Label:GuestPath" to the guest kernel (QEMU fw_cfg opt/uni/mounts or
	// Firecracker boot args) so the volume is mounted there.
	GuestPath string
	// ReadOnly marks the volume as read-only.
	ReadOnly bool
	// Label is the volume's TFS filesystem label, used by the guest kernel's
	// volume_match to bind this disk to GuestPath. Empty volumes are skipped
	// for mount injection (attached as a bare block device only).
	Label string
}

// HealthStatus represents the result of a health check probe.
type HealthStatus string

const (
	// HealthHealthy means the probe succeeded.
	HealthHealthy HealthStatus = "healthy"
	// HealthUnhealthy means the probe failed.
	HealthUnhealthy HealthStatus = "unhealthy"
	// HealthStarting means the VM is within the grace period and not yet probed.
	HealthStarting HealthStatus = "starting"
	// HealthUnknown means no health check is configured.
	HealthUnknown HealthStatus = "unknown"
)

// RestartPolicy determines when a VM is automatically restarted after exiting.
type RestartPolicy string

const (
	// RestartNever means the VM is never automatically restarted.
	RestartNever RestartPolicy = "never"
	// RestartOnFailure means the VM is restarted only if it exits with a non-zero
	// exit code (crash).
	RestartOnFailure RestartPolicy = "on-failure"
	// RestartAlways means the VM is always restarted regardless of exit status,
	// unless explicitly stopped.
	RestartAlways RestartPolicy = "always"
)

// RestartConfig controls automatic VM restart behavior.
type RestartConfig struct {
	// Policy is the restart policy: "never", "on-failure", or "always".
	Policy RestartPolicy
	// MaxRetries is the maximum number of restart attempts. 0 means unlimited.
	MaxRetries int
}

// HealthCheckConfig defines how to probe a VM for liveness.
type HealthCheckConfig struct {
	// Type is "tcp" or "http". For HTTP, a GET request is made to Path.
	Type string
	// Port is the guest port to probe.
	Port int
	// Path is the HTTP path (only used when Type is "http").
	Path string
	// Interval between probes. Defaults to 10s if zero.
	Interval time.Duration
	// Timeout per probe. Defaults to 3s if zero.
	Timeout time.Duration
	// Retries is the number of consecutive failures before marking unhealthy.
	// Defaults to 3 if zero.
	Retries int
}

// Config holds the parameters used to create a VM.
type Config struct {
	EmulateX86   bool   `json:"emulate_x86,omitempty"`
	nativeSocket string //nolint:unused // Used by the macOS backend.
	nativeMAC    string //nolint:unused // Used by the macOS backend.
	// nativeControl is the peer control socket for direct VM-to-VM links;
	// empty when the network does not offer them.
	nativeControl string //nolint:unused // Used by the macOS backend.
	// privateBootDisk marks ImagePath as a per-VM private disk (set only on the
	// launch copy of the config), so the hypervisor may open it read-write.
	privateBootDisk bool
	Architecture    string `json:"architecture,omitempty"`
	ImageDigest     string `json:"image_digest,omitempty"`
	// MinDiskSize is the size in bytes the private boot disk is extended to
	// when the image's disk is smaller (the image's disk_size).
	MinDiskSize int64 `json:"min_disk_size,omitempty"`
	// envFile is the 0600 file holding Env for the QEMU fw_cfg (set only on
	// the launch copy of the config); see writeGuestEnvFile.
	envFile string
	// ImageKernel is the kernel the image was built for: "" for the C
	// kernel, imageKernelJerboa for the Rust kernel, which boots only on a
	// VMM that speaks the control channel (Spark's v1 profile).
	ImageKernel string `json:"image_kernel,omitempty"`
	// ImageLayout is the layout of the image's disk ("" standard, "compact").
	// QEMU boots a compact image by loading the kernel itself (PVH on x86).
	ImageLayout string `json:"image_layout,omitempty"`
	// ImagePath is the raw disk image containing the kernel and application.
	ImagePath string
	// ImageRef is the image reference the VM was created from (e.g.
	// "flaskapp:latest"), preserved for display. Empty when the VM was started
	// from a raw ImagePath with no registered image.
	ImageRef string
	// Memory is the QEMU memory string (e.g. "256M").
	Memory string
	// CPUs is the number of virtual CPUs; 0 uses QEMU default.
	CPUs int
	// NetworkName is the logical network the VM joins; empty disables
	// networking. Networking is TAP only (SLIRP is not supported), so PortMaps
	// require a non-empty NetworkName. Several VMs can share one network (and
	// its bridge), so this is NOT used as the host TAP device name — see
	// TapName.
	NetworkAliases []string
	NetworkName    string
	// TapName is the host TAP interface name for this VM's network attachment.
	// A TAP device can be enslaved to only one VM at a time, so every VM on a
	// shared bridge needs its own uniquely named TAP. It is assigned per VM at
	// start (derived from the VM ID); when empty, callers fall back to
	// NetworkName for backward compatibility with configs/tests that predate
	// the split. See Config.tapDevice.
	TapName string
	// PortMaps is the list of host-to-guest port forwarding rules, published by
	// a userspace forwarder. Requires TAP networking (a non-empty NetworkName).
	PortMaps []PortMap
	// Env is a list of "KEY=VALUE" environment variable pairs injected at
	// boot time via QEMU fw_cfg. The kernel reads opt/uni/env to consume them.
	Env []string
	// Name is a human-readable identifier for the VM. If empty, the UUID is used.
	Name string
	// Volumes is the list of additional disk images to attach to the VM.
	Volumes []VolumeMount
	// Attach when true, creates a pipe for streaming serial console output.
	Attach bool
	// IPAddress is the static IP address to assign to the VM. Requires TAP
	// networking (NetworkName). If empty, no static IP is configured.
	IPAddress string
	// GatewayIP is the gateway IP for the VM's network. Derived from IPAddress
	// when using TAP networking. Used to assign an IP to the bridge interface.
	GatewayIP string
	// BridgeName is the Linux bridge interface name for the VM's network.
	// When set, the daemon creates/destroys this bridge on VM start/stop.
	BridgeName string
	// SubnetMask is the CIDR mask for the VM's network (e.g. "24").
	// Used to build the guest network configuration passed via fw_cfg.
	SubnetMask string
	// HealthCheck configures liveness probing for the VM. Nil disables probing.
	HealthCheck *HealthCheckConfig
	// Restart controls automatic restart behavior when the VM exits.
	Restart RestartConfig
	// CPUShares is the cgroup v2 CPU weight (1–10000). 0 means no limit.
	CPUShares uint64
	// MemoryMax is the cgroup v2 memory hard limit in bytes. 0 means no limit.
	MemoryMax int64
	// DiskIOPS is the maximum I/O operations per second for the boot disk. 0 means no limit.
	DiskIOPS uint64
	// DiskBPS is the maximum bytes per second for the boot disk. 0 means no limit.
	DiskBPS int64
	// DiskIOEngine selects the host block I/O engine for every drive:
	// DiskIOEngineSync or DiskIOEngineAsync (io_uring). Empty selects the host
	// default: async for Firecracker on Linux hosts where io_uring works.
	DiskIOEngine string `json:"disk_io_engine,omitempty"`
	// VolumeCache selects how volume drives treat guest flushes:
	// VolumeCacheWriteback (default when empty) or VolumeCacheUnsafe.
	VolumeCache string `json:"volume_cache,omitempty"`
	// Compose is the compose project and service the daemon started the VM
	// for; nil for every other VM. It is kept with the VM and copied to the
	// VM that `jerboa start` replaces it with, so the project finds its VMs
	// whatever their IDs.
	Compose *ComposeOwner `json:"compose,omitempty"`
}

// ComposeOwner names the compose project and service a VM belongs to.
type ComposeOwner struct {
	Project string `json:"project"`
	Service string `json:"service"`
}

// tapDevice returns the host TAP interface name for this VM's network
// attachment. Each VM needs its own TAP device even when several VMs share a
// bridge (a TAP can be enslaved to only one VM), so callers assign a per-VM
// unique TapName. It falls back to NetworkName for configs/tests that predate
// the TapName/NetworkName split, where the two were the same value.
// bridge is the Linux bridge the VM's TAP joins (BridgeName, or the shared
// default bridge).
func (c Config) bridge() string {
	if c.BridgeName != "" {
		return c.BridgeName
	}
	return "jerboa-br0"
}

func (c Config) tapDevice() string {
	if c.TapName != "" {
		return c.TapName
	}
	return c.NetworkName
}

// tapDeviceName derives a unique, ifname-safe TAP device name from a VM ID.
// Linux caps interface names at 15 bytes (IFNAMSIZ-1), so we use a short prefix
// plus the VM's already-short hex ID (12 chars). Non-alphanumeric characters
// are dropped so the result is always a valid interface name.
func tapDeviceName(id string) string {
	const prefix = "jt-"
	safe := make([]byte, 0, len(id))
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			safe = append(safe, ch)
		}
	}
	if maxLen := 15 - len(prefix); len(safe) > maxLen {
		safe = safe[:maxLen]
	}
	return prefix + string(safe)
}

// process abstracts an OS process for testability.
type process interface {
	kill() error
	signal(sig os.Signal) error
}

// defaultVMLogMaxBytes bounds the in-memory log capture per VM. A noisy guest
// that writes endlessly to stdout/stderr must not be able to exhaust daemon
// memory and trigger the OOM killer, so only the most recent bytes are kept.
const defaultVMLogMaxBytes int64 = 4 << 20 // 4 MiB

// vmLogMaxBytes is the active per-VM log capture limit. Override at daemon
// startup with SetVMLogMaxBytes before any VM is created.
var vmLogMaxBytes atomic.Int64

func init() { vmLogMaxBytes.Store(defaultVMLogMaxBytes) }

// SetVMLogMaxBytes sets the per-VM in-memory log capture limit in bytes.
// A non-positive value restores the 4 MiB default. Call once at daemon startup.
func SetVMLogMaxBytes(n int64) {
	if n <= 0 {
		n = defaultVMLogMaxBytes
	}
	vmLogMaxBytes.Store(n)
}

// safeBuffer is a concurrency-safe, write-only ring buffer used for VM log
// capture. It retains only the most recent max bytes written; older bytes are
// discarded so memory usage stays bounded regardless of guest output volume.
type safeBuffer struct {
	mu  sync.Mutex
	buf []byte // retained tail, never longer than max
	max int    // capacity in bytes; resolved lazily on first write
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		b.max = int(vmLogMaxBytes.Load())
		if b.max <= 0 {
			b.max = int(defaultVMLogMaxBytes)
		}
	}
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	// Cap the backing array at exactly max so it can never grow past the limit,
	// even transiently inside append.
	if cap(b.buf) < b.max {
		grown := make([]byte, len(b.buf), b.max)
		copy(grown, b.buf)
		b.buf = grown
	}
	// If this chunk alone exceeds capacity, keep only its tail.
	if n >= b.max {
		b.buf = b.buf[:b.max]
		copy(b.buf, p[n-b.max:])
		return n, nil
	}
	// Drop the oldest bytes first so the append never exceeds the capped array.
	if len(b.buf)+n > b.max {
		overflow := len(b.buf) + n - b.max
		b.buf = b.buf[:copy(b.buf, b.buf[overflow:])]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *safeBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]byte, len(b.buf))
	copy(cp, b.buf)
	return cp
}

// RuntimeStats holds runtime resource usage for a VM.
type RuntimeStats struct {
	ID         string
	State      string
	CPUPct     float64
	MemBytes   int64
	DiskBytes  int64
	NetRxBytes int64
	NetTxBytes int64
	Timestamp  time.Time
	Source     string
}

// Stats returns the current runtime stats for the VM.
// If no stats provider is available, it returns a minimal snapshot.
func (v *VM) Stats() RuntimeStats {
	v.mu.RLock()
	provider, state := v.statsProvider, v.State
	v.mu.RUnlock()
	if provider != nil {
		return provider()
	}
	return RuntimeStats{
		ID:        v.ID,
		State:     string(state),
		Timestamp: time.Now(),
		Source:    "fallback",
	}
}

// SetStatsProvider sets the function that returns live VM stats.
func (v *VM) SetStatsProvider(fn func() RuntimeStats) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.statsProvider = fn
}

// VM is a managed unikernel instance. All exported fields are read-only after
// Start; internal mutation is guarded by mu.
type VM struct {
	// ID uniquely identifies the VM.
	ID string
	// Cfg is the configuration the VM was created with.
	Cfg Config
	// State is the current lifecycle state.
	State State
	// CreatedAt is when the VM was registered.
	CreatedAt time.Time
	// StartedAt is when the QEMU process started (nil until then).
	StartedAt *time.Time
	// StoppedAt is when the QEMU process exited (nil until then).
	StoppedAt *time.Time
	// DaemonRecovered is true when this VM was recovered from a previous
	// daemon run. The original QEMU process is gone; the VM is in StateStopped.
	DaemonRecovered bool
	// HealthStatus is the latest probe result. "unknown" if no health check.
	HealthStatus HealthStatus
	// RestartCount is the number of times this VM has been restarted.
	RestartCount int

	mu            sync.RWMutex
	warnings      []string // non-fatal runtime warnings surfaced by inspect (e.g. a volume that failed to mount)
	proc          process
	pid           int // OS pid of the hypervisor process; persisted for crash recovery
	done          chan struct{}
	logBuf        safeBuffer
	logPipeReader io.Reader
	logPipeWriter *attachPipe
	explicitStop  bool
	attachSession *AttachSession
	statsProvider func() RuntimeStats
	hostCleanup   func()
	healthDial    func(context.Context, string, string) (net.Conn, error)
	healthAddress string
	networkStats  func() (int64, int64) //nolint:unused // Used by native macOS statistics.
	cgroupMgr     *CgroupManager
	portFwd       *network.Forwarder // userspace host→guest port publisher; nil when no PortMaps
	qmpAddr       string             // QMP socket address ("unix:<path>" or "tcp:host:port"); set at start, cleared when stopped
	// control is the Rust kernel's control channel on QEMU; nil otherwise.
	control *controlHost
	// qemuErrBuf captures QEMU's OWN stderr, kept separate from the guest serial
	// console (which lands on stdout/logBuf). The monitor reads it to tell a
	// clean guest exit(0) from QEMU's own exit(1): both surface as process status
	// 1 via isa-debug-exit, and only QEMU's error prints a diagnostic here. See
	// isFailureExit / qemuErrored.
	qemuErrBuf safeBuffer
}

// Done returns a channel that is closed when the VM reaches StateStopped.
func (v *VM) Done() <-chan struct{} {
	return v.done
}

// AttachSession captures one VM incarnation's reader and completion signal.
// A snapshot restore may renew VM.done and the console pipe;
// existing attached clients still observe the incarnation they started with.
type AttachSession struct {
	Reader     io.Reader
	Done       <-chan struct{}
	finished   chan struct{}
	finishOnce sync.Once
}

func (s *AttachSession) Finished() <-chan struct{} { return s.finished }
func (s *AttachSession) Finish()                   { s.finishOnce.Do(func() { close(s.finished) }) }

func (v *VM) AttachSession() *AttachSession {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.attachSession == nil {
		v.attachSession = &AttachSession{
			Reader: v.logPipeReader, Done: v.done,
			finished: make(chan struct{}),
		}
	}
	return v.attachSession
}

// GetState returns the current state under a read lock.
func (v *VM) GetState() State {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.State
}

// Logs returns a snapshot of captured QEMU serial console output.
func (v *VM) Logs() []byte {
	return v.logBuf.Bytes()
}

// AttachReader returns a reader that streams QEMU serial console output.
// Returns nil if no attach pipe was created (VM not started in attach mode).
func (v *VM) AttachReader() io.Reader {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.logPipeReader
}

// GetTimes returns the start and stop timestamps under a read lock.
func (v *VM) GetTimes() (startedAt, stoppedAt *time.Time) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.StartedAt, v.StoppedAt
}

// GetHealthStatus returns the current health status under a read lock.
func (v *VM) GetHealthStatus() HealthStatus {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.HealthStatus
}

// SetHealthStatus sets the health status under a write lock.
func (v *VM) SetHealthStatus(s HealthStatus) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.HealthStatus = s
}

// GetRestartCount returns the number of times this VM has been restarted.
func (v *VM) GetRestartCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.RestartCount
}

// AddWarning records a non-fatal runtime warning about the VM, de-duplicating
// repeats so a repeatedly-observed condition is reported once.
func (v *VM) AddWarning(w string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, existing := range v.warnings {
		if existing == w {
			return
		}
	}
	v.warnings = append(v.warnings, w)
}

// Warnings returns a snapshot of the VM's non-fatal runtime warnings.
func (v *VM) Warnings() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if len(v.warnings) == 0 {
		return nil
	}
	out := make([]string, len(v.warnings))
	copy(out, v.warnings)
	return out
}

// SetExplicitStop marks the VM as explicitly stopped by the user.
// When true, the monitor goroutine will not attempt to restart the VM.
func (v *VM) SetExplicitStop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.explicitStop = true
}

// IsExplicitStop returns whether the VM was explicitly stopped.
func (v *VM) IsExplicitStop() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.explicitStop
}

// transition atomically moves v to state to, validating the edge and logging.
func (v *VM) transition(to State) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !slices.Contains(validTransitions[v.State], to) {
		return fmt.Errorf("%w %s → %s", ErrInvalidTransition, v.State, to)
	}
	from := v.State
	v.State = to
	slog.Info("vm state transition", "vm_id", v.ID, "from", from, "to", to)
	if to == StateStopped {
		close(v.done)
	}
	return nil
}
