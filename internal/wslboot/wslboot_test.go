package wslboot

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// stubDaemon starts a minimal JSON-RPC server answering Daemon.Version, so the
// health-check path can be exercised without a real daemon.
func stubDaemon(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				dec := json.NewDecoder(conn)
				enc := json.NewEncoder(conn)
				for {
					var req api.Request
					if err := dec.Decode(&req); err != nil {
						return
					}
					resp := api.Response{JSONRPC: "2.0", ID: req.ID}
					if req.Method == "Daemon.Version" {
						resp.Result = json.RawMessage(`{"version":"v1"}`)
					}
					_ = enc.Encode(resp)
				}
			}()
		}
	}()
	return "tcp://" + ln.Addr().String()
}

func TestHealthy_TCPStub(t *testing.T) {
	require.True(t, Healthy(context.Background(), stubDaemon(t), ""))
	require.False(t, Healthy(context.Background(), "tcp://127.0.0.1:1", ""))
}

func TestEnsureDaemon_AlreadyHealthy(t *testing.T) {
	require.NoError(t, EnsureDaemon(context.Background(), Config{Endpoint: stubDaemon(t)}))
}

func TestOpenLaunchLog(t *testing.T) {
	// os.UserHomeDir reads USERPROFILE on Windows and HOME elsewhere; set both
	// so the test isolates the home dir on every platform.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f, err := openLaunchLog()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.FileExists(t, filepath.Join(home, ".jerboa", "jerboad-wsl.log"))
}

func TestWaitHealthy_Timeout(t *testing.T) {
	err := WaitHealthy(context.Background(), Config{
		Endpoint:      "tcp://127.0.0.1:1",
		HealthTimeout: 200 * time.Millisecond,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not become reachable")
}

func TestLoadOrCreateToken_GeneratesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "daemon.json")

	tok1, err := LoadOrCreateToken(path)
	require.NoError(t, err)
	require.Len(t, tok1, 64) // 32 random bytes, hex-encoded

	require.FileExists(t, path)

	tok2, err := LoadOrCreateToken(path)
	require.NoError(t, err)
	require.Equal(t, tok1, tok2, "token must be stable across calls")
}

func TestBuildLaunchArgs_TokenAndDistro(t *testing.T) {
	args, env := buildLaunchArgs(Config{
		Endpoint:    "tcp://127.0.0.1:7890",
		Distro:      "Ubuntu",
		Token:       "abc123",
		JerboadPath: "jerboad",
	}, "/mnt/c/Users/u/.jerboa/jerboad-wsl.log")

	require.Equal(t, []string{
		"-d", "Ubuntu", "--", "bash", "-c",
		"setsid 'jerboad' --host 'tcp://127.0.0.1:7890'" +
			" < /dev/null >> '/mnt/c/Users/u/.jerboa/jerboad-wsl.log' 2>&1 & sleep 0.5",
	}, args)
	require.True(t, slices.Contains(env, "JERBOA_AUTH_TOKEN=abc123"))
	require.True(t, slices.Contains(env, "WSLENV=JERBOA_AUTH_TOKEN/u"))
}

