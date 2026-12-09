//go:build darwin && arm64

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/netconst"
)

func TestNativeSparkConfig(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "/kernel.img")
	cfg := Config{Memory: "256M", CPUs: 4, Env: []string{"MARKER=hvf-smoke"},
		PortMaps: []PortMap{{HostPort: 18080, GuestPort: 8080, BindAddr: "127.0.0.1"}, {HostPort: 18081, GuestPort: 8081, Protocol: ProtocolUDP}},
		Volumes:  []VolumeMount{{DiskPath: "/data.img", Label: "data", GuestPath: "/data", ReadOnly: true}}}
	p, err := m.writeNativeFCConfig("test", cfg, "/private-root.img")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(p) })
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Equal(t, "elf", c.BootSource.Protocol)
	require.True(t, c.Machine.PowerButton)
	require.NotContains(t, string(data), "boot_args")
	require.NotContains(t, string(data), "host_dev_name")
	require.Equal(t, "/private-root.img", c.Drives[0].PathOnHost)
	require.True(t, c.Drives[1].IsReadOnly)
	require.Equal(t, "udp", c.Networks[0].Forwards[1].Protocol)
	var listeners []nativeFCListener
	require.NoError(t, json.Unmarshal(c.Security["listeners"], &listeners))
	require.Equal(t, uint16(18080), listeners[0].Port)
	for key, want := range map[string]string{"env": "MARKER=hvf-smoke", "mounts": "data:/data", "network": "10.0.2.15/24,10.0.2.2"} {
		b, err := os.ReadFile(c.Firmware["opt/uni/"+key])
		require.NoError(t, err)
		require.Equal(t, want, string(b))
	}
	info, err := os.Stat(filepath.Dir(p))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), info.Mode().Perm())
	cleanupFCConfig(p)
	_, err = os.Stat(filepath.Dir(p))
	require.True(t, os.IsNotExist(err))
}

func TestNativeSparkShutdown(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "fc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	received := make(chan map[string]any, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		require.Equal(t, "/actions", r.URL.Path)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		received <- body
		w.WriteHeader(http.StatusAccepted)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	require.NoError(t, nativeFCShutdown(socket))
	select {
	case body := <-received:
		require.Equal(t, "Shutdown", body["action_type"])
		require.Equal(t, float64(nativeFCGuestShutdownTimeout.Milliseconds()), body["timeout_ms"])
		require.Equal(t, true, body["force_on_timeout"])
		require.Greater(t, nativeFCStopGracePeriod, nativeFCGuestShutdownTimeout)
	case <-time.After(time.Second):
		t.Fatal("shutdown request not received")
	}
}

func TestAwaitFCReadyReusesSupervisorConnection(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcready")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "fc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var requests, connections atomic.Int32
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/", r.URL.Path)
			if requests.Add(1) < 3 {
				_, _ = io.WriteString(w, `{"state":"Starting"}`)
			} else {
				_, _ = io.WriteString(w, `{"state":"Running"}`)
			}
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		},
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, awaitFCReady(ctx, socket, &fcExit{done: make(chan struct{})}))
	require.EqualValues(t, 3, requests.Load())
	require.EqualValues(t, 1, connections.Load())
}

func TestAwaitFCReadyReportsBootFailure(t *testing.T) {
	dir, err := os.MkdirTemp("", "fcfailed")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "fc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"state":"Failed","last_error":{"fault_code":"BOOT_FAILED"}}`)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	err = awaitFCReady(context.Background(), socket, &fcExit{done: make(chan struct{})})
	require.ErrorContains(t, err, "BOOT_FAILED")
}

func TestAwaitFCReadyReportsVMMGoneBeforeBoot(t *testing.T) {
	cmd := exec.Command("/usr/bin/false")
	require.NoError(t, cmd.Start())
	// Nothing ever listens on the socket: only the exit can end the wait.
	start := time.Now()
	err := awaitFCReady(context.Background(), filepath.Join(t.TempDir(), "s"), watchFCExit(cmd))
	require.ErrorContains(t, err, "exited before the guest started")
	require.Less(t, time.Since(start), 5*time.Second)
}

