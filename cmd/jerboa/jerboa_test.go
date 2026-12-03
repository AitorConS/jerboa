//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
	"github.com/stretchr/testify/require"
)

// fakeQEMUCmd returns a vm.CommandFunc that spawns a fake QEMU process.
func fakeQEMUCmd() vm.CommandFunc {
	return func(_ context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.Command("sleep", "3600")
	}
}

const (
	testTimeout = 5 * time.Second
	dialPoll    = 10 * time.Millisecond
)

// startDaemon launches an in-process daemon (with a fresh empty image store)
// and returns a connected client.
// testImage returns an absolute image file owned by the caller, which is what
// the daemon accepts as a raw image path.
func testImage(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.img")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	return p
}

func startDaemon(t *testing.T) (*api.Client, string) {
	t.Helper()
	return startDaemonWithStore(t, t.TempDir())
}

// startDaemonWithStore launches an in-process daemon whose image store is
// rooted at storePath, so Image.List/Remove and run-by-ref operate on it.
func startDaemonWithStore(t *testing.T, storePath string) (*api.Client, string) {
	t.Helper()
	isolateDaemonTestConfig(t)
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vm.NewQEMUManager("fake-qemu", vm.WithCommandFunc(fakeQEMUCmd()))
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "", nil)
	require.NoError(t, err)
	imgStore, err := image.NewStore(storePath)
	require.NoError(t, err)
	srv.SetImageStore(imgStore)
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	srv.SetVolumeStore(volStore)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(cancel)

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.Dial(socketPath)
		return dialErr == nil
	}, testTimeout, dialPoll, "daemon did not start")
	t.Cleanup(func() { _ = client.Close() })
	return client, socketPath
}

// These fixtures have no authentication service. Keep the installed client's
// token (including one loaded from ~/.jerboa/config.toml) out of their requests.
func isolateDaemonTestConfig(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JERBOA_AUTH_TOKEN", "")
}

// execRoot runs the root cobra command with the given args and returns stdout.
func execRoot(t *testing.T, socketPath, storePath string, args ...string) string {
	t.Helper()
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	allArgs := []string{"--host", socketPath, "--store", storePath}
	allArgs = append(allArgs, args...)
	root.SetArgs(allArgs)
	err := root.Execute()
	require.NoError(t, err, "command output: %s", buf.String())
	return buf.String()
}

// makeStore creates an image store with one fake image and returns store path + disk path.
func makeStore(t *testing.T) (storePath, diskPath string) {
	t.Helper()
	storePath = t.TempDir()

	diskPath = filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake disk content"), 0o600))

	store, err := image.NewStore(storePath)
	require.NoError(t, err)

	m := image.Manifest{
		SchemaVersion: 1,
		Name:          "hello",
		Tag:           "latest",
		Created:       time.Now(),
		Config:        image.Config{Memory: "256M", CPUs: 1},
		DiskDigest:    "sha256:abc123",
		DiskSize:      17,
	}
	require.NoError(t, store.Put("hello", "latest", m, diskPath))
	return storePath, diskPath
}

// --- ps ---

func TestPs_Empty(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()
	out := execRoot(t, socketPath, storePath, "ps")
	require.Contains(t, out, "ID")
	require.Contains(t, out, "STATE")
}

func TestPs_WithVM(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	out := execRoot(t, socketPath, storePath, "ps")
	require.Contains(t, out, info.ID)
}

func TestPs_JSON(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()
	out := execRoot(t, socketPath, storePath, "--output", "json", "ps")
	require.Contains(t, out, "[")
}

// --- stop ---

func TestStop_Graceful(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	out := execRoot(t, socketPath, storePath, "stop", info.ID)
	require.Empty(t, strings.TrimSpace(out))
}

func TestStop_Force(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	execRoot(t, socketPath, storePath, "stop", "--force", info.ID)
}

func TestStop_NoVM(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "stop", "nonexistent-id")
	require.Contains(t, msg, "stop")
}

func TestLogs_NoVM(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "logs", "nonexistent-id")
	require.Contains(t, msg, "logs")
}

