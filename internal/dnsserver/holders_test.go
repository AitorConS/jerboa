//go:build linux || (darwin && arm64)

package dnsserver

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// procAddr formats addr the way /proc/net/{udp,tcp} shows it on this host.
func procAddr(t *testing.T, addr string) string {
	t.Helper()
	ap := netip.MustParseAddrPort(addr)
	b := ap.Addr().As4()
	return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(b[:]), ap.Port())
}

type sock struct {
	local, state, inode string
}

// fakeProc writes a /proc with the given socket tables and processes, each
// a pid with its socket inodes and command line.
func fakeProc(t *testing.T, udp, tcp []sock, procs map[int][]string, cmdlines map[int]string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "net"), 0o755))
	write := func(name string, socks []sock) {
		data := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
		for i, s := range socks {
			data += fmt.Sprintf("%4d: %s 00000000:0000 %s 00000000:00000000 00:00000000 00000000     0        0 %s 2 0000000000000000 0\n",
				i, procAddr(t, s.local), s.state, s.inode)
		}
		require.NoError(t, os.WriteFile(filepath.Join(root, "net", name), []byte(data), 0o644))
	}
	write("udp", udp)
	write("tcp", tcp)
	for pid, inodes := range procs {
		dir := filepath.Join(root, strconv.Itoa(pid))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "fd"), 0o755))
		require.NoError(t, os.Symlink("/dev/null", filepath.Join(dir, "fd", "0")))
		require.NoError(t, os.Symlink("pipe:[1]", filepath.Join(dir, "fd", "1")))
		for i, inode := range inodes {
			require.NoError(t, os.Symlink("socket:["+inode+"]", filepath.Join(dir, "fd", strconv.Itoa(3+i))))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte("comm\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdlines[pid]), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "self"), 0o755))
	return root
}

func TestHoldersNamesTheProcessesThatKeepTheAddress(t *testing.T) {
	udp := []sock{
		{"127.0.0.53:53", "07", "100"}, // systemd-resolved: another address
		{"10.53.0.53:53", "07", "101"}, // the leftover daemon
		{"10.53.0.53:5353", "07", "102"},
		{"10.53.0.5:53", "07", "103"},
	}
	tcp := []sock{
		{"10.53.0.53:53", "01", "200"}, // a connection, not a listener
		{"0.0.0.0:53", "0A", "201"},    // a wildcard listener also blocks the bind
		{"0.0.0.0:22", "0A", "202"},
	}
	procs := map[int][]string{
		50:  {"100"},
		101: {"101", "201"}, // both sockets of one process: listed once
		102: {"102", "103", "200", "202"},
	}
	cmdlines := map[int]string{
		50:  "/usr/lib/systemd/systemd-resolved\x00",
		101: "/work/dist/jerboad\x00--host\x00unix:///tmp/jb-e2e-1/d.sock\x00--auth-token=s3cret\x00",
		102: "",
	}
	got, err := holders(fakeProc(t, udp, tcp, procs, cmdlines), "10.53.0.53:53")
	require.NoError(t, err)
	require.Equal(t, []Holder{{PID: 101, Command: "/work/dist/jerboad"}}, got)
	require.Equal(t, "pid 101 (/work/dist/jerboad)", got[0].String())
}

func TestHoldersNeverShowArguments(t *testing.T) {
	// A daemon started with a deprecated token flag has the secret in argv.
	cmdlines := map[int]string{
		101: "jerboad\x00--auth-token\x00s3cret\x00--cluster-token=c1uster\x00",
		102: "", // a kernel thread or a zombie: its name
	}
	root := fakeProc(t, []sock{{"10.53.0.53:53", "07", "101"}, {"0.0.0.0:53", "07", "102"}}, nil,
		map[int][]string{101: {"101"}, 102: {"102"}}, cmdlines)
	got, err := holders(root, "10.53.0.53:53")
	require.NoError(t, err)
	require.ElementsMatch(t, []Holder{{PID: 101, Command: "jerboad"}, {PID: 102, Command: "comm"}}, got)
	for _, h := range got {
		require.NotContains(t, h.String(), "s3cret")
		require.NotContains(t, h.String(), "c1uster")
	}
}

func TestHoldersReportsASocketWithoutAVisibleProcess(t *testing.T) {
	// Another user's process, whose descriptors cannot be read.
	root := fakeProc(t, []sock{{"10.53.0.53:53", "07", "101"}}, nil, nil, nil)
	got, err := holders(root, "10.53.0.53:53")
	require.NoError(t, err)
	require.Equal(t, []Holder{{}}, got)
	require.Equal(t, "a process this user cannot inspect", got[0].String())
}

func TestHoldersFindsNothingOnAFreeAddress(t *testing.T) {
	root := fakeProc(t, []sock{{"127.0.0.53:53", "07", "100"}}, []sock{{"10.53.0.53:80", "0A", "101"}},
		map[int][]string{50: {"100"}, 51: {"101"}}, nil)
	got, err := holders(root, "10.53.0.53:53")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestHoldersRejectsWhatItCannotRead(t *testing.T) {
	_, err := holders(t.TempDir(), "10.53.0.53:53")
	require.Error(t, err, "no socket tables")
	for _, addr := range []string{"10.53.0.53", "[::1]:53", "host:53", ""} {
		_, err := holders(t.TempDir(), addr)
		require.Errorf(t, err, "address %q", addr)
	}
}

func TestParseProcAddrIgnoresMalformedEntries(t *testing.T) {
	for _, s := range []string{"", "0100007F", "0100007F:", "0100007:0035", "0100007G:0035", "0100007F:10000", "00000000000000000000000000000000:0035"} {
		_, ok := parseProcAddr(s)
		require.Falsef(t, ok, "%q", s)
	}
	ap, ok := parseProcAddr(procAddr(t, "10.53.0.53:53"))
	require.True(t, ok)
	require.Equal(t, "10.53.0.53:53", ap.String())
}

func TestHoldersFindsThisProcessOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	got, err := Holders(conn.LocalAddr().String())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, os.Getpid(), got[0].PID)
	require.NotEmpty(t, got[0].Command)
}
