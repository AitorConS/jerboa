package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWindowsBackendIsNativeUnlessWSLIsChosen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("JERBOA_DAEMON_BACKEND", "")
	require.False(t, WindowsWSL())

	require.NoError(t, os.MkdirAll(filepath.Dir(DefaultPath()), 0o700))
	require.NoError(t, Save(DefaultPath(), &Config{Daemon: DaemonConfig{Backend: BackendWSL}}))
	require.True(t, WindowsWSL())

	// The environment wins over the file, both ways.
	t.Setenv("JERBOA_DAEMON_BACKEND", "native")
	require.False(t, WindowsWSL())
	t.Setenv("JERBOA_DAEMON_BACKEND", "WSL")
	require.True(t, WindowsWSL())
}

func TestDefaultEndpointOnWindowsFollowsTheBackend(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the Windows default endpoint")
	}
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("JERBOA_DAEMON_BACKEND", "native")
	got := DefaultEndpoint()
	require.True(t, strings.HasPrefix(got, "unix://"), got)
	require.Equal(t, filepath.Join(home, ".jerboa", "jerboad.sock"), strings.TrimPrefix(got, "unix://"))
	t.Setenv("JERBOA_DAEMON_BACKEND", "wsl")
	require.Equal(t, "tcp://127.0.0.1:7890", DefaultEndpoint())
}
