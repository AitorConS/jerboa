//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/netconst"
)

const (
	nativeFCGuestShutdownTimeout = 35 * time.Second
	nativeFCStopGracePeriod      = 40 * time.Second
	nativeFCControlTimeout       = 2 * time.Second
)

func nativeFCSocketPath(id string) string { return filepath.Join(runtimeDirPath(), "fc-"+id+".sock") }

func (m *FirecrackerManager) RestoreHostRuntime(ctx context.Context) error {
	// Before anything can fail: limits of re-adopted VMs are released when
	// they stop, and those of VMs that died with the last daemon go now.
	restoreLimits(m.List())
	for _, v := range m.List() {
		if v.GetState() != StateRunning {
			continue
		}
		socket := m.vmSockPath(v.ID)
		if err := awaitFCReachable(ctx, socket); err != nil {
			return fmt.Errorf("restore Spark VM %s: %w", v.ID, err)
		}
		cleanup, err := m.prepareFCHost(v)
		if err != nil {
			return err
		}
		prepareNativeFCHealth(v)
		m.hchecker.Start(ctx, v)
		v.SetStatsProvider(newStatsCollector(v.pid, v).Collect)
		v.mu.Lock()
		v.hostCleanup = func() {
			if cleanup != nil {
				cleanup()
			}
			m.hchecker.Stop(v.ID)
			_ = os.Remove(socket)
			_ = os.Remove(m.rootfsPath(v.ID))
			_ = os.Remove(m.vmmLogPath(v.ID))
			paths, _ := filepath.Glob(filepath.Join(os.TempDir(), "jerboa-fc-"+v.ID+"-*", "config.json"))
			for _, p := range paths {
				cleanupFCConfig(p)
			}
		}
		proc := v.proc
		v.mu.Unlock()
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-v.Done():
					return
				case <-ticker.C:
					s, err := readNativeFCState(ctx, socket)
					if err == nil && (s.State == "Exited" || s.State == "Failed") {
						_ = proc.signal(syscall.SIGTERM)
						return
					}
				}
			}
		}()
	}
	return nil
}

type nativeFCState struct {
	State     string          `json:"state"`
	ExitCode  *int            `json:"exit_code"`
	LastError json.RawMessage `json:"last_error"`
}

