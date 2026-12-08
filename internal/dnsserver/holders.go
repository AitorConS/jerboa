//go:build linux || (darwin && arm64) || (windows && amd64)

package dnsserver

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Holder is a process with a socket that keeps an address from being bound.
type Holder struct {
	// PID is 0 when the socket was found but not its process: the caller
	// may not read the descriptors of another user's processes.
	PID int
	// Command is the process's executable (argv[0]), or its name.
	Command string
}

func (h Holder) String() string {
	if h.PID == 0 {
		return "a process this user cannot inspect"
	}
	return fmt.Sprintf("pid %d (%s)", h.PID, h.Command)
}

// Holders returns the processes whose UDP socket, or listening TCP socket, is
// bound to the IPv4 address addr ("ip:port") or to the wildcard address on
// its port: what makes binding addr fail with "address already in use". It
// reads /proc, so it finds them on Linux only. It is meant for the error path:
// it reads the descriptors of every process.
func Holders(addr string) ([]Holder, error) {
	return holders("/proc", addr)
}

// maxCommand bounds an executable path kept for a log line.
const maxCommand = 256

func holders(proc, addr string) ([]Holder, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().Is4() {
		return nil, fmt.Errorf("holders: %q is not an IPv4 address and port", addr)
	}
	inodes := map[string]bool{}
	for _, table := range []struct {
		file   string
		listen string // state that counts; "" for any
	}{{"udp", ""}, {"tcp", "0A"}} {
		data, err := os.ReadFile(filepath.Join(proc, "net", table.file))
		if err != nil {
			return nil, fmt.Errorf("holders: %w", err)
		}
		for _, inode := range boundInodes(data, ap, table.listen) {
			inodes[inode] = true
		}
	}
	if len(inodes) == 0 {
		return nil, nil
	}
	found := map[string]bool{}
	var out []Holder
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("holders: %w", err)
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, e.Name(), "fd"))
		if err != nil {
			continue // exited, or not ours to read
		}
		holds := false
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(proc, e.Name(), "fd", fd.Name()))
			if err != nil {
				continue
			}
			inode, ok := strings.CutPrefix(link, "socket:[")
			inode, ok2 := strings.CutSuffix(inode, "]")
			if ok && ok2 && inodes[inode] {
				found[inode] = true
				holds = true
			}
		}
		if holds {
			out = append(out, Holder{PID: pid, Command: command(proc, e.Name())})
		}
	}
	if len(found) < len(inodes) {
		out = append(out, Holder{})
	}
	return out, nil
}

// boundInodes returns the inodes of the sockets of a /proc/net/{udp,tcp}
// table bound to ap or to 0.0.0.0 on its port, in state listen when set.
func boundInodes(table []byte, ap netip.AddrPort, listen string) []string {
	var out []string
	lines := strings.Split(string(table), "\n")
	for _, line := range lines[min(1, len(lines)):] { // the first line is the header
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		local, ok := parseProcAddr(f[1])
		if !ok || local.Port() != ap.Port() {
			continue
		}
		if local.Addr() != ap.Addr() && !local.Addr().IsUnspecified() {
			continue
		}
		if listen != "" && f[3] != listen {
			continue
		}
		out = append(out, f[9])
	}
	return out
}

// parseProcAddr parses an IPv4 "AABBCCDD:PPPP" of /proc/net: the address is
// the 32-bit word in the host's byte order, the port is big-endian hex.
func parseProcAddr(s string) (netip.AddrPort, bool) {
	ip, port, ok := strings.Cut(s, ":")
	if !ok || len(ip) != 8 {
		return netip.AddrPort{}, false
	}
	raw, err := hex.DecodeString(ip)
	if err != nil {
		return netip.AddrPort{}, false
	}
	p, err := strconv.ParseUint(port, 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], binary.BigEndian.Uint32(raw))
	return netip.AddrPortFrom(netip.AddrFrom4(b), uint16(p)), true
}

// command is a process's executable as it was started (argv[0]), or its
// name. Never the rest of the command line: a daemon started with the
// deprecated --auth-token and similar flags carries a secret there, and this
// ends up in logs.
func command(proc, pid string) string {
	data, err := os.ReadFile(filepath.Join(proc, pid, "cmdline"))
	if err == nil {
		if argv0, _, _ := bytes.Cut(data, []byte{0}); len(argv0) > 0 {
			s := string(argv0)
			if len(s) > maxCommand {
				s = s[:maxCommand] + "..."
			}
			return s
		}
	}
	comm, err := os.ReadFile(filepath.Join(proc, pid, "comm"))
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(comm))
}
