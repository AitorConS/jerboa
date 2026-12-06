package api

import (
	"encoding/json"
	"strconv"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

// Request is a JSON-RPC 2.0 request envelope.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC 2.0 response envelope.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError carries a JSON-RPC error code and message.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Error renders the error for a CLI user. The numeric JSON-RPC code is transport
// plumbing that means nothing to a user, so for application/server failures
// (the -32000..-32099 range the daemon uses for VM/build/volume errors) only the
// self-contained message is shown — no "rpc error -32000:" prefix (E2E finding
// F-004). Protocol-level codes (method not found, invalid params, …) keep the
// code appended, since those signal a client/daemon mismatch worth reporting.
func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code <= -32000 && e.Code >= -32099 {
		return e.Message
	}
	// Built with strconv rather than fmt.Sprintf on purpose: a %s+%d Sprintf in
	// this package tripped a panic in the govet "hostport" analyzer (x/tools),
	// which failed the lint job. Plain concatenation is equivalent and avoids it.
	return e.Message + " (rpc " + strconv.Itoa(e.Code) + ")"
}

// PortMapSpec is the wire representation of a host-to-guest port mapping.
type PortMapSpec struct {
	HostPort  uint16 `json:"host_port"`
	GuestPort uint16 `json:"guest_port"`
	Protocol  string `json:"protocol"`
	// BindAddr is the host address the published port listens on. Empty means
	// all interfaces (0.0.0.0); set it to "127.0.0.1" to restrict to localhost.
	BindAddr string `json:"bind_addr,omitempty"`
}

