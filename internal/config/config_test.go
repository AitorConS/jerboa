package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// setHome points os.UserHomeDir at a temp directory on both Unix and Windows so
// DefaultPath resolves into an isolated location.
func setHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	return dir
}

func TestDefaultEndpoint(t *testing.T) {
	setHome(t)
	ep := DefaultEndpoint()
	switch runtime.GOOS {
	case "windows", "darwin":
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		require.Equal(t, "unix://"+filepath.Join(home, ".jerboa", "jerboad.sock"), ep)
	default:
		require.Equal(t, "unix:///var/run/jerboad.sock", ep)
	}
}

func TestDefaultPath(t *testing.T) {
	setHome(t)
	p := DefaultPath()
	require.Contains(t, p, ".jerboa")
	require.Contains(t, filepath.Base(p), "config.toml")
}

func TestResolveEndpoint_OverrideWins(t *testing.T) {
	t.Setenv("JERBOA_HOST", "tcp://10.0.0.1:1234")
	require.Equal(t, "tcp://override:1", ResolveEndpoint("tcp://override:1"))
}

func TestResolveEndpoint_EnvVar(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_HOST", "tcp://env:7890")
	require.Equal(t, "tcp://env:7890", ResolveEndpoint(""))
}

func TestResolveEndpoint_ConfigFile(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_HOST", "")
	require.NoError(t, Save(DefaultPath(), &Config{Daemon: DaemonConfig{Endpoint: "tcp://file:7890"}}))
	require.Equal(t, "tcp://file:7890", ResolveEndpoint(""))
}

func TestResolveEndpoint_Default(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_HOST", "")
	require.Equal(t, DefaultEndpoint(), ResolveEndpoint(""))
}

func TestResolveToken_EnvWins(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_AUTH_TOKEN", "env-token")
	require.NoError(t, Save(DefaultPath(), &Config{Daemon: DaemonConfig{Token: "file-token"}}))
	require.Equal(t, "env-token", ResolveToken())
}

func TestResolveToken_ConfigFile(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_AUTH_TOKEN", "")
	require.NoError(t, Save(DefaultPath(), &Config{Daemon: DaemonConfig{Token: "file-token"}}))
	require.Equal(t, "file-token", ResolveToken())
}

func TestResolveToken_Empty(t *testing.T) {
	setHome(t)
	t.Setenv("JERBOA_AUTH_TOKEN", "")
	require.Empty(t, ResolveToken())
}

func TestLoad_MissingFileReturnsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "does-not-exist.toml"))
	require.NoError(t, err)
	require.Equal(t, &Config{}, cfg)
}

func TestLoad_InvalidTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.toml")
	require.NoError(t, os.WriteFile(path, []byte("this is = = not valid toml ["), 0o600))
	_, err := Load(path)
	require.Error(t, err)
}

func TestSaveLoad_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.toml")
	want := &Config{
		Daemon: DaemonConfig{
			Endpoint:    "tcp://127.0.0.1:7890",
			JerboadPath: "/usr/local/bin/jerboad",
			Token:       "secret",
		},
	}
	require.NoError(t, Save(path, want))

	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, want.Daemon, got.Daemon)
}

func TestSaveTightensExistingPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not portable on Windows")
	}
	dir := filepath.Join(t.TempDir(), "sub")
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(path, []byte("hypervisor = \"qemu\"\n"), 0o644))

	require.NoError(t, Save(path, &Config{Daemon: DaemonConfig{Token: "secret"}}))

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
}

// Spark is the only hypervisor: a config that still chooses one (written
// when there was a choice) loads, and the choice is gone once it is saved.
func TestLoad_IgnoresTheHypervisorChoiceOfEarlierReleases(t *testing.T) {
	for _, content := range []string{"hypervisor = \"qemu\"\n", "hypervisor = \"firecracker\"\n[daemon]\ntoken = 'kept'\n"} {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		cfg, err := Load(path)
		require.NoError(t, err, content)
		require.NoError(t, Save(path, cfg))
		saved, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotContains(t, string(saved), "hypervisor", content)
		if strings.Contains(content, "kept") {
			require.Equal(t, "kept", cfg.Daemon.Token)
		}
	}
}

// The Windows daemon runs only natively now: a config that still chooses the
// WSL2 distro or names one (written by an earlier release) loads, the WSL
// choices are gone once it is saved, and the settings that still mean
// something are kept.
func TestLoad_IgnoresTheWSLSettingsOfEarlierReleases(t *testing.T) {
	content := "[daemon]\nbackend = 'wsl'\ndistro = 'jerboa'\nuser = 'root'\nsudo = true\ntoken = 'kept'\nendpoint = 'unix:///tmp/kept.sock'\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "kept", cfg.Daemon.Token)
	require.Equal(t, "unix:///tmp/kept.sock", cfg.Daemon.Endpoint)

	require.NoError(t, Save(path, cfg))
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, gone := range []string{"backend", "distro", "user", "sudo", "wsl"} {
		require.NotContains(t, string(saved), gone)
	}
	again, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, cfg.Daemon, again.Daemon)
}

// TestSave_OmitsEmptyDaemonTable is the F-002 regression: saving a config must
// not materialize a [daemon] table full of blank endpoint/token strings (which
// read as "explicitly set to empty" and could shadow the real rendezvous).
func TestSave_OmitsEmptyDaemonTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, Save(path, &Config{}))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	got := string(data)
	require.NotContains(t, got, "[daemon]")
	require.NotContains(t, got, "endpoint")
	require.NotContains(t, got, "token")
}

// TestSave_PreservesNonEmptyDaemonFields confirms omitempty drops only blank
// fields: a real token round-trips, while its empty siblings are not written.
func TestSave_PreservesNonEmptyDaemonFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := &Config{}
	cfg.Daemon.Token = "s3cret"
	require.NoError(t, Save(path, cfg))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	got := string(data)
	require.Contains(t, got, "token = 's3cret'")
	require.NotContains(t, got, "endpoint")

	reloaded, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "s3cret", reloaded.Daemon.Token)
}

func TestResolveToken_SessionTokenStaysOutOfTheEnvironment(t *testing.T) {
	t.Setenv("JERBOA_AUTH_TOKEN", "")
	t.Setenv("HOME", t.TempDir())
	SetSessionToken("session-secret")
	t.Cleanup(func() { SetSessionToken("") })
	require.Equal(t, "session-secret", ResolveToken())
	require.Empty(t, os.Getenv("JERBOA_AUTH_TOKEN"))
}
