//go:build (darwin && arm64) || (windows && amd64)

package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"github.com/stretchr/testify/require"
	"io"
	"net"
	"testing"
	"time"
)

func TestEthernetCoalescedFramesPreserveSourceValidation(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "172.20.0.2", "02:01:02:03:04:05")
	t.Cleanup(func() { c.Close(); b.Close() })
	frame := func(size int, source byte) []byte {
		f := make([]byte, size+4)
		binary.BigEndian.PutUint32(f, uint32(size))
		copy(f[10:16], c.mac)
		binary.BigEndian.PutUint16(f[16:18], 0x0800)
		f[18] = 0x45
		copy(f[30:34], c.ip)
		f[33] = source
		return f
	}
	valid := frame(34, 2)
	// The largest frame a port takes: a whole TSO frame for the gateway.
	large := frame(maxEthernetFrame, 2)
	copy(large[4:10], gatewayMAC)
	binary.BigEndian.PutUint16(large[20:22], maxEthernetFrame-14)
	large[27] = 6
	spoofed := frame(34, 3)
	wire := bytes.Join([][]byte{spoofed, valid, large, spoofed, valid}, nil)
	done := make(chan error, 1)
	// The VMM side reads the frame that opens the link before it hangs up, as
	// a real VMM does; hanging up first fails that write and closes the port.
	opened := make(chan struct{})
	go func() {
		_, _ = io.ReadFull(b, make([]byte, len(c.switchCapabilities())))
		close(opened)
		_, _ = io.Copy(io.Discard, b)
	}()
	go func() {
		_, err := b.Write(wire)
		<-opened
		b.Close()
		done <- err
	}()
	// Small caller buffers also exercise pending bytes across frame boundaries.
	var got bytes.Buffer
	_, err := io.CopyBuffer(struct{ io.Writer }{&got}, c, make([]byte, 7))
	require.NoError(t, err)
	require.NoError(t, <-done)
	// The port first announces the VM, then delivers only valid guest frames.
	require.Equal(t, bytes.Join([][]byte{c.announcement(), valid, large, valid}, nil), got.Bytes())
}

func TestEthernetAnnouncesVM(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "172.20.0.2", "02:01:02:03:04:05")
	t.Cleanup(func() { c.Close(); b.Close() })
	buf := make([]byte, 128)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 64, n)
	require.Equal(t, uint32(60), binary.BigEndian.Uint32(buf[:4]))
	f := buf[4:n]
	require.Equal(t, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, f[0:6])
	require.True(t, c.validSource(f), "the announcement satisfies the port's own source contract")
	require.Equal(t, []byte{0, 1}, f[20:22], "ARP request")
	require.Equal(t, f[28:32], f[38:42], "gratuitous: target is its own address")

	// Legacy endpoints without an identity announce nothing.
	legacy := newEthernetConn(b, "", "")
	require.Nil(t, legacy.pending)
}

func TestEthernetBufferedTruncatedFrameFails(t *testing.T) {
	for _, wire := range [][]byte{{0}, {0, 0, 0}, {0, 0, 0, 14, 1, 2}} {
		t.Run(fmt.Sprintf("bytes-%d", len(wire)), func(t *testing.T) {
			a, b := net.Pipe()
			c := newEthernetConn(a, "", "")
			t.Cleanup(func() { c.Close(); b.Close() })
			go func() { b.Write(wire); b.Close() }()
			n, err := c.Read(make([]byte, 18))
			require.Error(t, err)
			require.Zero(t, n)
		})
	}
}

func TestEthernetRejectsUnboundedFrames(t *testing.T) {
	for _, size := range []uint32{0, 13, 65537, 0xffffffff} {
		a, b := net.Pipe()
		c := newEthernetConn(a, "", "")
		done := make(chan error, 1)
		go func() { var dst [20]byte; _, err := c.Read(dst[:]); done <- err }()
		var h [4]byte
		binary.BigEndian.PutUint32(h[:], size)
		_, err := b.Write(h[:])
		require.NoError(t, err)
		require.Error(t, <-done)
		c.Close()
		b.Close()
	}
}
func TestEthernetSourceBinding(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := newEthernetConn(a, "172.20.0.2", "02:01:02:03:04:05")
	defer c.Close()
	frame := make([]byte, 34)
	copy(frame[6:12], c.mac)
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	frame[14] = 0x45
	copy(frame[26:30], c.ip)
	require.True(t, c.validSource(frame))
	frame[29]++
	require.False(t, c.validSource(frame))
	frame[29]--
	frame[6]++
	require.False(t, c.validSource(frame))
	frame[6]--
	frame[12] = 0x86
	frame[13] = 0xdd
	require.False(t, c.validSource(frame))
}
func TestEthernetSplitFrameAndSlowWriter(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "", "")
	defer c.Close()
	defer b.Close()
	frame := make([]byte, 18)
	frame[3] = 14
	done := make(chan []byte, 1)
	go func() {
		got := make([]byte, 18)
		_, err := io.ReadFull(c, got)
		if err != nil {
			done <- nil
		} else {
			done <- got
		}
	}()
	for _, x := range frame {
		_, err := b.Write([]byte{x})
		require.NoError(t, err)
	}
	require.Equal(t, frame, <-done)
	// A stalled guest is disconnected within a bounded wait instead of silently
	// losing frames or blocking other switch users indefinitely.
	start := time.Now()
	var writeErr error
	for range 1000 {
		n, err := c.Write(frame)
		if err != nil {
			writeErr = err
			break
		}
		require.Equal(t, len(frame), n)
	}
	require.Error(t, writeErr)
	require.Less(t, time.Since(start), time.Second)
	require.LessOrEqual(t, len(c.writes), ethernetQueueFrames)
}
func TestNativeFailedDialReturnsNilInterface(t *testing.T) {
	n, err := NewNativeNetwork("172.29.0.0/24", "172.29.0.1", nil)
	require.NoError(t, err)
	defer n.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, err := n.DialContext(ctx, "tcp", "172.29.0.9:8080")
	require.Error(t, err)
	require.Nil(t, c)
}