// VolumeMountSpec is the wire representation of a volume mount.
type VolumeMountSpec struct {
	// Name is resolved by the daemon, which fills in DiskPath; a request
	// without a Name is refused.
	Name      string `json:"name,omitempty"`
	DiskPath  string `json:"disk_path"`
	GuestPath string `json:"guest_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	// Label is the volume's TFS filesystem label (its name). The daemon formats
	// the volume with this label and injects "Label:GuestPath" into the guest's
	// mount config (QEMU fw_cfg opt/uni/mounts or Firecracker boot args) so the
	// kernel mounts the matching volume at GuestPath.
	Label string `json:"label,omitempty"`
}

// RunParams are the parameters for the VM.Run method.
type RunParams struct {
	EmulateX86 bool `json:"emulate_x86,omitempty"`
	// Image is a name:tag (or sha) reference resolved against the daemon's
	// image store. When set it takes precedence over ImagePath.
	Image string `json:"image,omitempty"`
	// ImagePath is a direct path to a bootable disk image on the daemon's
	// filesystem. Used for file-based runs when Image is empty. The daemon
	// accepts it only from a local client that owns the file.
	ImagePath string `json:"image_path"`
	// ExpectedDigest, when set, is the disk digest Image must resolve to
	// (the one whose signature run --verify checked); the daemon refuses to
	// run another disk.
	ExpectedDigest string            `json:"expected_digest,omitempty"`
	Memory         string            `json:"memory"`
	CPUs           int               `json:"cpus"`
	NetworkAliases []string          `json:"network_aliases,omitempty"`
	NetworkName    string            `json:"network_name,omitempty"`
	PortMaps       []PortMapSpec     `json:"port_maps,omitempty"`
	Env            []string          `json:"env,omitempty"`
	Name           string            `json:"name,omitempty"`
	AutoRemove     bool              `json:"auto_remove,omitempty"`
	Volumes        []VolumeMountSpec `json:"volumes,omitempty"`
	Attach         bool              `json:"attach,omitempty"`
	IPAddress      string            `json:"ip_address,omitempty"`
	// StaticIP records whether the client explicitly chose the address. All supplied addresses are reserved by the daemon.
	StaticIP    bool             `json:"static_ip,omitempty"`
	GatewayIP   string           `json:"gateway_ip,omitempty"`
	BridgeName  string           `json:"bridge_name,omitempty"`
	SubnetMask  string           `json:"subnet_mask,omitempty"`
	HealthCheck *HealthCheckSpec `json:"health_check,omitempty"`
	Restart     *RestartSpec     `json:"restart,omitempty"`
	CPUShares   uint64           `json:"cpu_shares,omitempty"`
	MemoryMax   int64            `json:"memory_max,omitempty"`
	DiskIOPS    uint64           `json:"disk_iops,omitempty"`
	DiskBPS     int64            `json:"disk_bps,omitempty"`
	// DiskIOEngine is "sync" or "async" (Linux io_uring); empty selects the
	// host default (async on Linux hosts that support it).
	DiskIOEngine string `json:"disk_io_engine,omitempty"`
	// VolumeCache is "writeback" (default; guest flushes are durable) or "unsafe".
	VolumeCache string `json:"volume_cache,omitempty"`
}

// HealthCheckSpec is the wire representation of a health check configuration.
type HealthCheckSpec struct {
	Type     string `json:"type"`
	Port     int    `json:"port,omitempty"`
	Path     string `json:"path,omitempty"`
	Interval int    `json:"interval_seconds,omitempty"`
	Timeout  int    `json:"timeout_seconds,omitempty"`
	Retries  int    `json:"retries,omitempty"`
}

// RestartSpec is the wire representation of a restart policy.
type RestartSpec struct {
	Policy     string `json:"policy"`
	MaxRetries int    `json:"max_retries,omitempty"`
}

// StopParams are the parameters for VM.Stop.
type StopParams struct {
	// ID is the VM identifier.
	ID string `json:"id"`
	// Force skips graceful shutdown and sends SIGKILL immediately.
	Force bool `json:"force,omitempty"`
}

// SignalParams are the parameters for VM.Signal.
type SignalParams struct {
	// ID is the VM identifier.
	ID string `json:"id"`
	// Signal is the signal name (e.g. "SIGTERM") or number string (e.g. "15").
	Signal string `json:"signal"`
}

// VMInfo is the compact serialisable representation of a VM.
type VMInfo struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Image  string `json:"image"`
	Name   string `json:"name,omitempty"`
	Health string `json:"health,omitempty"`
	// Notices are one-line messages for the user about how the request was
	// carried out (VM.Run), such as image ports left unpublished.
	Notices []string `json:"notices,omitempty"`
}

// AttachParams requests terminal status after the console stream. Framed is
// optional so older clients can continue to consume the raw stream.
type AttachParams struct {
	ID     string `json:"id"`
	Framed bool   `json:"framed,omitempty"`
}

type AttachResult struct {
	Done  bool   `json:"done"`
	Error string `json:"error,omitempty"`
}

// VMDetail is the full serialisable representation of a VM.
type VMDetail struct {
	Architecture    string            `json:"architecture,omitempty"`
	Emulated        bool              `json:"emulated,omitempty"`
	ID              string            `json:"id"`
	State           string            `json:"state"`
	Image           string            `json:"image"`
	Name            string            `json:"name,omitempty"`
	Memory          string            `json:"memory"`
	CPUs            int               `json:"cpus"`
	Ports           []PortMapSpec     `json:"ports,omitempty"`
	Env             []string          `json:"env,omitempty"`
	Volumes         []VolumeMountSpec `json:"volumes,omitempty"`
	IPAddress       string            `json:"ip_address,omitempty"`
	GatewayIP       string            `json:"gateway_ip,omitempty"`
	CreatedAt       string            `json:"created_at"`
	StartedAt       *string           `json:"started_at,omitempty"`
	StoppedAt       *string           `json:"stopped_at,omitempty"`
	DaemonRecovered bool              `json:"daemon_recovered,omitempty"`
	Health          string            `json:"health,omitempty"`
	RestartCount    int               `json:"restart_count,omitempty"`
	RestartPolicy   string            `json:"restart_policy,omitempty"`
	DiskIOPS        uint64            `json:"disk_iops,omitempty"`
	DiskBPS         int64             `json:"disk_bps,omitempty"`
	DiskIOEngine    string            `json:"disk_io_engine,omitempty"`
	VolumeCache     string            `json:"volume_cache,omitempty"`
	// Warnings are non-fatal runtime conditions detected after start, e.g. a
	// volume whose mount point does not exist in the image (so it never mounted).
	Warnings []string `json:"warnings,omitempty"`
}

// LogsResponse carries the captured serial console output for a VM.
type LogsResponse struct {
	ID   string `json:"id"`
	Logs string `json:"logs"`
}

// IDParams carries a single VM identifier.
type IDParams struct {
	ID string `json:"id"`
}

// DaemonHypervisor is the hypervisor a daemon runs and what decided it.
type DaemonHypervisor struct {
	// Name is "qemu" or the microVM backend's public name ("spark" on
	// macOS, "firecracker" on Linux); empty from a daemon that does not say.
	Name string
	// Reason says what decided it: a flag, the config file or the host.
	Reason string
	// FirecrackerAvailable reports that this host could run Firecracker, so a
	// daemon held on QEMU by its configuration could switch.
	FirecrackerAvailable bool
}

// DaemonInfo is what Daemon.Version reports.
type DaemonInfo struct {
	Version    string
	Hypervisor DaemonHypervisor
	// Kernel is the version of the kernel the daemon boots VMs with; empty
	// when it is unknown or the daemon predates reporting it.
	Kernel string
}

// ProtoVersion is the wire protocol version this build speaks. Client and daemon
// negotiate it in the Auth.Hello handshake and refuse to talk across a mismatch,
// so a stale binary on either side fails fast with a clear message instead of
// misbehaving mid-session. Bump it on any breaking change to the RPC wire format.
const ProtoVersion = 3

// AuthParams is the payload of the Auth.Hello handshake. When the daemon is
// configured with a token, every connection must authenticate before any
// other method is accepted. A current client first calls Auth.Challenge and
// sends Proof, AuthProof(token, nonce), so the token never crosses the wire;
// an older client sends Token itself. Proto carries the client's wire protocol
// version (0 when a legacy client omits it, in which case the daemon skips the
// compatibility check). ClientNonce asks the daemon to prove it holds the
// token too, in HelloResult.ServerProof.
type AuthParams struct {
	Token       string `json:"token,omitempty"`
	Proof       string `json:"proof,omitempty"`
	Proto       int    `json:"proto,omitempty"`
	ClientNonce []byte `json:"client_nonce,omitempty"`
}

// ErrCodeBusy is the RPC error a daemon sends, before closing the connection,
// when it has too many connections waiting to authenticate.
const ErrCodeBusy = -32003

// ChallengeResult is the daemon's reply to Auth.Challenge: a fresh nonce the
// client must answer with an HMAC proof in Auth.Hello.
type ChallengeResult struct {
	Nonce []byte `json:"nonce"`
}

// HelloResult is the daemon's Auth.Hello acknowledgement. Proto reports the
// daemon's wire protocol version so the client can detect talking to an
// incompatible (older) daemon that did not itself reject the handshake.
// ServerProof answers the client's nonce: ServerAuthProof(token, nonce,
// client nonce), sent only once the client has proved it holds the token.
type HelloResult struct {
	Status      string `json:"status"`
	Proto       int    `json:"proto,omitempty"`
	ServerProof string `json:"server_proof,omitempty"`
}

// NetworkCreateParams are the parameters for Network.Create.
type NetworkCreateParams struct {
	Name   string `json:"name"`
	Subnet string `json:"subnet,omitempty"`
	Driver string `json:"driver,omitempty"`
}

// NetworkInfo is the serialisable representation of a network.
type NetworkInfo struct {
	Name      string `json:"name"`
	Driver    string `json:"driver"`
	Subnet    string `json:"subnet"`
	Gateway   string `json:"gateway"`
	Bridge    string `json:"bridge"`
	CreatedAt string `json:"created_at"`
}

// NetworkConnectParams connects a VM to a network.
type NetworkConnectParams struct {
	Network string `json:"network"`
	VMID    string `json:"vm_id"`
	IP      string `json:"ip,omitempty"`
}

// DNSResolveParams are the parameters for DNS.Resolve.
type DNSResolveParams struct {
	Name    string `json:"name"`
	Network string `json:"network,omitempty"`
}

// DNSRecord is the serialisable representation of an internal DNS record.
type DNSRecord struct {
	Name    string `json:"name"`
	Network string `json:"network"`
	IP      string `json:"ip"`
	VMID    string `json:"vm_id"`
}

// VMStatsResponse carries runtime resource usage for a VM.
type VMStatsResponse struct {
	ID         string  `json:"id"`
	State      string  `json:"state"`
	CPUPct     float64 `json:"cpu_pct"`
	MemBytes   int64   `json:"mem_bytes"`
	DiskBytes  int64   `json:"disk_bytes,omitempty"`
	NetRxBytes int64   `json:"net_rx_bytes"`
	NetTxBytes int64   `json:"net_tx_bytes"`
	Timestamp  string  `json:"timestamp"`
	Source     string  `json:"source"`
}

// BuildParams are the parameters for Image.Build. Immediately after sending
// this request the client streams the build context — a tar archive of the
// program binary plus any package/source files — as length-prefixed frames
// terminated by a zero-length frame. The daemon unpacks it into its own Linux
// filesystem, runs mkfs there, and stores the resulting image in its store.
type BuildParams struct {
	Platform string          `json:"platform,omitempty"`
	Packages []pkg.Reference `json:"packages,omitempty"`
	Name     string          `json:"name"`
	Tag      string          `json:"tag,omitempty"`
	// Program is the guest path (within the context tar) of the main ELF
	// binary. All other tar entries are treated as additional image files.
	Program string `json:"program"`
	// ProgramPath, when set, is the in-image guest path at which the program is
	// placed and executed (e.g. "usr/local/postgresql/bin/postgres"). Empty runs
	// the program flat at /program. Used by lang="raw" builds so binaries
	// resolve their installation prefix and $ORIGIN-relative libraries.
	ProgramPath string            `json:"program_path,omitempty"`
	Memory      string            `json:"memory,omitempty"`
	CPUs        int               `json:"cpus,omitempty"`
	Entrypoint  string            `json:"entrypoint,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Port        int               `json:"port,omitempty"`
	// Ports holds default host:guest port-publish specs (from [run] ports in
	// unikernel.toml), baked into the image manifest for run-time inheritance.
	Ports []string `json:"ports,omitempty"`
	// DiskSize sets the minimum image size passed to mkfs (e.g. "512M", "1G").
	// Use when the default content-based size leaves insufficient free space
	// for runtime writes (e.g. database temp tablespaces, log files).
	DiskSize string `json:"disk_size,omitempty"`
	// Layout is "" (standard, BIOS-bootable) or "compact" (root filesystem
	// only; for Firecracker and QEMU direct kernel boot).
	Layout string `json:"layout,omitempty"`
	// Kernel is the kernel the image is for: "" (the C kernel) or "jerboa"
	// (the Rust kernel, an image made with burrow). A daemon that predates
	// it builds for the C kernel; the result's Kernel says which it did.
	Kernel string `json:"kernel,omitempty"`
	// Created is the image creation time (RFC 3339). Empty means the time of
	// the build; the CLI sets it from SOURCE_DATE_EPOCH for reproducible builds.
	Created string `json:"created,omitempty"`
	// SBOM is the CycloneDX software bill of materials of the image's
	// contents, which the daemon stores with the image.
	SBOM json.RawMessage `json:"sbom,omitempty"`
}