// fcCheckScript is a VMM too old to declare capabilities, whose
// --check-config counts its calls in dir and answers with the given exit
// status.
func fcCheckScript(t *testing.T, dir string, status int) (m *FirecrackerManager, calls func() int) {
	t.Helper()
	return fcScript(t, dir, status, "")
}

// fcScript is fcCheckScript for a VMM that answers --capabilities with the
// given JSON, or refuses the option when it is empty.
func fcScript(t *testing.T, dir string, status int, capabilities string) (m *FirecrackerManager, calls func() int) {
	t.Helper()
	log := filepath.Join(dir, "calls")
	script := `case "$*" in *--capabilities*) [ -n "$CAPS" ] || exit 1; echo "$CAPS"; exit 0;; esac; echo x >> ` + log + "; echo unknown field; exit " + strconv.Itoa(status)
	m = NewFirecrackerManager("fc", "/kernel", WithFCCommandFunc(func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "fc"}, args...)...)
		cmd.Env = append(os.Environ(), "CAPS="+capabilities)
		return cmd
	}))
	return m, func() int {
		data, _ := os.ReadFile(log)
		return len(data) / 2
	}
}

func TestPreflightFCConfigOnlyForAnUnansweredPeerControl(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"security":{"version":1}}`), 0o600))
	m, calls := fcCheckScript(t, dir, 0)

	require.NoError(t, m.preflightFCConfig(context.Background(), Config{}, path))
	require.Zero(t, calls(), "a config without a direct link is checked by the VMM as it starts")

	linked := Config{nativeControl: "/control.sock"}
	require.NoError(t, m.preflightFCConfig(context.Background(), linked, path))
	require.Equal(t, 1, calls())
	require.NoError(t, m.preflightFCConfig(context.Background(), linked, path))
	require.Equal(t, 1, calls(), "once the VMM accepted a direct link it is not asked again")
}

func TestFCCapabilitiesComeFromTheVMM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	linked := Config{nativeControl: "/control.sock"}

	m, calls := fcScript(t, dir, 0, `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"peer_control":true}`)
	require.Equal(t, fcCapabilities{MaxVCPUs: 8, MemoryMiB: [2]int{64, 8192}, MaxDrives: 4, PeerControl: true, declared: true}, m.fcCapabilities())
	require.NoError(t, m.preflightFCConfig(context.Background(), linked, path))
	require.Zero(t, calls(), "a VMM that declares direct links is not asked about a config")
	require.False(t, m.noPeerControl.Load())

	without, calls := fcScript(t, dir, 0, `{"max_vcpus":4,"memory_mib":[64,2048],"max_drives":4}`)
	require.NoError(t, without.preflightFCConfig(context.Background(), linked, path))
	require.Zero(t, calls())
	require.True(t, without.noPeerControl.Load(), "a VMM that declares no direct links is never offered one")

	for name, answer := range map[string]string{"no option": "", "not JSON": "usage", "nonsense": `{"max_vcpus":0}`} {
		old, _ := fcScript(t, dir, 0, answer)
		require.Equal(t, legacyFCCapabilities, old.fcCapabilities(), name)
	}
}

func TestSlirpLinkUsesTheNetworkMTUOnlyWithAVMMThatDeclaresIt(t *testing.T) {
	for name, tc := range map[string]struct {
		capabilities string
		network      string
		mtu          int
	}{
		"declared": {`{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"slirp_mtu_max":9000}`, "10.0.2.15/24,10.0.2.2,9000", 9000},
		"smaller":  {`{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"slirp_mtu_max":4000}`, "10.0.2.15/24,10.0.2.2", 0},
		"old VMM":  {"", "10.0.2.15/24,10.0.2.2", 0},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := fcScript(t, t.TempDir(), 0, tc.capabilities)
			p, err := m.writeNativeFCConfig("test", Config{Memory: "256M", CPUs: 1}, "/private-root.img")
			require.NoError(t, err)
			t.Cleanup(func() { cleanupFCConfig(p) })
			data, err := os.ReadFile(p)
			require.NoError(t, err)
			var c nativeFCConfig
			require.NoError(t, json.Unmarshal(data, &c))
			require.Equal(t, tc.mtu, c.Networks[0].MTU)
			guest, err := os.ReadFile(c.Firmware["opt/uni/network"])
			require.NoError(t, err)
			require.Equal(t, tc.network, string(guest), "the guest and the VMM are given the same MTU")
		})
	}
}

func TestExplainFCStartPrefersTheVMMsRejection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	boot := errors.New("HVF boot failed: port in use")

	accepts, _ := fcCheckScript(t, dir, 0)
	require.Equal(t, boot, accepts.explainFCStart(context.Background(), path, boot))

	rejects, _ := fcCheckScript(t, dir, 1)
	err := rejects.explainFCStart(context.Background(), path, boot)
	require.ErrorContains(t, err, "HVF configuration rejected")
	require.ErrorContains(t, err, "unknown field")
}

func TestNativeSparkNetStatsWithoutNetwork(t *testing.T) {
	// t.TempDir embeds this long test name, which overflows the 104-byte
	// Unix socket path limit on macOS.
	dir, err := os.MkdirTemp("", "fcnet")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "fc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/metrics" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"net_rx_bytes_total":8776,"net_tx_bytes_total":7599,"uptime_seconds":1.5}`)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	m := &FirecrackerManager{vmSockPath: func(string) string { return socket }}
	v := &VM{ID: "netstats"}
	cleanup, err := m.prepareFCHost(v)
	require.NoError(t, err)
	require.Nil(t, cleanup)
	rx, tx := v.networkStats()
	require.Equal(t, int64(8776), rx)
	require.Equal(t, int64(7599), tx)

	rx, tx = readNativeFCNetStats(filepath.Join(t.TempDir(), "missing.sock"))
	require.Zero(t, rx)
	require.Zero(t, tx)
}