// nativeFCShutdown requests the fork's guest-visible VirtIO power button and
// asks its supervisor to terminate a non-cooperative VMM after a bounded grace
// period. The outer manager retains its own kill fallback as a second bound.
func nativeFCShutdown(socket string) error {
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	body := strings.NewReader(fmt.Sprintf(`{"action_type":"Shutdown","timeout_ms":%d,"force_on_timeout":true}`,
		nativeFCGuestShutdownTimeout.Milliseconds()))
	ctx, cancel := context.WithTimeout(context.Background(), nativeFCControlTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://localhost/actions", body)
	if err != nil {
		return fmt.Errorf("HVF shutdown request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return fmt.Errorf("HVF shutdown: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("HVF shutdown: HTTP %d", resp.StatusCode)
	}
	return nil
}

// preflightFCConfig asks the VMM about a config before starting it only when
// the answer changes what is started: a config that offers a direct VM-to-VM
// link to a VMM too old to declare its capabilities, until that VMM has
// accepted or refused one. Every other config is checked by the VMM as it
// starts, and explainFCStart reports a rejection.
func (m *FirecrackerManager) preflightFCConfig(ctx context.Context, cfg Config, path string) error {
	if cfg.nativeControl == "" || m.fcCapabilities().declared || m.noPeerControl.Load() || m.peerControlOK.Load() {
		return nil
	}
	if err := m.checkFCConfig(ctx, path); err != nil {
		return err
	}
	if !m.noPeerControl.Load() {
		m.peerControlOK.Store(true)
	}
	return nil
}

// explainFCStart is the error of a VMM that did not start the guest: the
// VMM's own account of its config when it rejects it, otherwise err.
func (m *FirecrackerManager) explainFCStart(ctx context.Context, path string, err error) error {
	if cerr := m.checkFCConfig(context.WithoutCancel(ctx), path); cerr != nil {
		return cerr
	}
	return err
}

func (m *FirecrackerManager) checkFCConfig(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := m.mkCmd(ctx, m.fcBin, "--no-api", "--config-file", path, "--check-config").CombinedOutput()
	if err == nil {
		return nil
	}
	// A VMM without direct VM-to-VM links rejects unix_control as an unknown
	// field. Drop it, and stop offering it, if that makes the config valid.
	if stripped, serr := stripPeerControl(path); serr == nil && stripped {
		out, err = m.mkCmd(ctx, m.fcBin, "--no-api", "--config-file", path, "--check-config").CombinedOutput()
		if err == nil {
			if !m.noPeerControl.Swap(true) {
				slog.Info("spark: this Spark has no direct VM-to-VM links; frames between VMs use the switch")
			}
			return nil
		}
	}
	return fmt.Errorf("HVF configuration rejected: %w: %s", err, out)
}

// stripPeerControl removes security.unix_control from a config file and
// reports whether it was present.
func stripPeerControl(path string) (bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // our own config file
	if err != nil {
		return false, fmt.Errorf("read Spark config: %w", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return false, fmt.Errorf("decode Spark config %s: %w", path, err)
	}
	var security map[string]json.RawMessage
	if err := json.Unmarshal(doc["security"], &security); err != nil {
		return false, fmt.Errorf("decode security of Spark config %s: %w", path, err)
	}
	if security["unix_control"] == nil {
		return false, nil
	}
	delete(security, "unix_control")
	if doc["security"], err = json.Marshal(security); err != nil {
		return false, fmt.Errorf("encode security of Spark config: %w", err)
	}
	if data, err = json.MarshalIndent(doc, "", "  "); err != nil {
		return false, fmt.Errorf("encode Spark config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return false, fmt.Errorf("write Spark config: %w", err)
	}
	return true, nil
}

func nativeFCStateClient(socket string) (*http.Client, *http.Transport) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &http.Client{Transport: transport, Timeout: time.Second}, transport
}

func readNativeFCStateWithClient(ctx context.Context, client *http.Client) (nativeFCState, error) {
	var state nativeFCState
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/", nil)
	if err != nil {
		return state, fmt.Errorf("build HVF status request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return state, fmt.Errorf("HVF status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return state, fmt.Errorf("HVF status: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return state, fmt.Errorf("decode HVF status: %w", err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return state, fmt.Errorf("read HVF status: %w", err)
	}
	return state, nil
}

func readNativeFCState(ctx context.Context, socket string) (nativeFCState, error) {
	client, transport := nativeFCStateClient(socket)
	defer transport.CloseIdleConnections()
	return readNativeFCStateWithClient(ctx, client)
}

// Adoption only requires a reachable supervisor: a user may have paused the
// guest through the VMM API while the daemon was down.
func awaitFCReachable(ctx context.Context, socket string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		_, last = readNativeFCState(ctx, socket)
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("HVF supervisor unavailable: %w", last)
		case <-ticker.C:
		}
	}
}

func awaitFCReady(ctx context.Context, socket string, exit *fcExit) error {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	client, transport := nativeFCStateClient(socket)
	defer transport.CloseIdleConnections()
	// The supervisor can finish a warm boot between 20 ms polls. Reuse the
	// connection so checking more often does not reconnect on every attempt.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		s, err := readNativeFCStateWithClient(ctx, client)
		if err == nil {
			switch s.State {
			case "Running", "Exited":
				return nil
			case "Failed":
				return fmt.Errorf("spark boot failed: %s", s.LastError)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the guest to boot: %w", ctx.Err())
		case <-exit.done:
			// The supervisor outlives its guest: gone this early, it never
			// started one, and nothing will answer on the socket.
			if exit.err == nil {
				return errors.New("spark boot failed: the VMM exited before the guest started")
			}
			return fmt.Errorf("spark boot failed: the VMM exited before the guest started: %w", exit.err)
		case <-ticker.C:
		}
	}
}

// The API supervisor outlives the guest. Reap it after guest exit and retain
// the guest's result so RestartOnFailure does not use the supervisor's status.
func waitFCProcess(cmd *exec.Cmd, exit *fcExit, socket string) error {
	// Short-lived guests often exit just after readiness. Observe their result
	// promptly, then return to the normal cadence for long-running services.
	started := time.Now()
	fastPolling := true
	ticker := time.NewTicker(5 * time.Millisecond)
	client, transport := nativeFCStateClient(socket)
	defer transport.CloseIdleConnections()
	defer ticker.Stop()
	var guestErr error
	terminal := false
	var quitBy time.Time
	for {
		select {
		case <-exit.done:
			if terminal {
				return guestErr
			}
			return exit.err
		case <-ticker.C:
			if fastPolling && time.Since(started) >= 250*time.Millisecond {
				ticker.Reset(50 * time.Millisecond)
				fastPolling = false
			}
			if terminal {
				if !quitBy.IsZero() && time.Now().After(quitBy) {
					quitBy = time.Time{}
					_ = terminateProcess(cmd.Process)
				}
				continue
			}
			s, err := readNativeFCStateWithClient(context.Background(), client)
			if err != nil || (s.State != "Exited" && s.State != "Failed") {
				continue
			}
			terminal = true
			if s.State == "Failed" || s.ExitCode == nil || *s.ExitCode != 0 {
				code := -1
				if s.ExitCode != nil {
					code = *s.ExitCode
				}
				guestErr = fmt.Errorf("HVF guest exit: %s, code %d, error %s", s.State, code, s.LastError)
			}
			// The guest is gone; the supervisor is not. Quit lets it remove its
			// socket and workspace, which Windows cannot ask of it with a
			// signal. A Spark without Quit, or one that does not leave in
			// time, is ended as before.
			if quitSupervisor(socket) {
				quitBy = time.Now().Add(supervisorQuitWait)
			} else {
				_ = terminateProcess(cmd.Process)
			}
		}
	}
}

// supervisorQuitWait is how long a supervisor asked to quit has before it is
// ended.
const supervisorQuitWait = 5 * time.Second

// quitSupervisor asks the supervisor at socket to end. False when it did not
// accept: a Spark that predates the Quit action answers 400.
func quitSupervisor(socket string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := nativeFCAccepted(ctx, socket, "/actions", map[string]string{"action_type": "Quit"})
	return err == nil
}

// readNativeFCNetStats returns the guest NIC's received and transmitted bytes
// from the HVF metrics API. slirp runs inside the VMM, so these counters are the
// only byte source for VMs outside a Jerboa network; unavailable samples read as
// zero.
func readNativeFCNetStats(socket string) (int64, int64) {
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), nativeFCControlTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/metrics", nil)
	if err != nil {
		return 0, 0
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	var metrics struct {
		RX int64 `json:"net_rx_bytes_total"`
		TX int64 `json:"net_tx_bytes_total"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&metrics) != nil {
		return 0, 0
	}
	return metrics.RX, metrics.TX
}

// validateImageKernel accepts the Rust kernel when the daemon was given it
// and Spark boots the v1 profile, where the kernel takes its configuration
// on the control channel.
func (m *FirecrackerManager) validateImageKernel() error {
	if m.kernelImage == "" {
		return fmt.Errorf("the image is for the jerboa kernel and this daemon has none; start jerboad with --jerboa-kernel PATH")
	}
	if info, err := os.Stat(m.kernelImage); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the image is for the jerboa kernel, which is not at %s", m.kernelImage)
	}
	if !slices.Contains(m.fcCapabilities().Profiles, "v1") {
		return fmt.Errorf("the image is for the jerboa kernel, which needs a Spark that boots the v1 profile; update Spark")
	}
	return nil
}

func (m *FirecrackerManager) validateFCPlatform(cfg Config) error {
	if cfg.VolumeCache == VolumeCacheUnsafe {
		return fmt.Errorf("--volume-cache unsafe is not supported: Spark always forwards guest flushes to host storage")
	}
	if err := m.ValidateImageKernel(cfg.ImageKernel); err != nil {
		return err
	}
	if err := validateHostConfig(cfg, m.kernelImage); err != nil {
		return err
	}
	mem, err := parseMiB(cfg.Memory)
	if err != nil {
		return err
	}
	// The bounds are the VMM's, not Jerboa's: a newer VMM raises them alone.
	caps := m.fcCapabilities()
	if cfg.CPUs > caps.MaxVCPUs || mem < caps.MemoryMiB[0] || mem > caps.MemoryMiB[1] {
		return fmt.Errorf("a Spark VM needs 1-%d CPUs and %d-%d MiB RAM", caps.MaxVCPUs, caps.MemoryMiB[0], caps.MemoryMiB[1])
	}
	if len(cfg.Volumes) > caps.MaxDrives-1 {
		return fmt.Errorf("a Spark VM supports at most %d volumes plus the root disk", caps.MaxDrives-1)
	}
	if cfg.NetworkName == "" && cfg.IPAddress != "" {
		return fmt.Errorf("custom guest IP requires a named network")
	}
	if cfg.NetworkName != "" {
		mask := cfg.SubnetMask
		if mask == "" {
			mask = "24"
		}
		ip, subnet, err := net.ParseCIDR(cfg.IPAddress + "/" + mask)
		if err != nil || ip.To4() == nil || !subnet.Contains(net.ParseIP(cfg.GatewayIP)) {
			return fmt.Errorf("shared network requires a valid IPv4 address, subnet and gateway")
		}
	}
	if cfg.TapName != "" {
		return fmt.Errorf("a Spark VM cannot use a TAP device")
	}
	if len(cfg.PortMaps) > 64 {
		return fmt.Errorf("a Spark VM supports at most 64 port mappings")
	}
	// Limits are applied to the Spark process: a cgroup on Linux, a priority
	// and a memory watchdog on macOS. Windows has neither.
	if (cfg.CPUShares > 0 || cfg.MemoryMax > 0) && runtime.GOOS == "windows" {
		return fmt.Errorf("host CPU weight and memory limits are not supported on Windows")
	}
	if cfg.DiskIOPS > 1000000 || cfg.DiskBPS < 0 || (cfg.DiskBPS > 0 && (cfg.DiskBPS < 1<<20 || cfg.DiskBPS > 1<<40)) {
		return fmt.Errorf("disk limits of a Spark VM require 1-1000000 IOPS and 1 MiB/s-1 TiB/s")
	}
	if cfg.HealthCheck != nil && cfg.NetworkName == "" {
		for _, p := range cfg.PortMaps {
			if int(p.GuestPort) == cfg.HealthCheck.Port && p.Protocol != ProtocolUDP {
				return nil
			}
		}
		return fmt.Errorf("a health check of a Spark VM requires a published TCP guest port")
	}
	return nil
}

type nativeFCForward struct {
	Protocol  string `json:"protocol"`
	HostAddr  string `json:"host_addr"`
	HostPort  uint16 `json:"host_port"`
	GuestAddr string `json:"guest_addr"`
	GuestPort uint16 `json:"guest_port"`
}

type nativeFCListener struct {
	Protocol string `json:"protocol"`
	Address  string `json:"address"`
	Port     uint16 `json:"port"`
}

type nativeFCNetwork struct {
	IfaceID    string            `json:"iface_id"`
	Backend    string            `json:"backend"`
	SocketPath string            `json:"socket_path,omitempty"`
	GuestMAC   string            `json:"guest_mac"`
	Forwards   []nativeFCForward `json:"forwards,omitempty"`
	// MTU of a slirp link; 0 leaves the VMM's 1500.
	MTU int `json:"mtu,omitempty"`
}

// rootDriveID is the Spark drive of a VM's root disk.
const rootDriveID = "rootfs"

// volumeDriveID is the Spark drive of the i-th volume of a VM's
// configuration. A snapshot records the drives by these ids, and a restore
// names them again to open each volume in place.
func volumeDriveID(i int) string { return "vol" + strconv.Itoa(i) }

type nativeFCConfig struct {
	// Profile is Spark's machine profile: "v1" for the Rust kernel, absent
	// (legacy) for the C kernel.
	Profile    string `json:"profile,omitempty"`
	BootSource struct {
		Kernel   string `json:"kernel_image_path"`
		Protocol string `json:"boot_protocol"`
	} `json:"boot-source"`
	Machine struct {
		CPUs        int  `json:"vcpu_count"`
		Memory      int  `json:"mem_size_mib"`
		PowerButton bool `json:"power_button"`
		// MemoryReclaim gives the VM a virtio-balloon through which the
		// guest reports the memory it frees, and Spark returns it to macOS.
		MemoryReclaim bool `json:"memory_reclaim,omitempty"`
	} `json:"machine-config"`
	Drives   []fcDrive                  `json:"drives"`
	Firmware map[string]string          `json:"firmware"`
	Networks []nativeFCNetwork          `json:"network-interfaces"`
	Security map[string]json.RawMessage `json:"security"`
	Limits   struct {
		Version  int   `json:"version"`
		DiskBPS  int64 `json:"disk_bytes_per_second,omitempty"`
		DiskIOPS int64 `json:"disk_operations_per_second,omitempty"`
	} `json:"limits"`
}

func (m *FirecrackerManager) writeNativeFCConfig(id string, cfg Config, rootfs string) (path string, err error) {
	dir, err := os.MkdirTemp("", "jerboa-fc-"+id+"-")
	if err != nil {
		return "", fmt.Errorf("create Spark config directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	// Spark turns the firmware files below into the control channel's CONFIG
	// for a v1 guest: the same settings, another way in.
	c := nativeFCConfig{Firmware: map[string]string{}, Profile: "v1"}
	c.BootSource.Kernel, err = filepath.Abs(m.kernelImage)
	if err != nil {
		return "", fmt.Errorf("resolve kernel path: %w", err)
	}
	c.BootSource.Kernel, err = kernelForSpark(resolveKernelLink(c.BootSource.Kernel), dir)
	if err != nil {
		return "", err
	}
	c.BootSource.Protocol = "elf"
	c.Machine.CPUs = cfg.CPUs
	if c.Machine.CPUs == 0 {
		c.Machine.CPUs = 1
	}
	c.Machine.Memory, err = parseMiB(cfg.Memory)
	if err != nil {
		return "", err
	}
	c.Machine.PowerButton = true
	// The Rust kernel reports free memory. A Spark that does not announce
	// the balloon would refuse the whole config.
	c.Machine.MemoryReclaim = MemoryReclaim() && m.fcCapabilities().MemoryReclaim
	c.Drives = []fcDrive{{DriveID: rootDriveID, PathOnHost: rootfs, IsRootDevice: true}}
	for i, vol := range cfg.Volumes {
		p, err := filepath.Abs(vol.DiskPath)
		if err != nil {
			return "", fmt.Errorf("resolve volume path %s: %w", vol.DiskPath, err)
		}
		c.Drives = append(c.Drives, fcDrive{DriveID: volumeDriveID(i), PathOnHost: p, IsReadOnly: vol.ReadOnly})
	}
	var mounts []string
	for _, vol := range cfg.Volumes {
		if vol.Label != "" && vol.GuestPath != "" {
			mounts = append(mounts, vol.Label+":"+vol.GuestPath)
		}
	}
	netcfg := "10.0.2.15/24,10.0.2.2"
	// A VM outside a Jerboa network talks through slirp, in the VMM. With
	// the networks' MTU instead of 1500 a published port carries two to four
	// times as much. The VMM and the guest must agree, so it is used only
	// with a VMM that declares it; the guest reads it from here.
	slirpMTU := 0
	if cfg.NetworkName == "" && m.fcCapabilities().SlirpMTUMax >= netconst.NativeMTU {
		slirpMTU = netconst.NativeMTU
		netcfg += "," + strconv.Itoa(slirpMTU)
	}
	if cfg.NetworkName != "" {
		mask := cfg.SubnetMask
		if mask == "" {
			mask = "24"
		}
		// The network's MTU follows the gateway, which the guest needs to
		// size its RX buffers (format IP/CIDR,GATEWAY,MTU).
		netcfg = cfg.IPAddress + "/" + mask + "," + cfg.GatewayIP + "," + strconv.Itoa(netconst.NativeMTU)
	}
	for name, data := range map[string]string{"env": strings.Join(cfg.Env, "\n"), "mounts": strings.Join(mounts, "\n"), "network": netcfg} {
		if len(data) > 65536 {
			return "", fmt.Errorf("firmware file %s of the Spark config exceeds 64 KiB", name)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			return "", fmt.Errorf("write Spark firmware file %s: %w", name, err)
		}
		c.Firmware["opt/uni/"+name] = p
	}
	n := nativeFCNetwork{IfaceID: "eth0", Backend: "slirp", GuestMAC: guestMACFromIP("10.0.2.15"), MTU: slirpMTU}
	c.Security = map[string]json.RawMessage{"version": json.RawMessage("1")}
	if len(m.fcSecurity) > 0 {
		if err := json.Unmarshal(m.fcSecurity, &c.Security); err != nil {
			return "", fmt.Errorf("HVF security: %w", err)
		}
		if c.Security == nil {
			return "", fmt.Errorf("HVF security must be a JSON object")
		}
	} else if m.fcCapabilities().PublicEgress {
		// No policy was supplied: the guest reaches public addresses through
		// the daemon's resolver. A VMM that predates the rule keeps every
		// outbound connection closed.
		p := m.defaultFCPolicy()
		c.Security["public_egress"] = json.RawMessage("true")
		if p.DNS != nil {
			c.Security["dns"], _ = json.Marshal(p.DNS)
		}
	}
	var listeners []nativeFCListener
	if data := c.Security["listeners"]; len(data) > 0 {
		if err := json.Unmarshal(data, &listeners); err != nil {
			return "", fmt.Errorf("HVF listeners: %w", err)
		}
	}
	for _, p := range cfg.PortMaps {
		proto := string(p.Protocol)
		if proto == "" {
			proto = "tcp"
		}
		addr := p.BindAddr
		if addr == "" {
			// Match the CLI/shared-network contract: omitted bind publishes on
			// all IPv4 interfaces. The listener grants only this exact bind;
			// it does not grant any egress or DNS authority.
			addr = "0.0.0.0"
		}
		n.Forwards = append(n.Forwards, nativeFCForward{proto, addr, p.HostPort, "10.0.2.15", p.GuestPort})
		listeners = append(listeners, nativeFCListener{proto, addr, p.HostPort})
	}
	if len(listeners) > 0 {
		c.Security["listeners"], err = json.Marshal(listeners)
		if err != nil {
			return "", fmt.Errorf("encode Spark listeners: %w", err)
		}
	}
	if cfg.NetworkName != "" {
		if cfg.nativeSocket == "" {
			return "", fmt.Errorf("shared network has no prepared socket")
		}
		n = nativeFCNetwork{IfaceID: "eth0", Backend: "unix-stream", GuestMAC: cfg.nativeMAC, SocketPath: cfg.nativeSocket}
		socket, _ := json.Marshal(cfg.nativeSocket)
		c.Security = map[string]json.RawMessage{"version": json.RawMessage("1"), "unix_stream": socket}
		if cfg.nativeControl != "" && !m.noPeerControl.Load() {
			c.Security["unix_control"], _ = json.Marshal(cfg.nativeControl)
		}
	}
	c.Networks = []nativeFCNetwork{n}
	c.Limits.Version = 1
	c.Limits.DiskBPS = int64(cfg.DiskBPS)
	c.Limits.DiskIOPS = int64(cfg.DiskIOPS)
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode Spark config: %w", err)
	}
	path = filepath.Join(dir, "config.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		return "", fmt.Errorf("write Spark config: %w", err)
	}
	return path, nil
}

func cleanupFCConfig(path string) { _ = os.RemoveAll(filepath.Dir(path)) }

func prepareNativeFCHealth(v *VM) {
	v.AddWarning("Spark stop requests guest shutdown; forced timeout or kill cannot guarantee guest filesystem flush")
	if v.Cfg.HealthCheck == nil || v.Cfg.NetworkName != "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.healthAddress = "10.0.2.15"
	ports := append([]PortMap(nil), v.Cfg.PortMaps...)
	v.healthDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("parse health check address %q: %w", address, err)
		}
		for _, p := range ports {
			if strconv.Itoa(int(p.GuestPort)) != port || p.Protocol == ProtocolUDP {
				continue
			}
			addr := p.BindAddr
			if addr == "" || addr == "0.0.0.0" {
				addr = "127.0.0.1"
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(addr, strconv.Itoa(int(p.HostPort))))
		}
		return nil, fmt.Errorf("health port %s is not published", port)
	}
}
