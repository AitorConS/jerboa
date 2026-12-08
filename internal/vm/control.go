//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// The control channel of the Rust kernel (contract/control.md, v1): one
// virtio-console in PCI slot 1 that carries, as frames, the configuration
// the guest starts with and, both ways, the stop, signals and the exit
// status. Spark is its host for VMs it runs; for QEMU the daemon is, over
// the chardev socket QEMU connects to.
//
// Everything the guest sends is input: a frame that breaks the format
// closes the channel and is logged, and nothing the guest writes ends the
// VM or the daemon.

// Message types.
const (
	ctlHello       = 0x01
	ctlReady       = 0x02
	ctlExit        = 0x03
	ctlShutdownAck = 0x04
	ctlLog         = 0x81
	ctlConfig      = 0x10
	ctlShutdown    = 0x11
	ctlSignal      = 0x12
)

const (
	// ctlVersion is the contract version the daemon speaks.
	ctlVersion = 1
	// ctlMaxFrame bounds a frame's length field (type and body).
	ctlMaxFrame = 1 << 20
	// ctlFeatureSignal: the guest takes SIGNAL.
	ctlFeatureSignal = 1 << 0
	// ctlFeaturesKnown are the features the daemon may accept.
	ctlFeaturesKnown = ctlFeatureSignal | 1<<1
	// ctlLogMax bounds what one LOG line puts in the VM's log.
	ctlLogMax = 4096
	// ctlWriteTimeout bounds a write to a guest that does not read: the
	// lock of the channel is held meanwhile.
	ctlWriteTimeout = 5 * time.Second
)

var errControlProtocol = errors.New("control channel: protocol error")

// controlNet is one interface of CONFIG.
type controlNet struct {
	MAC     [6]byte
	Prefix  uint8
	Addr    [4]byte
	Gateway [4]byte
	MTU     uint16
}

// controlMount is one mount of CONFIG. Kind 0 is a volume; slot 0 names it
// by its file system's label, which is what the daemon knows.
type controlMount struct {
	Kind     uint8
	ReadOnly bool
	Slot     uint8
	Label    string
	Path     string
}

// controlConfig is what CONFIG carries, less the time, taken when it is
// sent.
type controlConfig struct {
	Hostname string
	Env      []string // KEY=VALUE
	Nets     []controlNet
	Mounts   []controlMount
	DNS      []string
}

// readControlFrame reads one frame. A length of 0 or past ctlMaxFrame is a
// protocol error, and nothing is allocated for it.
func readControlFrame(r io.Reader) (byte, []byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, fmt.Errorf("control frame length: %w", err)
	}
	n := binary.LittleEndian.Uint32(head[:])
	if n == 0 || n > ctlMaxFrame {
		return 0, nil, fmt.Errorf("%w: frame of %d bytes", errControlProtocol, n)
	}
	frame := make([]byte, n)
	if _, err := io.ReadFull(r, frame); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, fmt.Errorf("control frame body: %w", err)
	}
	return frame[0], frame[1:], nil
}

func writeControlFrame(w io.Writer, typ byte, body []byte) error {
	if len(body)+1 > ctlMaxFrame {
		return fmt.Errorf("control frame of %d bytes", len(body)+1)
	}
	frame := make([]byte, 5, 5+len(body))
	binary.LittleEndian.PutUint32(frame, uint32(len(body)+1))
	frame[4] = typ
	if _, err := w.Write(append(frame, body...)); err != nil {
		return fmt.Errorf("write control frame: %w", err)
	}
	return nil
}

// ctlReader decodes the fields of a body; the first error sticks.
type ctlReader struct {
	b   []byte
	err error
}