func TestNativeSparkHasNoX86Emulation(t *testing.T) {
	err := (&FirecrackerManager{}).ValidateImagePlatform("amd64", true)
	require.ErrorContains(t, err, "x86 emulation is not available")
	require.ErrorContains(t, err, "--platform linux/arm64")
}

func TestNativeSparkSecurityPolicy(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "/kernel", WithFCSecurity([]byte(`{"version":1,"egress":[{"protocol":"tcp","address":"192.0.2.10","port":443}]}`)))
	p, err := m.writeNativeFCConfig("security", Config{Memory: "128M"}, "/root")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(p) })
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Contains(t, string(data), "192.0.2.10")
	WithFCSecurity([]byte("null"))(m)
	_, err = m.writeNativeFCConfig("invalid", Config{Memory: "128M"}, "/root")
	require.ErrorContains(t, err, "JSON object")
}

func TestNativeSparkUnsupportedConfigs(t *testing.T) {
	kernel := filepath.Join(t.TempDir(), "kernel.img")
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(header[16:], 2)
	binary.LittleEndian.PutUint16(header[18:], 183)
	binary.LittleEndian.PutUint32(header[20:], 1)
	binary.LittleEndian.PutUint16(header[52:], 64)
	require.NoError(t, os.WriteFile(kernel, header, 0600))
	m, _ := sparkWithJerboaKernel(t, sparkV1)
	m.kernelImage = kernel
	base := Config{Architecture: "arm64", Memory: "128M", CPUs: 1, ImageKernel: imageKernelJerboa}
	require.NoError(t, m.validateFCPlatform(base))
	for name, change := range map[string]func(*Config){
		"x86":          func(c *Config) { c.EmulateX86 = true },
		"architecture": func(c *Config) { c.Architecture = "amd64" },
		"cpus":         func(c *Config) { c.CPUs = 9 },
		"memory":       func(c *Config) { c.Memory = "32M" },
		"tap":          func(c *Config) { c.TapName = "tap0" },
		"volumes":      func(c *Config) { c.Volumes = make([]VolumeMount, 4) },
		"disk":         func(c *Config) { c.DiskBPS = 1024 },
		"health":       func(c *Config) { c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 8080} },
	} {
		t.Run(name, func(t *testing.T) { cfg := base; change(&cfg); require.Error(t, m.validateFCPlatform(cfg)) })
	}
}

