//go:build (darwin && arm64) || (windows && amd64)

package vm

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeSupervisor answers PUT /actions with status, recording what it was
// asked.
func fakeSupervisor(t *testing.T, status int) (string, <-chan string) {
	t.Helper()
	// os.MkdirTemp(""): t.TempDir carries the test's name, and a Unix
	// socket path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "sq")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "fc.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	asked := make(chan string, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action string `json:"action_type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method == http.MethodPut && r.URL.Path == "/actions" {
			asked <- body.Action
		}
		w.WriteHeader(status)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket, asked
}

func TestQuitSupervisorAsksForQuit(t *testing.T) {
	socket, asked := fakeSupervisor(t, http.StatusNoContent)
	require.True(t, quitSupervisor(socket))
	require.Equal(t, "Quit", <-asked)
}

// A Spark without the Quit action refuses it; the caller then ends the
// supervisor itself.
func TestQuitSupervisorRefusedByAnOlderSpark(t *testing.T) {
	socket, asked := fakeSupervisor(t, http.StatusBadRequest)
	require.False(t, quitSupervisor(socket))
	require.Equal(t, "Quit", <-asked)
	require.False(t, quitSupervisor(filepath.Join(t.TempDir(), "gone.sock")), "nobody answering is no quit either")
}