func (r *ctlReader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n > len(r.b) {
		r.err = fmt.Errorf("%w: body too short", errControlProtocol)
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *ctlReader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *ctlReader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (r *ctlReader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (r *ctlReader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

func (r *ctlReader) str() string {
	b := r.take(int(r.u16()))
	if r.err == nil && !utf8.Valid(b) {
		r.err = fmt.Errorf("%w: text that is not UTF-8", errControlProtocol)
	}
	return string(b)
}

// done fails a body with bytes left over.
func (r *ctlReader) done() error {
	if r.err == nil && len(r.b) != 0 {
		r.err = fmt.Errorf("%w: %d bytes past the body", errControlProtocol, len(r.b))
	}
	return r.err
}

// controlHello is what a guest says first.
type controlHello struct {
	Version  uint16
	Features uint32
	Kernel   string
}

func parseControlHello(body []byte) (controlHello, error) {
	r := ctlReader{b: body}
	h := controlHello{Version: r.u16(), Features: r.u32(), Kernel: r.str()}
	if err := r.done(); err != nil {
		return controlHello{}, err
	}
	if h.Version == 0 {
		return controlHello{}, fmt.Errorf("%w: HELLO of version 0", errControlProtocol)
	}
	return h, nil
}

// ctlWriter encodes the fields of a body; the first error sticks.
type ctlWriter struct {
	b   []byte
	err error
}

func (w *ctlWriter) u8(v uint8)   { w.b = append(w.b, v) }
func (w *ctlWriter) u16(v uint16) { w.b = binary.LittleEndian.AppendUint16(w.b, v) }
func (w *ctlWriter) u32(v uint32) { w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *ctlWriter) u64(v uint64) { w.b = binary.LittleEndian.AppendUint64(w.b, v) }

func (w *ctlWriter) str(s string) {
	if len(s) > 0xffff {
		w.fail("text of %d bytes", len(s))
		return
	}
	w.u16(uint16(len(s)))
	w.b = append(w.b, s...)
}

func (w *ctlWriter) count(n int) {
	if n > 0xffff {
		w.fail("list of %d entries", n)
		return
	}
	w.u16(uint16(n))
}

func (w *ctlWriter) fail(format string, args ...any) {
	if w.err == nil {
		w.err = fmt.Errorf("control CONFIG: "+format, args...)
	}
}

// encodeControlConfig is the body of CONFIG.
func encodeControlConfig(features uint32, now time.Time, c controlConfig) ([]byte, error) {
	w := ctlWriter{}
	w.u16(ctlVersion)
	w.u32(features & ctlFeaturesKnown)
	w.u64(uint64(now.UnixNano()))
	w.str(c.Hostname)
	w.count(len(c.Env))
	for _, kv := range c.Env {
		k, v, ok := cutEnv(kv)
		if !ok {
			w.fail("environment entry without '='")
		}
		w.str(k)
		w.str(v)
	}
	w.count(len(c.Nets))
	for _, n := range c.Nets {
		w.b = append(w.b, n.MAC[:]...)
		w.u8(n.Prefix)
		w.b = append(w.b, n.Addr[:]...)
		w.b = append(w.b, n.Gateway[:]...)
		w.u16(n.MTU)
	}
	w.count(len(c.Mounts))
	for _, m := range c.Mounts {
		w.u8(m.Kind)
		var flags uint8
		if m.ReadOnly {
			flags = 1
		}
		w.u8(flags)
		w.u8(m.Slot)
		w.str(m.Label)
		w.str(m.Path)
	}
	w.count(len(c.DNS))
	for _, s := range c.DNS {
		w.str(s)
	}
	if w.err == nil && len(w.b)+1 > ctlMaxFrame {
		w.fail("%d bytes", len(w.b))
	}
	return w.b, w.err
}

func cutEnv(kv string) (string, string, bool) {
	for i := 0; i < len(kv); i++ {
		if kv[i] == '=' {
			return kv[:i], kv[i+1:], i > 0
		}
	}
	return "", "", false
}

// controlHost is the daemon's end of one VM's control channel.
type controlHost struct {
	ln  net.Listener
	cfg controlConfig
	// log receives the guest's LOG lines.
	log io.Writer
	id  string

	mu       sync.Mutex
	conn     net.Conn
	features uint32
	hello    bool
	exit     *int32
	// shutdown is the one stop request: sent after CONFIG, again after
	// a second HELLO until it is acknowledged.
	shutdown *controlShutdown
	acked    bool
	closed   bool
	// exited is closed when EXIT arrives.
	exited chan struct{}
}

type controlShutdown struct {
	id     uint64
	grace  time.Duration
	signal uint8
}

// listenControl listens at path for the VM's channel. QEMU connects to it
// when it starts, so it must exist before QEMU does.
func listenControl(path, vmID string, cfg controlConfig, log io.Writer) (*controlHost, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, fmt.Errorf("control channel: %w", err)
	}
	h := &controlHost{ln: ln, cfg: cfg, log: log, id: vmID, exited: make(chan struct{})}
	go h.serve()
	return h, nil
}

// serve takes QEMU's one connection and answers it until it closes.
func (h *controlHost) serve() {
	defer recoverGoroutine("control channel", h.id)
	conn, err := h.ln.Accept()
	_ = h.ln.Close()
	if err != nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}
	h.conn = conn
	h.mu.Unlock()
	defer h.Close()
	// read returns only when the channel ends, always with why.
	if err := h.read(bufio.NewReader(conn)); !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		slog.Warn("control channel closed", "vm_id", h.id, "err", err)
	}
}

func (h *controlHost) read(r io.Reader) error {
	for {
		typ, body, err := readControlFrame(r)
		if err != nil {
			return err
		}
		if err := h.handle(typ, body); err != nil {
			return err
		}
	}
}

// handle acts on one frame from the guest.
func (h *controlHost) handle(typ byte, body []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if typ != ctlHello && !h.hello {
		return fmt.Errorf("%w: message %#x before HELLO", errControlProtocol, typ)
	}
	switch typ {
	case ctlHello:
		hello, err := parseControlHello(body)
		if err != nil {
			return err
		}
		h.hello = true
		h.features = hello.Features & ctlFeaturesKnown
		cfg, err := encodeControlConfig(h.features, time.Now(), h.cfg)
		if err != nil {
			return err
		}
		if err := h.send(ctlConfig, cfg); err != nil {
			return err
		}
		if h.shutdown != nil && !h.acked {
			return h.sendShutdown()
		}
	case ctlReady:
		if len(body) != 0 {
			return fmt.Errorf("%w: READY with a body", errControlProtocol)
		}
	case ctlExit:
		r := ctlReader{b: body}
		code := int32(r.u32())
		if err := r.done(); err != nil {
			return err
		}
		if h.exit == nil {
			h.exit = &code
			close(h.exited)
		}
	case ctlShutdownAck:
		r := ctlReader{b: body}
		id := r.u64()
		if err := r.done(); err != nil {
			return err
		}
		if h.shutdown == nil || id != h.shutdown.id {
			return fmt.Errorf("%w: SHUTDOWN_ACK of request %d, never sent", errControlProtocol, id)
		}
		h.acked = true
	case ctlLog:
		r := ctlReader{b: body}
		level := r.u8()
		msg := r.str()
		if err := r.done(); err != nil {
			return err
		}
		if len(msg) > ctlLogMax {
			msg = msg[:ctlLogMax]
		}
		_, _ = io.WriteString(h.log, "guest: <"+strconv.Itoa(int(level))+"> "+msg+"\n")
	default:
		if typ&0x80 == 0 {
			return fmt.Errorf("%w: message type %#x", errControlProtocol, typ)
		}
	}
	return nil
}

// send writes one frame to the guest. The caller holds h.mu.
func (h *controlHost) send(typ byte, body []byte) error {
	_ = h.conn.SetWriteDeadline(time.Now().Add(ctlWriteTimeout))
	return writeControlFrame(h.conn, typ, body)
}

func (h *controlHost) sendShutdown() error {
	w := ctlWriter{}
	w.u64(h.shutdown.id)
	ms := h.shutdown.grace.Milliseconds()
	if ms > 0xffffffff {
		ms = 0xffffffff
	}
	w.u32(uint32(ms))
	w.u8(h.shutdown.signal)
	return h.send(ctlShutdown, w.b)
}

// Shutdown asks the guest to signal its program, wait at most grace and
// power off. Only the first request counts; it waits for the guest's
// HELLO if the guest has not said it yet. False if the channel is closed.
func (h *controlHost) Shutdown(grace time.Duration, signal uint8) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.shutdown == nil {
		h.shutdown = &controlShutdown{id: 1, grace: grace, signal: signal}
		if h.hello {
			if err := h.sendShutdown(); err != nil {
				return false
			}
		}
	}
	return true
}

// Signal raises signal on the program, if the guest takes SIGNAL.
func (h *controlHost) Signal(signal uint8) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || !h.hello || h.features&ctlFeatureSignal == 0 {
		return false
	}
	return h.send(ctlSignal, []byte{signal}) == nil
}

// ExitCode is the program's status, once EXIT has come.
func (h *controlHost) ExitCode() (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.exit == nil {
		return 0, false
	}
	return int(*h.exit), true
}

// Close ends the channel. QEMU going away closes it too.
func (h *controlHost) Close() {
	h.mu.Lock()
	h.closed = true
	conn := h.conn
	h.mu.Unlock()
	_ = h.ln.Close()
	if conn != nil {
		_ = conn.Close()
	}
}