// Opt-in integration test for the Jerboa fixture described in docs/macos-spark.md.
func TestNativeSparkGuest(t *testing.T) {
	bin, kernel, disk := os.Getenv("JERBOA_TEST_SPARK_BIN"), os.Getenv("JERBOA_TEST_SPARK_KERNEL"), os.Getenv("JERBOA_TEST_SPARK_DISK")
	if bin == "" || kernel == "" || disk == "" {
		t.Skip("set JERBOA_TEST_SPARK_BIN, JERBOA_TEST_SPARK_KERNEL and JERBOA_TEST_SPARK_DISK")
	}
	base, err := os.ReadFile(disk)
	require.NoError(t, err)
	hash := sha256.Sum256(base)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	require.NoError(t, l.Close())
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	udpPort := uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	require.NoError(t, udp.Close())
	m := NewFirecrackerManager(bin, kernel)
	cfg := Config{ImagePath: disk, Architecture: "arm64", Memory: "256M", CPUs: 4, Env: []string{"MARKER=hvf-smoke"}, ImageKernel: imageKernelJerboa,
		PortMaps:    []PortMap{{HostPort: port, GuestPort: 8080, BindAddr: "127.0.0.1"}, {HostPort: udpPort, GuestPort: 8081, BindAddr: "127.0.0.1", Protocol: ProtocolUDP}},
		HealthCheck: &HealthCheckConfig{Type: "http", Port: 8080, Interval: 100 * time.Millisecond, Timeout: time.Second}}
	p, err := m.writeNativeFCConfig("check", cfg, disk)
	require.NoError(t, err)
	out, err := exec.Command(bin, "--no-api", "--config-file", p, "--check-config").CombinedOutput()
	cleanupFCConfig(p)
	require.NoError(t, err, string(out))
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("guest logs: %s", v.logBuf.Bytes())
		}
		_ = m.Kill(context.Background(), v.ID)
		select {
		case <-v.Done():
		case <-time.After(5 * time.Second):
			t.Error("VMM failed to stop")
		}
	})
	require.NoError(t, m.Start(context.Background(), v.ID))
	client := &http.Client{Timeout: time.Second}
	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	require.Eventually(t, func() bool {
		r, err := client.Get(url)
		if err != nil {
			return false
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		var result struct {
			Marker string
			Arch   string
			CPUs   int
		}
		return json.Unmarshal(b, &result) == nil && result.Marker == "hvf-smoke" && result.Arch == "arm64" && result.CPUs == 4
	}, 40*time.Second, 100*time.Millisecond)
	c, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(udpPort))))
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = c.Write([]byte("jerboa-hvf"))
	require.NoError(t, err)
	b := make([]byte, 32)
	n, err := c.Read(b)
	require.NoError(t, err)
	require.Equal(t, "jerboa-hvf", string(b[:n]))
	require.Eventually(t, func() bool { return v.GetHealthStatus() == HealthHealthy }, 5*time.Second, 100*time.Millisecond)
	r, err := client.Get(url + "/shutdown")
	require.NoError(t, err)
	r.Body.Close()
	select {
	case <-v.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("guest did not exit: %s", v.logBuf.Bytes())
	}
	base, err = os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, hash, sha256.Sum256(base), "base disk changed")
	_, err = os.Stat(m.rootfsPath(v.ID))
	require.True(t, os.IsNotExist(err))
}