// VolumeSeedParams seeds an existing volume's disk with an initialized
// filesystem populated from a streamed build context (tar), following the
// request. The daemon resolves the volume from VolumeName, validates DiskPath
// against the store-owned disk image for that volume, and runs mkfs using the
// streamed files as the volume's root tree, labeling it Label. Used to
// pre-populate a volume so a database's initialized data directory persists
// across VM lifecycles.
type VolumeSeedParams struct {
	// VolumeName is the logical volume name in the daemon's volume store.
	VolumeName string `json:"volume_name"`
	// DiskPath is the daemon-visible path to the volume's raw disk image.
	DiskPath string `json:"disk_path"`
	// Label is the TFS filesystem label the guest kernel matches to mount the
	// volume; it must equal the label the volume was created with.
	Label string `json:"label"`
	// SizeBytes is the minimum image size; 0 keeps the disk's current size.
	SizeBytes int64 `json:"size_bytes,omitempty"`
}

// VolumeSeedResult is returned after a successful Volume.Seed.
type VolumeSeedResult struct {
	DiskPath  string `json:"disk_path"`
	SizeBytes int64  `json:"size_bytes"`
}

// ImageManifestResult is the wire representation of a built image manifest.
type ImageManifestResult struct {
	Architecture string          `json:"architecture,omitempty"`
	Platform     string          `json:"platform,omitempty"`
	Packages     []pkg.Reference `json:"packages,omitempty"`
	Name         string          `json:"name"`
	Tag          string          `json:"tag"`
	DiskDigest   string          `json:"disk_digest"`
	DiskSize     int64           `json:"disk_size"`
	Created      string          `json:"created"`
	Layout       string          `json:"layout,omitempty"`
	// Kernel is the kernel the image is for: "" for the C kernel.
	Kernel string `json:"kernel,omitempty"`
	// Warnings are what the build has to tell whoever asked for it; they
	// do not stop it. Not stored with the image.
	Warnings []string `json:"warnings,omitempty"`
	// Recipe is the digest of the recipe the image was built from; empty for
	// images built without one, which cannot be pushed.
	Recipe string `json:"recipe,omitempty"`
}