func TestBuildLaunchArgs_NoTokenNoDistro(t *testing.T) {
	args, env := buildLaunchArgs(Config{Endpoint: "tcp://127.0.0.1:7890", JerboadPath: "/usr/local/bin/jerboad"}, "/dev/null")

	require.Equal(t, []string{
		"--", "bash", "-c",
		"setsid '/usr/local/bin/jerboad' --host 'tcp://127.0.0.1:7890' < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
	// With no token, buildLaunchArgs must not add anything beyond the inherited
	// process environment (no JERBOA_AUTH_TOKEN / WSLENV injection).
	require.Equal(t, os.Environ(), env)
}

func TestBuildLaunchArgs_Sudo(t *testing.T) {
	args, env := buildLaunchArgs(Config{
		Endpoint: "tcp://127.0.0.1:7890",
		Token:    "secret",
		Sudo:     true,
	}, "/dev/null")

	require.Equal(t, []string{
		"--", "bash", "-c",
		"setsid sudo --preserve-env=JERBOA_AUTH_TOKEN 'jerboad' --host 'tcp://127.0.0.1:7890'" +
			" < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
	require.True(t, slices.Contains(env, "JERBOA_AUTH_TOKEN=secret"))
}

func TestBuildLaunchArgs_SudoNoToken(t *testing.T) {
	args, _ := buildLaunchArgs(Config{Endpoint: "tcp://127.0.0.1:7890", Sudo: true}, "/dev/null")
	// Without a token there is nothing to preserve across sudo.
	require.Equal(t, []string{
		"--", "bash", "-c",
		"setsid sudo 'jerboad' --host 'tcp://127.0.0.1:7890' < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
}

func TestBuildLaunchArgs_DedicatedDistro(t *testing.T) {
	args, _ := buildLaunchArgs(Config{
		Endpoint:       "tcp://127.0.0.1:7890",
		ListenEndpoint: "tcp://0.0.0.0:7890",
		Distro:         "jerboa",
		User:           "root",
	}, "/dev/null")

	// -u selects the user, and the daemon binds the listen endpoint (0.0.0.0)
	// while the client keeps dialing loopback.
	require.Equal(t, []string{
		"-d", "jerboa", "-u", "root", "--", "bash", "-c",
		"setsid 'jerboad' --host 'tcp://0.0.0.0:7890'" +
			" < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
}

func TestShQuote(t *testing.T) {
	require.Equal(t, "'plain'", shQuote("plain"))
	require.Equal(t, `'it'\''s'`, shQuote("it's"))
}

func TestToWSLPath(t *testing.T) {
	require.Equal(t, "/mnt/c/Users/foo/.jerboa/j.log", toWSLPath(`C:\Users\foo\.jerboa\j.log`))
	require.Equal(t, "/mnt/d/x", toWSLPath(`D:/x`))
	require.Equal(t, "/home/foo/j.log", toWSLPath("/home/foo/j.log"))
}

func TestSaveLoadDaemonFile_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "daemon.json")
	require.NoError(t, SaveDaemonFile(path, "tok", "tcp://127.0.0.1:7890"))

	tok, ep, err := LoadDaemonFile(path)
	require.NoError(t, err)
	require.Equal(t, "tok", tok)
	require.Equal(t, "tcp://127.0.0.1:7890", ep)
}

func TestLoadDaemonFile_Missing(t *testing.T) {
	tok, ep, err := LoadDaemonFile(filepath.Join(t.TempDir(), "absent.json"))
	require.NoError(t, err)
	require.Empty(t, tok)
	require.Empty(t, ep)
}

func TestLoadOrCreateToken_FileModeUnix(t *testing.T) {
	if os.Getenv("SKIP_PERM") != "" {
		t.Skip()
	}
	path := filepath.Join(t.TempDir(), "daemon.json")
	_, err := LoadOrCreateToken(path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	// On Windows the Unix permission bits are not enforced; only assert on Unix.
	if os.PathSeparator == '/' {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

// TestBuildLaunchArgs_Observability is the F-022 regression: observability flags
// must be forwarded to jerboad (in a stable order) so the managed daemon serves
// metrics/UI/traces and structured logs — previously impossible via the CLI.
func TestBuildLaunchArgs_Observability(t *testing.T) {
	args, _ := buildLaunchArgs(Config{
		Endpoint:    "tcp://127.0.0.1:7890",
		JerboadPath: "jerboad",
		Observability: Observability{
			MetricsAddr: ":9090",
			UIAddr:      ":8080",
			TraceAddr:   "otel:4317",
			LogFormat:   "json",
		},
	}, "/dev/null")

	require.Equal(t, []string{
		"--", "bash", "-c",
		"setsid 'jerboad' --host 'tcp://127.0.0.1:7890'" +
			" --metrics-addr ':9090' --ui-addr ':8080' --trace-addr 'otel:4317' --log-format 'json'" +
			" < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
}

// TestBuildLaunchArgs_ObservabilityOmitsEmpty confirms unset observability fields
// add nothing, so the daemon keeps its own defaults.
func TestBuildLaunchArgs_ObservabilityOmitsEmpty(t *testing.T) {
	args, _ := buildLaunchArgs(Config{
		Endpoint:      "tcp://127.0.0.1:7890",
		JerboadPath:   "jerboad",
		Observability: Observability{MetricsAddr: ":9090"},
	}, "/dev/null")

	require.Equal(t, []string{
		"--", "bash", "-c",
		"setsid 'jerboad' --host 'tcp://127.0.0.1:7890' --metrics-addr ':9090'" +
			" < /dev/null >> '/dev/null' 2>&1 & sleep 0.5",
	}, args)
}

// TestRotateIfLarge is the F-011 regression: the launch log is rotated once it
// exceeds the cap, so it cannot grow without bound across restarts/reinstalls.
func TestRotateIfLarge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jerboad-wsl.log")
	require.NoError(t, os.WriteFile(path, make([]byte, 100), 0o600))

	// Under the cap: left in place, no .old generation.
	rotateIfLarge(path, 1000)
	require.FileExists(t, path)
	require.NoFileExists(t, path+".old")

	// Over the cap: rotated to .old, a fresh log will be created by the opener.
	rotateIfLarge(path, 50)
	require.NoFileExists(t, path)
	require.FileExists(t, path+".old")
}