func TestNativeSparkSharedConfig(t *testing.T) {
	m := NewFirecrackerManager("firecracker", "/kernel")
	cfg := Config{Memory: "128M", NetworkName: "app", IPAddress: "172.25.0.2", GatewayIP: "172.25.0.1", SubnetMask: "24", nativeSocket: "/private/net.sock", nativeMAC: "02:00:00:00:00:02"}
	p, err := m.writeNativeFCConfig("shared", cfg, "/root")
	require.NoError(t, err)
	defer cleanupFCConfig(p)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Equal(t, "unix-stream", c.Networks[0].Backend)
	require.Equal(t, cfg.nativeSocket, c.Networks[0].SocketPath)
	require.JSONEq(t, `{"version":1,"unix_stream":"/private/net.sock"}`, string(mustJSON(t, c.Security)))
	b, err := os.ReadFile(c.Firmware["opt/uni/network"])
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("172.25.0.2/24,172.25.0.1,%d", netconst.NativeMTU), string(b))
}
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestNativeSparkSharedPolicyRejectsAmbiguousAuthority(t *testing.T) {
	for _, policy := range []string{`{"version":2}`, `{"version":1,"mode":"development"}`, `{"version":1,"egress":[{"protocol":"icmp","address":"127.0.0.1","port":1}]}`, `{"version":1,"listeners":[{"protocol":"tcp","address":"127.0.0.1","port":80}]}`, `{"version":1,"unknown":true}`} {
		m := NewFirecrackerManager("fc", "/kernel", WithFCSecurity([]byte(policy)))
		_, err := m.sharedPolicy()
		require.Error(t, err)
	}
}

func TestNativeSparkSlirpBindContract(t *testing.T) {
	for _, bind := range []string{"", "0.0.0.0", "127.0.0.1"} {
		for _, proto := range []PortProtocol{"", ProtocolTCP, ProtocolUDP} {
			t.Run(bind+"/"+string(proto), func(t *testing.T) {
				bin, kernel, disk := os.Getenv("JERBOA_TEST_SPARK_BIN"), os.Getenv("JERBOA_TEST_SPARK_KERNEL"), os.Getenv("JERBOA_TEST_SPARK_DISK")
				if kernel == "" {
					kernel = "/kernel"
				}
				if disk == "" {
					disk = "/root"
				}
				m := NewFirecrackerManager(bin, kernel, WithFCSecurity([]byte(`{"version":1,"egress":[{"protocol":"tcp","address":"192.0.2.10","port":443}]}`)))
				p, err := m.writeNativeFCConfig("bind", Config{Memory: "128M", PortMaps: []PortMap{{HostPort: 18993, GuestPort: 8080, BindAddr: bind, Protocol: proto}}}, disk)
				require.NoError(t, err)
				defer cleanupFCConfig(p)
				data, err := os.ReadFile(p)
				require.NoError(t, err)
				var c nativeFCConfig
				require.NoError(t, json.Unmarshal(data, &c))
				want := bind
				if want == "" {
					want = "0.0.0.0"
				}
				protocol := string(proto)
				if protocol == "" {
					protocol = "tcp"
				}
				require.Equal(t, []nativeFCForward{{protocol, want, 18993, "10.0.2.15", 8080}}, c.Networks[0].Forwards)
				var listeners []nativeFCListener
				require.NoError(t, json.Unmarshal(c.Security["listeners"], &listeners))
				require.Equal(t, []nativeFCListener{{protocol, want, 18993}}, listeners)
				require.JSONEq(t, `[{"protocol":"tcp","address":"192.0.2.10","port":443}]`, string(c.Security["egress"]))
				require.Empty(t, c.Security["dns"])
				if bin != "" && os.Getenv("JERBOA_TEST_SPARK_KERNEL") != "" && os.Getenv("JERBOA_TEST_SPARK_DISK") != "" {
					require.NoError(t, m.checkFCConfig(context.Background(), p))
				}
			})
		}
	}
}

func TestWaitFCProcessPreservesGuestExit(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			dir, err := os.MkdirTemp("", "fcexit")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "fc.sock")
			listener, err := net.Listen("unix", socket)
			require.NoError(t, err)
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": "Exited", "exit_code": code})
			})}
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(func() { _ = server.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sleep", "30")
			require.NoError(t, cmd.Start())
			err = waitFCProcess(cmd, watchFCExit(cmd), socket)
			if code == 0 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "code 7")
			}
		})
	}
}