func TestInspect_NoVM(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "inspect", "nonexistent-id")
	require.Contains(t, msg, "inspect")
}

// --- logs ---

func TestLogs(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	_ = execRoot(t, socketPath, storePath, "logs", info.ID)
}

// --- inspect ---

func TestInspect(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	out := execRoot(t, socketPath, storePath, "inspect", info.ID)
	require.Contains(t, out, info.ID)
	require.Contains(t, out, `"state"`)
}

// --- rm ---

func TestRm_StoppedVM(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	require.NoError(t, client.Stop(context.Background(), info.ID, true))
	require.Eventually(t, func() bool {
		got, gErr := client.Get(context.Background(), info.ID)
		return gErr == nil && got.State == "stopped"
	}, testTimeout, dialPoll)

	execRoot(t, socketPath, storePath, "rm", info.ID)
}

// --- exec ---

func TestExec_Signal(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	execRoot(t, socketPath, storePath, "exec", "--signal", "SIGTERM", info.ID)
}

// --- run ---

func TestRun_FilePath(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	out := execRoot(t, socketPath, storePath, "run", diskPath)
	require.NotEmpty(t, strings.TrimSpace(out))
}

// --- images ---

func TestImages_Empty(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "images")
	require.Contains(t, out, "DIGEST")
}

func TestImages_WithEntry(t *testing.T) {
	storePath, _ := makeStore(t)
	_, socketPath := startDaemonWithStore(t, storePath)

	out := execRoot(t, socketPath, storePath, "images")
	require.Contains(t, out, "hello")
	require.Contains(t, out, "latest")
}

// --- rmi ---

func TestRmi(t *testing.T) {
	storePath, _ := makeStore(t)
	_, socketPath := startDaemonWithStore(t, storePath)

	out := execRoot(t, socketPath, storePath, "rmi", "hello:latest")
	require.Contains(t, out, "hello:latest")
}

// --- build error paths ---

// execRootExpectError runs the command and returns the error string.
func execRootExpectError(t *testing.T, socketPath, storePath string, args ...string) string {
	t.Helper()
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	allArgs := []string{"--host", socketPath, "--store", storePath}
	allArgs = append(allArgs, args...)
	root.SetArgs(allArgs)
	err := root.Execute()
	require.Error(t, err)
	return err.Error()
}

func TestBuild_DaemonBuildDisabled(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	binaryPath := filepath.Join(t.TempDir(), "app")
	require.NoError(t, os.WriteFile(binaryPath, []byte("\x7fELF"), 0o755))

	// The test daemon has no mkfs toolchain, so Image.Build is disabled and the
	// build streams to the daemon and fails with a method-not-found error.
	msg := execRootExpectError(t, socketPath, storePath,
		"build", "--name", "myapp", binaryPath)
	require.Contains(t, msg, "build")
}

func TestExec_NoVM(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	msg := execRootExpectError(t, socketPath, storePath, "exec", "--signal", "SIGTERM", "nonexistent-id")
	require.Contains(t, msg, "exec")
}

func TestRm_RunningVM(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	info, err := client.Run(context.Background(), api.RunParams{
		ImagePath: testImage(t), Memory: "256M",
	})
	require.NoError(t, err)

	msg := execRootExpectError(t, socketPath, storePath, "rm", info.ID)
	require.Contains(t, msg, "rm")
}

// --- splitImageArg ---

func TestSplitImageArg_FilePath(t *testing.T) {
	p := "/some/path/disk.img"
	ref, path, err := splitImageArg(p)
	require.NoError(t, err)
	require.Empty(t, ref)
	require.Equal(t, p, path)
}

func TestSplitImageArg_NameTag(t *testing.T) {
	ref, path, err := splitImageArg("hello:latest")
	require.NoError(t, err)
	require.Equal(t, "hello:latest", ref)
	require.Empty(t, path)
}

// --- helpers ---

func TestIsFilePath(t *testing.T) {
	cases := []struct {
		s    string
		want bool
	}{
		{"/absolute", true},
		{"./relative", true},
		{"../up", true},
		{".", true},
		{"name:tag", false},
		{"myimage", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, isFilePath(tc.s), "isFilePath(%q)", tc.s)
	}
}

