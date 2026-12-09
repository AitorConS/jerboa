package daemonfile

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// stubDaemon starts a minimal JSON-RPC server answering Daemon.Version, so the
// health check can be exercised without a real daemon.
func stubDaemon(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test listener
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

func TestSaveLoad_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "daemon.json")
	require.NoError(t, Save(path, "tok", "tcp://127.0.0.1:7890"))

	tok, ep, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "tok", tok)
	require.Equal(t, "tcp://127.0.0.1:7890", ep)
}

// The file is read by the client of the previous release too: its fields
// and their names are pinned here, and an empty endpoint is left out.
func TestSave_Format(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, Save(path, "tok", "tcp://127.0.0.1:7890"))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"token":"tok","endpoint":"tcp://127.0.0.1:7890"}`, string(data))

	require.NoError(t, Save(path, "tok", ""))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"token":"tok"}`, string(data))
}

func TestLoad_Missing(t *testing.T) {
	tok, ep, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	require.NoError(t, err)
	require.Empty(t, tok)
	require.Empty(t, ep)
}

func TestLoadOrCreateToken_FileMode(t *testing.T) {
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
