//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/stretchr/testify/require"
)

var testComposeYAML = []byte(`
version: "1"
services:
  backend:
    image: DISK_PATH
    memory: 256M
  frontend:
    image: DISK_PATH
    memory: 256M
    depends_on:
      - backend
`)

// writeComposeFile writes a compose YAML with the given disk path substituted.
func writeComposeFile(t *testing.T, diskPath string) string {
	t.Helper()
	dir := t.TempDir()
	content := strings.ReplaceAll(string(testComposeYAML), "DISK_PATH", filepath.ToSlash(diskPath))
	path := filepath.Join(dir, "jerboa-compose.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func startComposeDaemon(t *testing.T) (*api.Client, string) {
	t.Helper()
	isolateDaemonTestConfig(t)
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vm.NewQEMUManager("fake-qemu", vm.WithCommandFunc(fakeQEMUCmd()))
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "", nil)
	require.NoError(t, err)
	composeStore, err := compose.OpenStore(t.TempDir())
	require.NoError(t, err)
	srv.SetComposeStore(composeStore)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(cancel)

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.Dial(socketPath)
		return dialErr == nil
	}, testTimeout, dialPoll)
	t.Cleanup(func() { _ = client.Close() })
	return client, socketPath
}

func TestComposeUp_StartsServices(t *testing.T) {
	client, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	composeFile := writeComposeFile(t, diskPath)

	out := execRoot(t, socketPath, storePath, "compose", "up", composeFile)
	require.Contains(t, out, "started backend")
	require.Contains(t, out, "started frontend")

	// the daemon keeps the project
	project, err := client.ComposeGet(context.Background(), composeProject(composeFile))
	require.NoError(t, err)
	require.Len(t, project.Services, 2)
	require.Equal(t, "backend", project.Services[0].Service)

	// verify VMs are running via daemon
	infos, err := client.List(context.Background())
	require.NoError(t, err)
	require.Len(t, infos, 2)
}

func TestComposePs(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))
	composeFile := writeComposeFile(t, diskPath)

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)

	out := execRoot(t, socketPath, storePath, "compose", "ps", composeFile)
	require.Contains(t, out, "backend")
	require.Contains(t, out, "frontend")
	require.Contains(t, out, "running")
}

func TestComposePs_JSON(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))
	composeFile := writeComposeFile(t, diskPath)

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)

	out := execRoot(t, socketPath, storePath, "--output", "json", "compose", "ps", composeFile)
	require.Contains(t, out, `"service"`)
}

func TestComposeLogs(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))
	composeFile := writeComposeFile(t, diskPath)

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)
	_ = execRoot(t, socketPath, storePath, "compose", "logs", composeFile, "backend")
}

func TestComposeLogs_UnknownService(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))
	composeFile := writeComposeFile(t, diskPath)

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)

	msg := execRootExpectError(t, socketPath, storePath, "compose", "logs", composeFile, "unknown")
	require.Contains(t, msg, "not found")
}

func TestComposeDown_StopsServices(t *testing.T) {
	client, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))
	composeFile := writeComposeFile(t, diskPath)

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)

	infos, err := client.List(context.Background())
	require.NoError(t, err)
	require.Len(t, infos, 2)

	execRoot(t, socketPath, storePath, "compose", "down", "--force", composeFile)

	// the daemon forgets the project, and its VMs are gone
	_, err = client.ComposeGet(context.Background(), composeProject(composeFile))
	require.True(t, api.IsNotFound(err))
	infos, err = client.List(context.Background())
	require.NoError(t, err)
	require.Empty(t, infos)
}