func TestFormatSize(t *testing.T) {
	require.Equal(t, "1.0GB", formatSize(1<<30))
	require.Equal(t, "1.0MB", formatSize(1<<20))
	require.Equal(t, "1.0KB", formatSize(1<<10))
	require.Equal(t, "512B", formatSize(512))
}

// Image registry commands speak the recipe protocol (docs/registry-protocol.md);
// the old OCI registry command set and its global flags stay gone.
func TestRootCmd_RegistryCommands(t *testing.T) {
	root := newRootCmd()

	for _, name := range []string{"push", "pull", "login", "logout", "tag", "registry"} {
		cmd, _, err := root.Find([]string{name})
		require.NoError(t, err, name)
		require.Equal(t, name, cmd.Name())
	}
	cmd, _, err := root.Find([]string{"search"})
	require.Error(t, err)
	require.Equal(t, root, cmd)

	for _, flag := range []string{"registry-token", "registry-ca-cert", "registry-insecure"} {
		require.Nil(t, root.PersistentFlags().Lookup(flag))
	}
}

func TestShortDigest(t *testing.T) {
	require.Equal(t, "sha256:abcdef12345", shortDigest("sha256:abcdef12345"))
	long := "sha256:" + strings.Repeat("a", 64)
	require.Equal(t, long[:19], shortDigest(long))
}

// --- buildEnv ---

func TestBuildEnv_FlagsOnly(t *testing.T) {
	got, err := buildEnv([]string{"FOO=bar", "PORT=8080"}, "")
	require.NoError(t, err)
	require.Equal(t, []string{"FOO=bar", "PORT=8080"}, got)
}

func TestBuildEnv_FileOnly(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "*.env")
	require.NoError(t, err)
	_, _ = f.WriteString("# comment\nKEY=value\n\nANOTHER=1\n")
	require.NoError(t, f.Close())

	got, err := buildEnv(nil, f.Name())
	require.NoError(t, err)
	require.Equal(t, []string{"KEY=value", "ANOTHER=1"}, got)
}

func TestBuildEnv_FlagsAndFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "*.env")
	require.NoError(t, err)
	_, _ = f.WriteString("FROM_FILE=yes\n")
	require.NoError(t, f.Close())

	got, err := buildEnv([]string{"INLINE=1"}, f.Name())
	require.NoError(t, err)
	require.Equal(t, []string{"FROM_FILE=yes", "INLINE=1"}, got)
}

func TestBuildEnv_MissingFile(t *testing.T) {
	_, err := buildEnv(nil, "/nonexistent/file.env")
	require.Error(t, err)
}

// --- volume CLI ---

func TestVolume_CreateAndList(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	out := execRoot(t, socketPath, storePath, "volume", "create", "--size", "1M", "myvol")
	require.Contains(t, out, "myvol")

	out = execRoot(t, socketPath, storePath, "volume", "ls")
	require.Contains(t, out, "myvol")
}

func TestVolume_Inspect(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	execRoot(t, socketPath, storePath, "volume", "create", "--size", "1M", "inspect-vol")
	out := execRoot(t, socketPath, storePath, "volume", "inspect", "inspect-vol")
	require.Contains(t, out, "inspect-vol")
}

func TestVolume_Remove(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	execRoot(t, socketPath, storePath, "volume", "create", "--size", "1M", "todel")
	execRoot(t, socketPath, storePath, "volume", "rm", "todel")

	out := execRoot(t, socketPath, storePath, "volume", "ls")
	require.NotContains(t, out, "todel")
}

// --- run with new flags ---

func TestRun_WithEnv(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	out := execRoot(t, socketPath, storePath, "run",
		"-e", "FOO=bar",
		"--name", "myvm",
		diskPath,
	)
	require.NotEmpty(t, strings.TrimSpace(out))
}