func TestEthernetWriterBoundsBytesUnderLargeFrameBurst(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := newEthernetConn(a, "", "")
	defer c.Close()
	frame := make([]byte, maxEthernetFrame+4)
	binary.BigEndian.PutUint32(frame, maxEthernetFrame)
	var writeErr error
	for range 1000 {
		n, err := c.Write(frame)
		if err != nil {
			writeErr = err
			break
		}
		require.Equal(t, len(frame), n)
	}
	require.Error(t, writeErr)
	require.LessOrEqual(t, c.queuedBytes.Load(), int64(ethernetQueueBytes))
	require.Less(t, len(c.writes), ethernetQueueFrames)
}

// A port that frees a queue slot now and then, but never turns its queue
// over, may hold the switch (which writes under a network-wide lock) for one
// bounded wait in total, not for one wait per frame, and is not closed.
func TestEthernetSlowPortHoldsTheSwitchForOneBoundedWait(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "", "")
	defer c.Close()
	defer b.Close()
	go func() {
		got := make([]byte, 18)
		for {
			if _, err := io.ReadFull(b, got); err != nil {
				return
			}
			time.Sleep(ethernetWriteWait / 5)
		}
	}()
	frame := make([]byte, 18)
	binary.BigEndian.PutUint32(frame, 14)
	// Writes that blocked on the port. One bounded wait blocks one write, and
	// the frames after it are dropped at once; a wait per frame blocks each
	// write until the port frees a slot, about fifty times in this run. Short
	// delays are the scheduler's on a loaded machine, so they are not summed.
	blocked := 0
	for end := time.Now().Add(10 * ethernetWriteWait); time.Now().Before(end); {
		began := time.Now()
		_, err := c.Write(frame)
		require.NoError(t, err, "a port that drains is not disconnected")
		if time.Since(began) >= ethernetWriteWait/10 {
			blocked++
		}
	}
	require.Less(t, blocked, 15, "the switch waited on the slow port frame after frame")
}

// A port that keeps up under backpressure loses nothing.
func TestEthernetFastPortUnderBackpressureLosesNothing(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "", "")
	defer c.Close()
	defer b.Close()
	const frames = 4 * ethernetQueueFrames * 10
	received := make(chan int, 1)
	go func() {
		got := make([]byte, 18)
		n := 0
		for n < frames {
			if _, err := io.ReadFull(b, got); err != nil {
				break
			}
			n++
		}
		received <- n
	}()
	frame := make([]byte, 18)
	binary.BigEndian.PutUint32(frame, 14)
	for range frames {
		_, err := c.Write(frame)
		require.NoError(t, err)
	}
	select {
	case n := <-received:
		require.Equal(t, frames, n)
	case <-time.After(10 * time.Second):
		t.Fatal("frames were dropped")
	}
}

func TestEthernetWriterBackpressureDeliversQueuedFrames(t *testing.T) {
	a, b := net.Pipe()
	c := newEthernetConn(a, "", "")
	defer c.Close()
	defer b.Close()
	frame := make([]byte, 18)
	binary.BigEndian.PutUint32(frame, 14)
	_, err := c.Write(frame)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(c.writes) == 0 }, time.Second, time.Millisecond)
	for range ethernetQueueFrames {
		_, err := c.Write(frame)
		require.NoError(t, err)
	}
	done := make(chan error, 1)
	go func() { _, err := c.Write(frame); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("write bypassed full queue: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	got := make([]byte, 2*len(frame))
	_, err = io.ReadFull(b, got)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.Equal(t, append(frame, frame...), got)
}