func TestComposeDown_UsesStateForIPRelease(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(diskPath, []byte("fake"), 0o600))

	composeFile := filepath.Join(t.TempDir(), "jerboa-compose.yaml")
	composeYAML := `
version: "1"
services:
  api:
    image: ` + filepath.ToSlash(diskPath) + `
    memory: 256M
    networks:
      - app-a
networks:
  app-a:
    subnet: 10.220.1.0/24
  app-b:
    subnet: 10.220.2.0/24
`
	require.NoError(t, os.WriteFile(composeFile, []byte(composeYAML), 0o600))

	execRoot(t, socketPath, storePath, "compose", "up", composeFile)

	// compose down must release each service's IP from the recorded state
	// (name → network → ip), not by re-resolving the name. BUG-004 forbids a
	// second VM reusing the name "api", so the release path can rely on the
	// state's network/IP being authoritative for the compose-managed VM.
	out := execRoot(t, socketPath, storePath, "compose", "down", "--force", composeFile)
	require.NotContains(t, out, "warning: release ip")
	require.Contains(t, out, "stopped api")
}

func TestComposeDown_NoState(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	composeFile := filepath.Join(t.TempDir(), "jerboa-compose.yaml")
	require.NoError(t, os.WriteFile(composeFile, testComposeYAML, 0o600))

	execRoot(t, socketPath, storePath, "compose", "down", composeFile)
}

func TestComposeUp_InvalidFile(t *testing.T) {
	_, socketPath := startComposeDaemon(t)
	storePath := t.TempDir()

	badFile := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(badFile, []byte(`version: "1"\nservices:`), 0o600))

	msg := execRootExpectError(t, socketPath, storePath, "compose", "up", badFile)
	require.Contains(t, msg, "compose up")
}

func TestImplicitComposeNetworksAreProjectScoped(t *testing.T) {
	first, err := compose.Parse([]byte("services:\n  web:\n    image: app\n"))
	require.NoError(t, err)
	second, err := compose.Parse([]byte("services:\n  web:\n    image: app\n"))
	require.NoError(t, err)
	require.NoError(t, compose.ScopeResources(&first, composeProject("/tmp/first/compose.yaml")))
	require.NoError(t, compose.ScopeResources(&second, composeProject("/tmp/second/compose.yaml")))
	require.NotEqual(t, first.Services["web"].Networks, second.Services["web"].Networks)
	require.NotContains(t, first.Networks, "default")
}

func TestComposeNetworksAndVolumesAreProjectScoped(t *testing.T) {
	f, err := compose.Parse([]byte(`services:
  web:
    image: app
    networks: [backend]
    volumes: ["data:/data", "shared:/shared:ro"]
networks:
  backend: {}
volumes:
  data: {}
  shared:
    external: true
`))
	require.NoError(t, err)
	require.NoError(t, compose.ScopeResources(&f, composeProject("/tmp/p/compose.yaml")))

	net := f.Services["web"].Networks[0]
	require.True(t, strings.HasPrefix(net, "compose-") && strings.HasSuffix(net, "-backend"), net)
	require.Contains(t, f.Networks, net)
	require.NotContains(t, f.Networks, "backend")

	vols := f.Services["web"].Volumes
	require.True(t, strings.HasPrefix(vols[0], "compose-") && strings.HasSuffix(vols[0], "-data:/data"), vols[0])
	require.Equal(t, "shared:/shared:ro", vols[1], "external volumes keep their name")
	require.Contains(t, f.Volumes, "shared")
	require.NotContains(t, f.Volumes, "data")

	other, err := compose.Parse([]byte("services:\n  web:\n    image: app\n    networks: [backend]\nnetworks:\n  backend: {}\n"))
	require.NoError(t, err)
	require.NoError(t, compose.ScopeResources(&other, composeProject("/tmp/q/compose.yaml")))
	require.NotEqual(t, net, other.Services["web"].Networks[0], "two projects never share a network by name")
}

func TestComposeScopedNameTooLong(t *testing.T) {
	f, err := compose.Parse([]byte("services:\n  web:\n    image: app\n    networks: [" + strings.Repeat("n", 60) + "]\nnetworks:\n  " + strings.Repeat("n", 60) + ": {}\n"))
	require.NoError(t, err)
	require.ErrorContains(t, compose.ScopeResources(&f, composeProject("/tmp/p/compose.yaml")), "too long")
}