// SnapshotParams names a snapshot and, for create/restore, the target VM.
type SnapshotParams struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

// SnapshotInfo is the wire representation of a store entry. It never carries
// host paths, sockets or environment values.
type SnapshotInfo struct {
	Name           string        `json:"name"`
	CreatedAt      string        `json:"created_at,omitempty"`
	VMID           string        `json:"vm_id,omitempty"`
	VMName         string        `json:"vm_name,omitempty"`
	Backend        string        `json:"backend,omitempty"`
	Image          string        `json:"image,omitempty"`
	ImageDigest    string        `json:"image_digest,omitempty"`
	Memory         string        `json:"memory,omitempty"`
	CPUs           int           `json:"cpus,omitempty"`
	Network        string        `json:"network,omitempty"`
	Subnet         string        `json:"subnet,omitempty"`
	Gateway        string        `json:"gateway,omitempty"`
	IPAddress      string        `json:"ip_address,omitempty"`
	MAC            string        `json:"mac,omitempty"`
	Aliases        []string      `json:"aliases,omitempty"`
	Ports          []PortMapSpec `json:"ports,omitempty"`
	SizeBytes      int64         `json:"size_bytes,omitempty"`
	ManifestSHA256 string        `json:"manifest_sha256,omitempty"`
	Components     int           `json:"components,omitempty"`
	// Error is set by Snapshot.List for an entry that fails validation.
	Error string `json:"error,omitempty"`
}

