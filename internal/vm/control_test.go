//go:build linux || (darwin && arm64)

package vm

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func frame(typ byte, body []byte) []byte {
	var b bytes.Buffer
	if err := writeControlFrame(&b, typ, body); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func helloBody(version uint16, features uint32, kernel string) []byte {
	w := ctlWriter{}
	w.u16(version)
	w.u32(features)
	w.str(kernel)
	return w.b
}

// The bytes of a CONFIG, field by field as contract/control.md lists them,
// so the daemon and the kernel's parser (jk-core control.rs) agree.
func TestEncodeControlConfig(t *testing.T) {
	now := time.Unix(1, 2)
	body, err := encodeControlConfig(ctlFeatureSignal|1<<7, now, controlConfig{
		Hostname: "h",
		Env:      []string{"A=b=c"},
		Nets:     []controlNet{{MAC: [6]byte{1, 2, 3, 4, 5, 6}, Prefix: 24, Addr: [4]byte{10, 0, 0, 2}, Gateway: [4]byte{10, 0, 0, 1}, MTU: 1500}},
		Mounts:   []controlMount{{Kind: 0, ReadOnly: true, Slot: 0, Label: "data", Path: "/d"}},
		DNS:      []string{"10.0.0.1"},
	})
	require.NoError(t, err)
	want := []byte{
		1, 0, // version
		1, 0, 0, 0, // features: SIGNAL only, the unknown bit is dropped
	}
	want = binary.LittleEndian.AppendUint64(want, uint64(now.UnixNano()))
	want = append(want, 1, 0, 'h')
	want = append(want, 1, 0, 1, 0, 'A', 3, 0, 'b', '=', 'c')
	want = append(want, 1, 0, 1, 2, 3, 4, 5, 6, 24, 10, 0, 0, 2, 10, 0, 0, 1, 0xdc, 0x05)
	want = append(want, 1, 0, 0, 1, 0, 4, 0, 'd', 'a', 't', 'a', 2, 0, '/', 'd')
	want = append(want, 1, 0, 8, 0, '1', '0', '.', '0', '.', '0', '.', '1')
	require.Equal(t, want, body)

	_, err = encodeControlConfig(0, now, controlConfig{Env: []string{"=x"}})
	require.Error(t, err, "an entry without a name")
	_, err = encodeControlConfig(0, now, controlConfig{Hostname: strings.Repeat("h", 1<<16)})
	require.Error(t, err)
}

func TestReadControlFrame(t *testing.T) {
	typ, body, err := readControlFrame(bytes.NewReader(frame(ctlExit, []byte{3, 0, 0, 0})))
	require.NoError(t, err)
	require.Equal(t, byte(ctlExit), typ)
	require.Equal(t, []byte{3, 0, 0, 0}, body)

	for name, in := range map[string][]byte{
		"zero length": {0, 0, 0, 0},
		"too long":    binary.LittleEndian.AppendUint32(nil, ctlMaxFrame+1),
	} {
		_, _, err := readControlFrame(bytes.NewReader(in))
		require.ErrorIs(t, err, errControlProtocol, name)
	}
	_, _, err = readControlFrame(bytes.NewReader([]byte{5, 0, 0, 0, 1}))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "a frame cut short")
}

func TestParseControlHello(t *testing.T) {
	h, err := parseControlHello(helloBody(1, 3, "jerboa 0.1"))
	require.NoError(t, err)
	require.Equal(t, controlHello{Version: 1, Features: 3, Kernel: "jerboa 0.1"}, h)
	for name, body := range map[string][]byte{
		"version 0":  helloBody(0, 0, ""),
		"short":      {1, 0, 0},
		"left over":  append(helloBody(1, 0, ""), 9),
		"not utf8":   helloBody(1, 0, "\xff"),
		"long label": {1, 0, 0, 0, 0, 0, 9, 0, 'a'},
	} {
		_, err := parseControlHello(body)
		require.ErrorIs(t, err, errControlProtocol, name)
	}
}

// guest is the guest's end of a channel the host listens on.
type guest struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
}