func TestNativeSparkDefaultPolicyReachesPublicAddressesOnly(t *testing.T) {
	const caps = `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"peer_control":true,"public_egress":true}`
	m, _ := fcScript(t, t.TempDir(), 0, caps)
	WithFCDefaultDNS("1.1.1.1:53")(m)

	// On a network the daemon enforces it.
	p, err := m.sharedPolicy()
	require.NoError(t, err)
	for address, want := range map[string]bool{
		"93.184.216.34": true, "1.1.1.1": true,
		"127.0.0.1": false, "10.0.0.5": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "224.0.0.1": false, "not-an-ip": false,
	} {
		require.Equal(t, want, p.permits(address, 443, false), address)
		require.Equal(t, want, p.permits(address, 53, true), address)
	}
	require.False(t, p.permits("1.1.1.1", 0, false))
	upstream, err := m.GuestDNSUpstream()
	require.NoError(t, err)
	require.Equal(t, "1.1.1.1:53", upstream)

	// Off a network the VMM does, from its security object.
	path, err := m.writeNativeFCConfig("default", Config{Memory: "128M"}, "/root")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(path) })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.JSONEq(t, `true`, string(c.Security["public_egress"]))
	require.JSONEq(t, `{"address":"1.1.1.1","port":53}`, string(c.Security["dns"]))
	require.Empty(t, c.Security["egress"])
}

func TestNativeSparkSuppliedPolicyReplacesTheDefault(t *testing.T) {
	const caps = `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"peer_control":true,"public_egress":true}`
	m, _ := fcScript(t, t.TempDir(), 0, caps)
	WithFCDefaultDNS("1.1.1.1:53")(m)
	WithFCSecurity([]byte(`{"version":1}`))(m)

	p, err := m.sharedPolicy()
	require.NoError(t, err)
	require.False(t, p.permits("1.1.1.1", 443, false), "an empty policy closes everything")
	upstream, err := m.GuestDNSUpstream()
	require.NoError(t, err)
	require.Empty(t, upstream)

	path, err := m.writeNativeFCConfig("closed", Config{Memory: "128M"}, "/root")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(path) })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Empty(t, c.Security["public_egress"])
	require.Empty(t, c.Security["dns"])

	// A policy may ask for public addresses beside its own rules.
	WithFCSecurity([]byte(`{"version":1,"public_egress":true,"egress":[{"protocol":"tcp","address":"192.168.1.10","port":5432}]}`))(m)
	p, err = m.sharedPolicy()
	require.NoError(t, err)
	require.True(t, p.permits("1.1.1.1", 443, false))
	require.True(t, p.permits("192.168.1.10", 5432, false))
	require.False(t, p.permits("192.168.1.10", 5433, false))
}

func TestNativeSparkDefaultPolicyWithAVMMThatPredatesIt(t *testing.T) {
	m, _ := fcScript(t, t.TempDir(), 0, `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"peer_control":true}`)
	WithFCDefaultDNS("1.1.1.1:53")(m)
	path, err := m.writeNativeFCConfig("old", Config{Memory: "128M"}, "/root")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(path) })
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Empty(t, c.Security["public_egress"], "an older VMM would refuse the field")
	require.Empty(t, c.Security["dns"])
}

func TestNativeSparkDefaultDNSMustBeAnAddress(t *testing.T) {
	for upstream, want := range map[string]string{"9.9.9.9:53": "9.9.9.9:53", "192.168.1.1:5353": "192.168.1.1:5353", "": "", "dns.example:53": "", "1.1.1.1": "", "1.1.1.1:0": ""} {
		m := NewFirecrackerManager("fc", "/kernel", WithFCDefaultDNS(upstream))
		got, err := m.GuestDNSUpstream()
		require.NoError(t, err)
		require.Equal(t, want, got, upstream)
	}
}
