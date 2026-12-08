//go:build linux || (darwin && arm64) || (windows && amd64)

package network

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AitorConS/jerboa/internal/netconst"
)

const (
	maxEthernetFrame    = 65536
	ethernetQueueFrames = 256
	ethernetQueueBytes  = 4 * 1024 * 1024
	ethernetWriteWait   = 100 * time.Millisecond
	// macOS gives Unix stream sockets 8 KiB buffers, less than one 9000-byte
	// frame: every frame took several partial reads and writes, each a
	// scheduler wakeup on both sides. Room for a burst of large frames keeps a
	// frame to one system call. The kernel caps it at kern.ipc.maxsockbuf.
	ethernetSocketBuffer = 1 << 20

	// Switch capabilities: a frame of this local experimental EtherType that
	// jerboad sends a VMM when its link connects, and the VMM answers. Each
	// side states what it accepts. The VMM learns the gateway's MAC and MTU
	// from it. VMMs that do not know it hand it to the guest, which drops it.
	switchCapsType  = 0x88b5
	switchCapsMagic = "JRBC"
	switchCapsSize  = 60
	// switchCapsLarge: the sender takes whole TCPv4 TSO frames (IPv4 packets
	// above the MTU with a partial TCP checksum) addressed to the gateway, or
	// from it when the VMM says so.
	switchCapsLarge = 1
)

// gatewayMAC is the macOS gateway's address on every native network.
var gatewayMAC = net.HardwareAddr{0x02, 0x4a, 0x65, 0x72, 0x62, 0x01}

// ethernetConn validates before gvproxy allocates a frame or learns its source.
// The bounded writer prevents a slow guest from blocking the entire switch.
type ethernetConn struct {
	net.Conn
	ip          net.IP
	mac         net.HardwareAddr
	reader      *bufio.Reader
	frame       [maxEthernetFrame + 4]byte
	pending     []byte
	writes      chan []byte
	space       chan struct{}
	queuedBytes atomic.Int64
	// Backpressure episode: the switch first had to wait on this port at
	// stallAt (0: not waiting). It ends when the writer has sent the frames
	// queued then (stallMark); until then the switch may wait on the port for
	// ethernetWriteWait in total, not per frame.
	sent      atomic.Uint64 // frames handed to the VMM
	stallAt   atomic.Int64
	stallMu   sync.Mutex
	stallMark uint64 // guarded by stallMu
	stallSent uint64 // guarded by stallMu: sent when the episode began
	done      chan struct{}
	once      sync.Once
	// observe, when set, is told about destinations this port keeps sending
	// unicast frames to (direct-link promotion). Only the reader touches flows.
	observe  func(dst [6]byte)
	flows    [4]flowCount
	nextFlow int
	// capabilities, when set, receives what the VMM's answer says it takes.
	capabilities func(flags byte)
	// closed, when set, runs once when the link closes.
	closed func()
}

type flowCount struct {
	mac    [6]byte
	frames int
}

func newEthernetConn(c net.Conn, ip, mac string) *ethernetConn {
	hw, _ := net.ParseMAC(mac)
	e := &ethernetConn{Conn: c, ip: net.ParseIP(ip).To4(), mac: hw, writes: make(chan []byte, ethernetQueueFrames), space: make(chan struct{}, 1), done: make(chan struct{})}
	if u, ok := c.(*net.UnixConn); ok {
		_ = u.SetReadBuffer(ethernetSocketBuffer)
		_ = u.SetWriteBuffer(ethernetSocketBuffer)
	}
	// Read ahead within a fixed budget so framing does not require three socket
	// reads for every packet. Source validation still precedes switch delivery.
	e.reader = bufio.NewReaderSize(c, maxEthernetFrame+4)
	e.pending = e.announcement()
	if caps := e.switchCapabilities(); caps != nil {
		e.queuedBytes.Add(int64(len(caps)))
		e.writes <- caps
	}
	go e.writer()
	return e
}