type VolumeRemoveParams struct {
	Name     string `json:"name"`
	DiskPath string `json:"disk_path"`
}

// VolumeConvertParams names the volume Volume.Convert moves to the jerboa
// kernel's file system.
type VolumeConvertParams struct {
	Name string `json:"name"`
}

// VolumeConvertResult says what Volume.Convert did: Converted is false for
// a volume that was Burrow already. Kept is where the TFS disk was kept.
type VolumeConvertResult struct {
	Name      string `json:"name"`
	Converted bool   `json:"converted"`
	Kept      string `json:"kept,omitempty"`
}

// ImageTagParams gives a stored image another name:tag.
type ImageTagParams struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	Tag    string `json:"tag"`
}

// ImagePushParams pushes the image named by Reference ([registry/]ns/repo:tag)
// in the daemon's store, with a push token the CLI obtained.
type ImagePushParams struct {
	Reference string `json:"reference"`
	Token     string `json:"token"`
}

// ImagePushResult reports a push.
type ImagePushResult struct {
	Reference     string `json:"reference"`
	Recipe        string `json:"recipe"`
	Blobs         int    `json:"blobs"`
	BlobsUploaded int    `json:"blobs_uploaded"`
	PacksUploaded int    `json:"packs_uploaded"`
	BytesUploaded int64  `json:"bytes_uploaded"`
}