// -p without --network works on Linux: the VM joins the default network,
// which the daemon creates for the first run that needs it and reuses after.
func TestRun_PortWithoutNetworkJoinsTheDefaultNetwork(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	_, err := client.NetworkGet(context.Background(), "default")
	require.Error(t, err, "no network exists before a run needs one")

	var ips []string
	for _, name := range []string{"web", "api"} {
		out := execRoot(t, socketPath, storePath, "run",
			"-p", fmt.Sprintf("127.0.0.1:%d:80", freeTCPPort(t)),
			"--name", name,
			diskPath,
		)
		// The VM id is the first line; a timing line may follow.
		id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
		require.NotEmpty(t, id)

		n, err := client.NetworkGet(context.Background(), "default")
		require.NoError(t, err, "the daemon creates the default network")
		_, subnet, err := net.ParseCIDR(n.Subnet)
		require.NoError(t, err)
		detail, err := client.Inspect(context.Background(), id)
		require.NoError(t, err)
		require.True(t, subnet.Contains(net.ParseIP(detail.IPAddress)), "%s is outside %s", detail.IPAddress, n.Subnet)
		require.Equal(t, n.Gateway, detail.GatewayIP)
		ips = append(ips, detail.IPAddress)
	}
	require.NotEqual(t, ips[0], ips[1])

	nets, err := client.NetworkList(context.Background())
	require.NoError(t, err)
	require.Len(t, nets, 1, "both runs share one default network")
	require.Equal(t, "default", nets[0].Name)
}

// --network default works before the network exists, and --network none
// runs a VM with no network.
func TestRun_ReservedNetworkNames(t *testing.T) {
	client, socketPath := startDaemon(t)
	storePath := t.TempDir()
	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	out := execRoot(t, socketPath, storePath, "run", "--network", "default", "--name", "web", diskPath)
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	n, err := client.NetworkGet(context.Background(), "default")
	require.NoError(t, err)
	detail, err := client.Inspect(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, n.Gateway, detail.GatewayIP)

	out = execRoot(t, socketPath, storePath, "run", "--network", "none", "--name", "batch", diskPath)
	id = strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	detail, err = client.Inspect(context.Background(), id)
	require.NoError(t, err)
	require.Empty(t, detail.IPAddress)

	msg := execRootExpectError(t, socketPath, storePath, "network", "create", "none")
	require.Contains(t, msg, "reserved")
}

// freeTCPPort returns a loopback port nothing listens on.
func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // reserving a free port
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func TestRun_WithInvalidPort(t *testing.T) {
	_, socketPath := startDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	msg := execRootExpectError(t, socketPath, storePath, "run", "-p", "bad", diskPath)
	require.Contains(t, msg, "port")
}

func TestGatewayIP(t *testing.T) {
	cases := []struct {
		ip   string
		want string
	}{
		{"10.0.0.5", "10.0.0.1"},
		{"192.168.1.100", "192.168.1.1"},
		{"172.16.0.50", "172.16.0.1"},
		{"", ""},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, gatewayIP(tc.ip), "gatewayIP(%q)", tc.ip)
	}
}

func TestParseHealthCheck(t *testing.T) {
	cases := []struct {
		input string
		want  api.HealthCheckSpec
	}{
		{"tcp:8080", api.HealthCheckSpec{Type: "tcp", Port: 8080}},
		{"http:3000:/healthz", api.HealthCheckSpec{Type: "http", Port: 3000, Path: "/healthz"}},
		{"http:80", api.HealthCheckSpec{Type: "http", Port: 80}},
		{"http:8080:health", api.HealthCheckSpec{Type: "http", Port: 8080, Path: "/health"}},
	}
	for _, tc := range cases {
		got, err := parseHealthCheck(tc.input)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "parseHealthCheck(%q)", tc.input)
	}
}

func TestParseHealthCheck_Invalid(t *testing.T) {
	_, err := parseHealthCheck("badformat")
	require.Error(t, err)

	_, err = parseHealthCheck("udp:8080")
	require.Error(t, err)

	_, err = parseHealthCheck("tcp:abc")
	require.Error(t, err)

	_, err = parseHealthCheck(":8080")
	require.Error(t, err)
}