// announcement is a gratuitous ARP from the VM, delivered to the switch as
// the port's first frame (QEMU announce-self does the same after migration).
// gvisor-tap-vsock drops unicast to MACs it has not learned instead of
// flooding it, and a fresh switch (daemon restart, VMM reconnect) has learned
// nothing: a VM that only receives, such as a TCP server waiting for
// retransmissions, would stay unreachable until its peers' ARP entries
// expired. The announcement teaches the switch the MAC at once and refreshes
// the other guests' ARP caches.
func (e *ethernetConn) announcement() []byte {
	if len(e.mac) != 6 || len(e.ip) != 4 {
		return nil
	}
	const size = 60 // minimum Ethernet frame
	f := make([]byte, 4+size)
	binary.BigEndian.PutUint32(f[:4], size)
	eth := f[4:]
	copy(eth[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(eth[6:12], e.mac)
	binary.BigEndian.PutUint16(eth[12:14], 0x0806)
	binary.BigEndian.PutUint16(eth[14:16], 1)      // Ethernet
	binary.BigEndian.PutUint16(eth[16:18], 0x0800) // IPv4
	eth[18], eth[19] = 6, 4
	binary.BigEndian.PutUint16(eth[20:22], 1) // request
	copy(eth[22:28], e.mac)
	copy(eth[28:32], e.ip)
	copy(eth[38:42], e.ip) // target protocol address: its own
	return f
}

// switchCapabilities is the frame that opens the link toward the VMM.
func (e *ethernetConn) switchCapabilities() []byte {
	if len(e.mac) != 6 {
		return nil
	}
	f := make([]byte, 4+switchCapsSize)
	binary.BigEndian.PutUint32(f[:4], switchCapsSize)
	eth := f[4:]
	copy(eth[0:6], e.mac)
	copy(eth[6:12], gatewayMAC)
	binary.BigEndian.PutUint16(eth[12:14], switchCapsType)
	copy(eth[14:18], switchCapsMagic)
	eth[18], eth[19] = 1, switchCapsLarge
	binary.BigEndian.PutUint16(eth[20:22], netconst.NativeMTU)
	return f
}

// capabilitiesFrame reports whether f is a switch-capabilities frame and,
// if it is a well-formed version 1 answer from this port's VMM, its flags.
func (e *ethernetConn) capabilitiesFrame(f []byte) (flags byte, ours, ok bool) {
	if len(f) < 14 || binary.BigEndian.Uint16(f[12:14]) != switchCapsType {
		return 0, false, false
	}
	if len(f) < 20 || string(f[14:18]) != switchCapsMagic || f[18] != 1 || !bytes.Equal(f[6:12], e.mac) {
		return 0, false, true
	}
	return f[19], true, true
}

// validLarge accepts a frame above the MTU only as the whole TCPv4 TSO frame
// that switch capabilities allow: to the gateway, with a consistent length.
func validLarge(f []byte) bool {
	if len(f) <= 14+netconst.NativeMTU {
		return true
	}
	return bytes.Equal(f[0:6], gatewayMAC) && binary.BigEndian.Uint16(f[12:14]) == 0x0800 && len(f) >= 54 &&
		f[23] == 6 && int(binary.BigEndian.Uint16(f[16:18])) == len(f)-14
}

func (e *ethernetConn) Close() error {
	var err error
	e.once.Do(func() {
		close(e.done)
		if cerr := e.Conn.Close(); cerr != nil {
			err = fmt.Errorf("close Ethernet link: %w", cerr)
		}
		if e.closed != nil {
			e.closed()
		}
	})
	return err
}

// Read returns the errors of the underlying conn unwrapped: it implements
// net.Conn, whose callers compare io.EOF by identity.
//
//nolint:wrapcheck // io.Reader semantics require io.EOF unwrapped.
func (e *ethernetConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for len(e.pending) == 0 {
		// Idle links may stay open indefinitely; incomplete frames have a deadline.
		// A failed deadline surfaces as an error from the read that follows.
		_ = e.SetReadDeadline(time.Time{})
		if _, err := io.ReadFull(e.reader, e.frame[:1]); err != nil {
			return 0, err
		}
		_ = e.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(e.reader, e.frame[1:4]); err != nil {
			return 0, err
		}
		size := binary.BigEndian.Uint32(e.frame[:4])
		if size < 14 || size > maxEthernetFrame {
			return 0, fmt.Errorf("invalid Ethernet frame length %d", size)
		}
		if _, err := io.ReadFull(e.reader, e.frame[4:4+size]); err != nil {
			return 0, err
		}
		if flags, ours, ok := e.capabilitiesFrame(e.frame[4 : 4+size]); ok {
			if ours && e.capabilities != nil {
				e.capabilities(flags)
			}
			continue
		}
		if !e.validSource(e.frame[4:4+size]) || !validLarge(e.frame[4:4+size]) {
			continue
		}
		if e.observe != nil {
			e.count(e.frame[4 : 4+size])
		}
		e.pending = e.frame[:4+size]
	}
	n := copy(b, e.pending)
	e.pending = e.pending[n:]
	return n, nil
}
func (e *ethernetConn) count(f []byte) {
	if f[0]&1 != 0 {
		return // broadcast and multicast always use the switch
	}
	var dst [6]byte
	copy(dst[:], f[:6])
	slot := -1
	for i := range e.flows {
		if e.flows[i].mac == dst {
			slot = i
			break
		}
	}
	if slot < 0 {
		slot = e.nextFlow
		e.nextFlow = (e.nextFlow + 1) % len(e.flows)
		e.flows[slot] = flowCount{mac: dst}
	}
	if e.flows[slot].frames++; e.flows[slot].frames >= peerPromoteFrames {
		e.flows[slot].frames = 0
		e.observe(dst)
	}
}
func (e *ethernetConn) validSource(f []byte) bool {
	if len(e.mac) == 0 {
		return true
	} // generic test/legacy endpoint
	if len(f) < 14 || !bytes.Equal(f[6:12], e.mac) {
		return false
	}
	switch binary.BigEndian.Uint16(f[12:14]) {
	case 0x0800:
		return len(f) >= 34 && f[14]>>4 == 4 && int(f[14]&15)*4 >= 20 && len(f) >= 14+int(f[14]&15)*4 && bytes.Equal(f[26:30], e.ip)
	case 0x0806:
		return len(f) >= 42 && binary.BigEndian.Uint16(f[14:16]) == 1 && binary.BigEndian.Uint16(f[16:18]) == 0x0800 && f[18] == 6 && f[19] == 4 && bytes.Equal(f[22:28], e.mac) && (bytes.Equal(f[28:32], e.ip) || bytes.Equal(f[28:32], []byte{0, 0, 0, 0}))
	default:
		return false // IPv6 and VLAN trunks are not part of this IPv4 contract.
	}
}
func (e *ethernetConn) Write(b []byte) (int, error) {
	if len(b) < 18 || len(b) > maxEthernetFrame+4 || int(binary.BigEndian.Uint32(b[:4])) != len(b)-4 {
		return 0, fmt.Errorf("invalid outgoing frame")
	}
	select {
	case <-e.done:
		return 0, net.ErrClosed
	default:
	}
	// Reserve before copying so concurrent switch writers share one byte limit.
	// A full queue must push back on the switch rather than silently dropping
	// TCP frames. The switch calls Write under its network-wide lock, so the
	// wait is bounded per backpressure episode, not per frame: a port that
	// frees a slot now and then would otherwise delay every frame on the
	// network by up to a full wait. A port that sent nothing for the whole
	// bound is closed; one that drains, but too slowly to turn its queue over
	// within it, has its frames dropped until it catches up.
	size := int64(len(b))
	var timer *time.Timer
	var began uint64
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	wait := func() <-chan time.Time {
		if timer == nil {
			var deadline time.Time
			deadline, began = e.backpressure()
			timer = time.NewTimer(time.Until(deadline))
		}
		return timer.C
	}
	expired := func() (int, error) {
		if e.sent.Load() == began {
			_ = e.Close()
			return 0, errors.New("write queue of the Ethernet link stalled")
		}
		return len(b), nil // dropped
	}
	for {
		queued := e.queuedBytes.Load()
		if queued+size <= ethernetQueueBytes && e.queuedBytes.CompareAndSwap(queued, queued+size) {
			break
		}
		select {
		case <-e.space:
		case <-e.done:
			return 0, net.ErrClosed
		case <-wait():
			return expired()
		}
	}
	frame := append([]byte(nil), b...)
	select {
	case e.writes <- frame:
		return len(b), nil
	case <-e.done:
		e.queuedBytes.Add(-size)
		return 0, net.ErrClosed
	case <-wait():
		e.queuedBytes.Add(-size)
		return expired()
	}
}

// backpressure starts a backpressure episode unless one is running, and
// returns when its wait budget ends and how many frames had been sent when
// it began.
func (e *ethernetConn) backpressure() (time.Time, uint64) {
	e.stallMu.Lock()
	defer e.stallMu.Unlock()
	if at := e.stallAt.Load(); at != 0 {
		return time.Unix(0, at).Add(ethernetWriteWait), e.stallSent
	}
	now := time.Now()
	e.stallSent = e.sent.Load()
	// One more than is queued: the writer may hold a frame it took out.
	e.stallMark = e.stallSent + uint64(len(e.writes)) + 1
	e.stallAt.Store(now.UnixNano())
	return now.Add(ethernetWriteWait), e.stallSent
}

// sentFrame counts a frame the writer delivered and ends the backpressure
// episode once the frames queued at its start are out.
func (e *ethernetConn) sentFrame() {
	n := e.sent.Add(1)
	if e.stallAt.Load() == 0 {
		return
	}
	e.stallMu.Lock()
	if n >= e.stallMark {
		e.stallAt.Store(0)
	}
	e.stallMu.Unlock()
}
func (e *ethernetConn) writer() {
	defer e.Close()
	for {
		select {
		case <-e.done:
			return
		case b := <-e.writes:
			size := int64(len(b))
			// A failed deadline surfaces as an error from the write that follows.
			_ = e.SetWriteDeadline(time.Now().Add(5 * time.Second))
			for len(b) > 0 {
				n, err := e.Conn.Write(b)
				if err != nil || n == 0 {
					return
				}
				b = b[n:]
			}
			e.sentFrame()
			e.queuedBytes.Add(-size)
			select {
			case e.space <- struct{}{}:
			default:
			}
		}
	}
}
