//go:build !windows

package daemonfile

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/durable/durabletest"
)

// These tests cover what goes wrong around the daemon rendezvous: what
// answers on the endpoint is not a healthy daemon, and the file holding the
// daemon's token is damaged or cannot be written.

// serveOnce accepts connections and hands each to handle.
func serveOnce(t *testing.T, handle func(net.Conn)) string {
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
				handle(conn)
			}()
		}
	}()
	return "tcp://" + ln.Addr().String()
}

// Something listens on the endpoint but is not a daemon that answers. It
// must not count as healthy, or the CLI would skip starting the real one.
func TestFaults_UnhealthyListeners(t *testing.T) {
	readLine := func(conn net.Conn) { _, _ = conn.Read(make([]byte, 4096)) }
	listeners := map[string]func(net.Conn){
		"closes at once":  func(net.Conn) {},
		"closes mid-word": func(c net.Conn) { readLine(c); _, _ = c.Write([]byte(`{"jsonrpc":"2.0","id":1,"resu`)) },
		"speaks http":     func(c net.Conn) { readLine(c); _, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n")) },
		"answers an error": func(c net.Conn) {
			readLine(c)
			_, _ = c.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"authentication required"}}` + "\n"))
		},
	}
	for name, handle := range listeners {
		t.Run(name, func(t *testing.T) {
			endpoint := serveOnce(t, handle)
			assert.False(t, Healthy(context.Background(), endpoint, ""))
			assert.False(t, Healthy(context.Background(), endpoint, "some-token-0123456789abcdef"))
		})
	}
	for _, endpoint := range []string{"", "http://127.0.0.1:1", "tcp://", "tcp://127.0.0.1:notaport", "unix:///nonexistent/dir/d.sock"} {
		assert.False(t, Healthy(context.Background(), endpoint, ""), "endpoint %q", endpoint)
	}
}

// --- the daemon rendezvous file ---

// A damaged daemon.json is an error that names the file. It is not taken for
// "no token yet": generating a new token would lock the client out of the
// daemon that is running with the old one.
func TestFaults_DamagedDaemonFile(t *testing.T) {
	contents := map[string]string{
		"truncated":  `{"token":"abc`,
		"empty":      ``,
		"garbage":    "\x00\x01\x02",
		"wrong type": `{"token":["a"],"endpoint":7}`,
		"array":      `["token"]`,
	}
	for name, content := range contents {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.json")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

			token, endpoint, err := Load(path)
			require.ErrorContains(t, err, path)
			assert.Empty(t, token)
			assert.Empty(t, endpoint)

			token, err = LoadOrCreateToken(path)
			require.ErrorContains(t, err, path)
			assert.Empty(t, token)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(data), "a damaged file was overwritten")
		})
	}
}

func TestFaults_UnreadableDaemonFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	path := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, Save(path, "the-token", "tcp://10.0.0.1:7890"))
	require.NoError(t, os.Chmod(path, 0o000))

	_, _, err := Load(path)
	require.ErrorContains(t, err, path)
	_, err = LoadOrCreateToken(path)
	require.Error(t, err, "an unreadable token file was replaced by a new token")

	require.NoError(t, os.Chmod(path, 0o600))
	token, endpoint, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "the-token", token)
	assert.Equal(t, "tcp://10.0.0.1:7890", endpoint)
}

// A file without a token (written by hand, or by an older version) gets one,
// and the token then stays the same on every later call.
func TestFaults_DaemonFileWithoutToken(t *testing.T) {
	for name, content := range map[string]string{"empty object": `{}`, "empty token": `{"token":""}`, "null": `null`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.json")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			token, err := LoadOrCreateToken(path)
			require.NoError(t, err)
			assert.Len(t, token, 64)
			again, err := LoadOrCreateToken(path)
			require.NoError(t, err)
			assert.Equal(t, token, again)
		})
	}
	t.Run("tokens differ between machines", func(t *testing.T) {
		a, err := LoadOrCreateToken(filepath.Join(t.TempDir(), "daemon.json"))
		require.NoError(t, err)
		b, err := LoadOrCreateToken(filepath.Join(t.TempDir(), "daemon.json"))
		require.NoError(t, err)
		assert.NotEqual(t, a, b)
	})
}

func TestFaults_DaemonFileDirectoryUnusable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	path := filepath.Join(blocker, ".jerboa", "daemon.json")

	require.ErrorContains(t, Save(path, "t", "e"), "daemonfile:")
	token, err := LoadOrCreateToken(path)
	require.Error(t, err)
	assert.Empty(t, token, "a token that could not be stored must not be handed out: the next run would generate another")
}

// The disk fills up, errors, or the process dies while the rendezvous file
// is written. The file must then hold the old token or the new one, whole;
// never half of one, and never nothing.
func TestFaults_SaveDaemonFileFailures(t *testing.T) {
	for _, f := range durabletest.Failures() {
		t.Run(f.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".jerboa", "daemon.json")
			require.NoError(t, Save(path, "old-token", "tcp://10.0.0.1:7890"))

			inj := durabletest.Inject(t, f, 0, nil)
			err := Save(path, "new-token", "tcp://10.0.0.2:7890")
			require.True(t, inj.Fired())
			durable.SetFault(nil)

			token, endpoint, lerr := Load(path)
			require.NoError(t, lerr, "a failed save left a rendezvous file that does not parse")
			if err != nil && f.Step != durable.StepSyncDir {
				assert.Equal(t, "old-token", token)
				assert.Equal(t, "tcp://10.0.0.1:7890", endpoint)
			} else {
				assert.Equal(t, "new-token", token)
				assert.Equal(t, "tcp://10.0.0.2:7890", endpoint)
			}
			if !f.Crash() {
				entries, rerr := os.ReadDir(filepath.Dir(path))
				require.NoError(t, rerr)
				assert.Len(t, entries, 1, "a failed write left temporary files behind")
			}
		})
	}
}

// The first token cannot be stored. The caller gets an error, not a token
// that only this process knows; the next attempt starts clean and succeeds.
func TestFaults_FirstTokenWriteFails(t *testing.T) {
	for _, f := range durabletest.Failures() {
		if f.Step == durable.StepSyncDir && !f.Crash() {
			continue // the file is in place; only the directory sync was lost
		}
		t.Run(f.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".jerboa", "daemon.json")
			inj := durabletest.Inject(t, f, 0, nil)
			token, err := LoadOrCreateToken(path)
			require.True(t, inj.Fired())
			durable.SetFault(nil)
			require.Error(t, err)
			assert.Empty(t, token)
			if !f.Crash() {
				require.NotErrorIs(t, err, durable.ErrCrash)
			}

			next, err := LoadOrCreateToken(path)
			require.NoError(t, err, "a failed first write must not block the next one")
			stored, _, err := Load(path)
			require.NoError(t, err)
			assert.Equal(t, next, stored)
		})
	}
}