func newControl(t *testing.T, cfg controlConfig) (*controlHost, *guest, *syncBuffer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ctl")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	log := &syncBuffer{}
	h, err := listenControl(filepath.Join(dir, "c"), "vm", cfg, log)
	require.NoError(t, err)
	t.Cleanup(h.Close)
	conn, err := net.Dial("unix", filepath.Join(dir, "c"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return h, &guest{t: t, conn: conn, r: bufio.NewReader(conn)}, log
}

func (g *guest) send(typ byte, body []byte) {
	_, err := g.conn.Write(frame(typ, body))
	require.NoError(g.t, err)
}

func (g *guest) next() (byte, []byte) {
	_ = g.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	typ, body, err := readControlFrame(g.r)
	require.NoError(g.t, err)
	return typ, body
}

// closed waits for the host to close the channel.
func (g *guest) closed() {
	_ = g.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := g.r.ReadByte()
	require.ErrorIs(g.t, err, io.EOF)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The sequence of the contract: HELLO gets CONFIG; a stop asked before
// HELLO follows CONFIG, and again after a second HELLO until it is
// acknowledged; the guest's LOG reaches the VM's log; EXIT gives the
// program's status.
func TestControlHostSession(t *testing.T) {
	h, g, log := newControl(t, controlConfig{Env: []string{"A=b"}})
	require.True(t, h.Shutdown(3*time.Second, 15))
	require.True(t, h.Shutdown(time.Hour, 9), "a second request changes nothing")
	require.False(t, h.Signal(10), "no SIGNAL before the guest says it takes it")

	g.send(ctlHello, helloBody(1, ctlFeatureSignal, "jerboa"))
	typ, body := g.next()
	require.Equal(t, byte(ctlConfig), typ)
	require.Equal(t, []byte{1, 0, 1, 0, 0, 0}, body[:6])
	typ, body = g.next()
	require.Equal(t, byte(ctlShutdown), typ)
	require.Equal(t, []byte{1, 0, 0, 0, 0, 0, 0, 0, 0xb8, 0x0b, 0, 0, 15}, body)

	// The driver started again: CONFIG and the stop once more.
	g.send(ctlHello, helloBody(1, ctlFeatureSignal, "jerboa"))
	typ, _ = g.next()
	require.Equal(t, byte(ctlConfig), typ)
	typ, _ = g.next()
	require.Equal(t, byte(ctlShutdown), typ)
	g.send(ctlShutdownAck, binary.LittleEndian.AppendUint64(nil, 1))

	require.True(t, h.Signal(10))
	typ, body = g.next()
	require.Equal(t, []byte{10}, body)
	require.Equal(t, byte(ctlSignal), typ)

	w := ctlWriter{}
	w.u8(4)
	w.str("no such system call: 33")
	g.send(ctlLog, w.b)
	g.send(ctlReady, nil)
	g.send(0x9f, []byte("an optional message this host does not know"))
	_, ok := h.ExitCode()
	require.False(t, ok)
	g.send(ctlExit, binary.LittleEndian.AppendUint32(nil, uint32(0xffffff85)))
	select {
	case <-h.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("EXIT not seen")
	}
	code, ok := h.ExitCode()
	require.True(t, ok)
	require.Equal(t, -123, code)
	require.Contains(t, log.String(), "guest: <4> no such system call: 33\n")
}

// What breaks the protocol closes the channel and nothing else: the
// host's methods then say so.
func TestControlHostProtocolErrors(t *testing.T) {
	for name, frames := range map[string][][]byte{
		"before HELLO":        {frame(ctlReady, nil)},
		"HELLO of version 0":  {frame(ctlHello, helloBody(0, 0, ""))},
		"unknown type":        {frame(ctlHello, helloBody(1, 0, "")), frame(0x20, nil)},
		"ack never asked for": {frame(ctlHello, helloBody(1, 0, "")), frame(ctlShutdownAck, make([]byte, 8))},
		"short EXIT":          {frame(ctlHello, helloBody(1, 0, "")), frame(ctlExit, []byte{1})},
		"huge frame":          {binary.LittleEndian.AppendUint32(nil, 1<<31)},
	} {
		t.Run(name, func(t *testing.T) {
			h, g, _ := newControl(t, controlConfig{})
			for _, f := range frames {
				_, _ = g.conn.Write(f)
			}
			if name != "before HELLO" && name != "HELLO of version 0" && name != "huge frame" {
				typ, _ := g.next()
				require.Equal(t, byte(ctlConfig), typ)
			}
			g.closed()
			require.Eventually(t, func() bool { return !h.Shutdown(time.Second, 15) }, 5*time.Second, 10*time.Millisecond)
			_, ok := h.ExitCode()
			require.False(t, ok)
		})
	}
}

// FuzzControlHost feeds the host what a guest could send: it must not
// panic, and must not allocate past the frame limit.
func FuzzControlHost(f *testing.F) {
	f.Add(frame(ctlHello, helloBody(1, 1, "jerboa")))
	f.Add(append(frame(ctlHello, helloBody(1, 3, "k")), frame(ctlExit, []byte{0, 0, 0, 0})...))
	f.Add(append(frame(ctlHello, helloBody(1, 0, "")), frame(ctlLog, []byte{3, 2, 0, 'h', 'i'})...))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 1})
	f.Fuzz(func(t *testing.T, in []byte) {
		host, guestEnd := net.Pipe()
		defer func() { _ = host.Close(); _ = guestEnd.Close() }()
		go func() { _, _ = io.Copy(io.Discard, guestEnd) }()
		h := &controlHost{cfg: controlConfig{Env: []string{"A=b"}}, log: io.Discard, conn: host, exited: make(chan struct{})}
		_ = h.read(bytes.NewReader(in))
	})
}
