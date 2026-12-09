package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// shortSocketDir keeps socket paths under the 104-byte limit of macOS.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "jds")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestDaemonDialStdio_RelaysBothWaysAndPassesOnTheEnd runs the command
// against a fake daemon that answers each line and closes the connection
// when the client's side ends: the relay must carry the bytes unchanged both
// ways, and end once standard input does.
func TestDaemonDialStdio_RelaysBothWaysAndPassesOnTheEnd(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "d.sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	sawEnd := make(chan struct{})
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		lines := bufio.NewScanner(conn)
		for lines.Scan() {
			_, _ = conn.Write([]byte("echo " + lines.Text() + "\n"))
		}
		close(sawEnd)
	}()

	root := rootWithDaemonGroup()
	var out bytes.Buffer
	root.SetIn(strings.NewReader("{\"id\":1}\n{\"id\":2}\n"))
	root.SetOut(&out)
	root.SetArgs([]string{"daemon", "dial-stdio", "--host", "unix://" + sock})
	done := make(chan error, 1)
	go func() { done <- root.Execute() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("dial-stdio did not end after standard input did")
	}
	select {
	case <-sawEnd:
	default:
		t.Fatal("the daemon never saw the client's end")
	}
	require.Equal(t, "echo {\"id\":1}\necho {\"id\":2}\n", out.String())
}

// TestDaemonDialStdio_EndsWhenTheDaemonCloses: a daemon that goes away ends
// the relay even though the client has not closed its input.
func TestDaemonDialStdio_EndsWhenTheDaemonCloses(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "d.sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("bye\n"))
		_ = conn.Close()
	}()
	in, keepOpen := io.Pipe()
	t.Cleanup(func() { _ = keepOpen.Close() })

	root := rootWithDaemonGroup()
	var out bytes.Buffer
	root.SetIn(in)
	root.SetOut(&out)
	root.SetArgs([]string{"daemon", "dial-stdio", "--host", "unix://" + sock})
	done := make(chan error, 1)
	go func() { done <- root.Execute() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("dial-stdio did not end when the daemon closed the connection")
	}
	require.Equal(t, "bye\n", out.String())
}

// TestDaemonDialStdio_NoDaemon fails with the missing socket named, and
// starts nothing: the caller decides whether a daemon should run.
func TestDaemonDialStdio_NoDaemon(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "none.sock")
	root := rootWithDaemonGroup()
	root.SetIn(strings.NewReader(""))
	root.SetOut(io.Discard)
	root.SetArgs([]string{"daemon", "dial-stdio", "--host", "unix://" + sock})
	err := root.Execute()
	require.ErrorContains(t, err, "daemon dial-stdio")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.False(t, needsDaemon(daemonSubcommand(t, "dial-stdio")), "dial-stdio must never start the daemon")
}

// rootWithDaemonGroup is the root command with the daemon group added where
// the CLI hides it (Linux, whose jerboad is a service), so the relay, which
// is the same code on every platform, is tested by the Linux CI too.
func rootWithDaemonGroup() *cobra.Command {
	root := newRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "daemon" {
			return root
		}
	}
	root.AddCommand(newDaemonCmd())
	return root
}