// ImagePullParams pulls [registry/]ns/repo[:tag|@digest].
type ImagePullParams struct {
	Reference string `json:"reference"`
	// NoCount skips reporting the pull to the hub's counter.
	NoCount bool `json:"no_count,omitempty"`
	// Platform picks the platform's image from a tag naming an image index
	// (the host's when empty), and fails any other pull of another platform.
	Platform string `json:"platform,omitempty"`
	// Recipe is the recipe to pull under Reference's tag: what the caller
	// resolved the tag to and verified. The daemon pulls that recipe, which
	// the repository must hold, without resolving the tag again. A daemon
	// that predates the field ignores it and resolves the tag itself.
	Recipe string `json:"recipe,omitempty"`
}

// ImagePullResult reports a pull and the image it stored.
type ImagePullResult struct {
	Image  ImageManifestResult `json:"image"`
	Recipe string              `json:"recipe"`
	// Index is the image index the recipe was chosen from, if any.
	Index        string `json:"index,omitempty"`
	Blobs        int    `json:"blobs"`
	BlobsFetched int    `json:"blobs_fetched"`
	Requests     int    `json:"requests"`
	BytesFetched int64  `json:"bytes_fetched"`
}

// SystemUsage is the disk space one kind of thing the daemon stores takes.
type SystemUsage struct {
	// Kind is "images", "vms", "volumes", "snapshots", "build-cache" or "tools".
	Kind string `json:"kind"`
	// Count is how many there are, and Active how many of them are in use.
	Count  int `json:"count"`
	Active int `json:"active"`
	// Bytes is the space they occupy on disk (sparse disks count for what
	// they really hold), and Reclaimable what `jerboa system prune` with
	// every option would free.
	Bytes       int64 `json:"bytes"`
	Reclaimable int64 `json:"reclaimable"`
}

// SystemDF is the result of System.DF.
type SystemDF struct {
	Usage []SystemUsage `json:"usage"`
	// DataDir is where the daemon keeps its data; Total and Free describe the
	// filesystem it is on (zero when they cannot be read).
	DataDir string `json:"data_dir"`
	Total   int64  `json:"total"`
	Free    int64  `json:"free"`
}

// SystemPruneParams selects what System.Prune removes beyond what nothing
// refers to any more.
type SystemPruneParams struct {
	// VMs also removes every stopped VM.
	VMs bool `json:"vms,omitempty"`
	// All also removes every image that no VM uses.
	All bool `json:"all,omitempty"`
	// Volumes also removes every volume that no VM mounts.
	Volumes bool `json:"volumes,omitempty"`
	// DryRun reports what would be removed and removes nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// SystemPruneItem is one thing System.Prune removed (or would remove).
type SystemPruneItem struct {
	// Kind is "vm", "image", "volume", "boot-disk", "build-cache" or "leftover".
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// SystemPruneResult is the result of System.Prune.
type SystemPruneResult struct {
	Removed   []SystemPruneItem `json:"removed"`
	Reclaimed int64             `json:"reclaimed"`
	// Errors lists what could not be removed; the rest was.
	Errors []string `json:"errors,omitempty"`
	DryRun bool     `json:"dry_run,omitempty"`
}

// SystemCheckParams configures System.Check.
type SystemCheckParams struct {
	// Deep also re-hashes every stored image disk, which reads all of them.
	Deep bool `json:"deep,omitempty"`
}

// Finding severities, in increasing order of concern.
const (
	SeverityOK      = "ok"
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityError   = "error"
)

// SystemFinding is the outcome of one check.
type SystemFinding struct {
	// Check names what was looked at, e.g. "images" or "disk space".
	Check    string `json:"check"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	// Hint says what to do about it; empty when nothing needs doing.
	Hint string `json:"hint,omitempty"`
}

// SystemCheckResult is the result of System.Check.
type SystemCheckResult struct {
	Findings []SystemFinding `json:"findings"`
}
