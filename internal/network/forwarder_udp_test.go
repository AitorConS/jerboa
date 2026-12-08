package network

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// udpGuest is a guest UDP service on loopback: it echoes every datagram to
// its sender and records the source address of each, which is the flow
// socket the forwarder opened for one client.
type udpGuest struct {
	conn *net.UDPConn
	mu   sync.Mutex
	got  []udpDatagram
	done chan struct{}
}

type udpDatagram struct {
	from    string
	payload string
}

func startUDPGuest(t *testing.T) *udpGuest {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	g := &udpGuest{conn: pc.(*net.UDPConn), done: make(chan struct{})}
	go func() {
		defer close(g.done)
		buf := make([]byte, maxUDPDatagram)
		for {
			n, from, err := g.conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			g.mu.Lock()
			g.got = append(g.got, udpDatagram{from: from.String(), payload: string(buf[:n])})
			g.mu.Unlock()
			_, _ = g.conn.WriteToUDP(buf[:n], from)
		}
	}()
	t.Cleanup(g.stop)
	return g
}

func (g *udpGuest) port() uint16 { return uint16(g.conn.LocalAddr().(*net.UDPAddr).Port) }

func (g *udpGuest) stop() { _ = g.conn.Close(); <-g.done }

// sources returns the flow address each payload reached the guest from.
func (g *udpGuest) sources() map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]string, len(g.got))
	for _, d := range g.got {
		out[d.payload] = d.from
	}
	return out
}

// startUDPForwarder publishes guest's port on an ephemeral 127.0.0.1 port and
// returns the forwarder and the published address.
func startUDPForwarder(t *testing.T, g *udpGuest) (*Forwarder, string) {
	t.Helper()
	f, err := StartForwarder("127.0.0.1", []PortForward{
		{HostPort: 0, GuestPort: g.port(), Protocol: "udp", BindAddr: "127.0.0.1"},
	})
	require.NoError(t, err)
	t.Cleanup(f.Close)
	require.Len(t, f.udp, 1)
	return f, f.udp[0].conn.LocalAddr().String()
}

func dialUDP(t *testing.T, addr string) *net.UDPConn {
	t.Helper()
	c, err := net.Dial("udp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c.(*net.UDPConn)
}

// roundTrip sends payload through c and returns the datagram that comes back.
func roundTrip(t *testing.T, c *net.UDPConn, payload string) string {
	t.Helper()
	_, err := c.Write([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	buf := make([]byte, maxUDPDatagram)
	n, err := c.Read(buf)
	require.NoError(t, err, "no reply to %q", payload)
	return string(buf[:n])
}

func udpFlowCount(f *Forwarder) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.udpFlows
}

func withUDPLimits(t *testing.T, idle time.Duration, flows int) {
	t.Helper()
	prevIdle, prevFlows := udpFlowIdleTimeout, maxUDPFlows
	udpFlowIdleTimeout, maxUDPFlows = idle, flows
	t.Cleanup(func() { udpFlowIdleTimeout, maxUDPFlows = prevIdle, prevFlows })
}

func TestForwarderProxiesUDP(t *testing.T) {
	g := startUDPGuest(t)
	_, addr := startUDPForwarder(t, g)
	c := dialUDP(t, addr)

	assert.Equal(t, "hello unikernel", roundTrip(t, c, "hello unikernel"))
	// Datagram boundaries are kept, empty datagrams included, and a payload
	// larger than an Ethernet frame is not truncated (macOS loopback caps
	// datagrams at 9216 bytes, so stay below that).
	big := string(bytes.Repeat([]byte("x"), 8000))
	assert.Equal(t, big, roundTrip(t, c, big))
	assert.Empty(t, roundTrip(t, c, ""))
}

func TestForwarderUDPRepliesReachTheirOwnClient(t *testing.T) {
	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)

	const clients, rounds = 4, 5
	conns := make([]*net.UDPConn, clients)
	for i := range conns {
		conns[i] = dialUDP(t, addr)
	}
	// Interleave the clients so every flow is open while the others send.
	for r := range rounds {
		for i, c := range conns {
			payload := fmt.Sprintf("client %d round %d", i, r)
			require.Equal(t, payload, roundTrip(t, c, payload))
		}
	}
	require.Equal(t, clients, udpFlowCount(f))

	// Each client kept one flow, so the guest saw one source per client and
	// a different one for each: its replies could not cross.
	src := g.sources()
	seen := map[string]int{}
	for i := range clients {
		first := src[fmt.Sprintf("client %d round 0", i)]
		require.NotEmpty(t, first)
		for r := 1; r < rounds; r++ {
			assert.Equal(t, first, src[fmt.Sprintf("client %d round %d", i, r)], "client %d changed flow", i)
		}
		if prev, dup := seen[first]; dup {
			t.Fatalf("clients %d and %d share the flow %s", prev, i, first)
		}
		seen[first] = i
	}
}

func TestForwarderUDPGuestRepliesWithoutRequest(t *testing.T) {
	// A guest may send several datagrams for one request (or keep
	// streaming); all of them go back to the client of that flow.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	guest := pc.(*net.UDPConn)
	defer guest.Close()
	f, err := StartForwarder("127.0.0.1", []PortForward{
		{GuestPort: uint16(guest.LocalAddr().(*net.UDPAddr).Port), Protocol: "udp", BindAddr: "127.0.0.1"},
	})
	require.NoError(t, err)
	defer f.Close()
	c := dialUDP(t, f.udp[0].conn.LocalAddr().String())

	_, err = c.Write([]byte("subscribe"))
	require.NoError(t, err)
	require.NoError(t, guest.SetReadDeadline(time.Now().Add(wait)))
	buf := make([]byte, 64)
	_, flow, err := guest.ReadFromUDP(buf)
	require.NoError(t, err)
	for i := range 3 {
		_, err := guest.WriteToUDP(fmt.Appendf(nil, "event %d", i), flow)
		require.NoError(t, err)
	}
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	for i := range 3 {
		n, err := c.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("event %d", i), string(buf[:n]))
	}
}

func TestForwarderUDPIdleFlowIsEvicted(t *testing.T) {
	const idle = 200 * time.Millisecond
	withUDPLimits(t, idle, maxUDPFlows)
	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)
	c := dialUDP(t, addr)

	require.Equal(t, "first", roundTrip(t, c, "first"))
	require.Equal(t, 1, udpFlowCount(f))
	// The flow ends once idle for udpFlowIdleTimeout; the timeout is what is
	// under test, so the test waits for it.
	require.Eventually(t, func() bool { return udpFlowCount(f) == 0 }, wait, idle/10)

	// Its socket was closed: the client's next datagram opens a new flow,
	// from another source port, and is still answered.
	require.Equal(t, "second", roundTrip(t, c, "second"))
	src := g.sources()
	assert.NotEqual(t, src["first"], src["second"])
	assert.Equal(t, 1, udpFlowCount(f))
}

func TestForwarderUDPActiveFlowIsKept(t *testing.T) {
	const idle = time.Second
	withUDPLimits(t, idle, maxUDPFlows)
	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)
	c := dialUDP(t, addr)

	// Traffic more often than the idle timeout, for longer than it, keeps
	// one flow: an active client never loses its source port to eviction.
	start := time.Now()
	var payloads []string
	for i := 0; time.Since(start) < 2*idle; i++ {
		p := fmt.Sprintf("tick %d", i)
		require.Equal(t, p, roundTrip(t, c, p))
		payloads = append(payloads, p)
		time.Sleep(idle / 5) // the client's pace, not a wait for the forwarder
	}
	src := g.sources()
	for _, p := range payloads[1:] {
		assert.Equal(t, src[payloads[0]], src[p], "flow replaced while active (%s)", p)
	}
	assert.Equal(t, 1, udpFlowCount(f))
}

func TestForwarderUDPFlowCap(t *testing.T) {
	const idle = 200 * time.Millisecond
	withUDPLimits(t, idle, 2)
	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)
	a, b, extra := dialUDP(t, addr), dialUDP(t, addr), dialUDP(t, addr)

	require.Equal(t, "a", roundTrip(t, a, "a"))
	require.Equal(t, "b", roundTrip(t, b, "b"))
	// The third client is over the cap: its datagram is dropped. The host
	// socket handles datagrams in order, so once a's next one is answered
	// the dropped one has been handled too.
	_, err := extra.Write([]byte("dropped"))
	require.NoError(t, err)
	require.Equal(t, "a again", roundTrip(t, a, "a again"))
	_, reached := g.sources()["dropped"]
	assert.False(t, reached, "a datagram over the flow cap reached the guest")
	assert.Equal(t, 2, udpFlowCount(f))

	// The cap counts open flows: once they expire, the new client is served.
	require.Eventually(t, func() bool { return udpFlowCount(f) == 0 }, wait, idle/10)
	require.Equal(t, "admitted", roundTrip(t, extra, "admitted"))
}

func TestForwarderUDPCloseReleasesEverything(t *testing.T) {
	g := startUDPGuest(t)
	// Every goroutine the forwarder starts from here on must end with Close.
	ignore := goleak.IgnoreCurrent()
	f, err := StartForwarder("127.0.0.1", []PortForward{
		{GuestPort: g.port(), Protocol: "udp", BindAddr: "127.0.0.1"},
	})
	require.NoError(t, err)
	addr := f.udp[0].conn.LocalAddr().String()

	const clients = 3
	for range clients {
		c := dialUDP(t, addr)
		require.Equal(t, "ping", roundTrip(t, c, "ping"))
	}
	require.Equal(t, clients, udpFlowCount(f))
	var flowAddrs []string
	g.mu.Lock()
	for _, d := range g.got {
		flowAddrs = append(flowAddrs, d.from)
	}
	g.mu.Unlock()

	closeWithin(t, f)
	goleak.VerifyNone(t, ignore)
	assert.Equal(t, 0, udpFlowCount(f))
	// The published port and every flow socket are free again.
	for _, a := range append([]string{addr}, flowAddrs...) {
		pc, err := net.ListenPacket("udp", a)
		require.NoError(t, err, "%s still bound after Close", a)
		require.NoError(t, pc.Close())
	}
	f.Close() // idempotent
}

func TestForwarderUDPCloseWhileClientsSend(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Seen on Windows Server 2025 under this load: closing a flow's
		// socket waits for its pending read, which Go never wakes, so
		// Close hangs. The forwarder publishes ports only on Linux.
		t.Skip("Go's Close of a UDP socket can hang on a pending read on Windows; the forwarder is Linux-only")
	}
	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)

	// Clients keep opening flows while the forwarder closes: none may be
	// left behind, and Close must not wait for the clients to stop.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				c, err := net.Dial("udp", addr)
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(c, "client %d datagram %d", i, j)
				_ = c.Close()
			}
		}()
	}
	require.Eventually(t, func() bool { return udpFlowCount(f) > 0 }, wait, time.Millisecond)
	closeWithin(t, f)
	close(stop)
	wg.Wait()
	assert.Equal(t, 0, udpFlowCount(f))
	f.mu.Lock()
	assert.Nil(t, f.udp)
	f.mu.Unlock()
}

func TestForwarderUDPBindAddrRestrictsToLoopback(t *testing.T) {
	g := startUDPGuest(t)
	f, _ := startUDPForwarder(t, g)
	got := f.udp[0].conn.LocalAddr().(*net.UDPAddr).IP.String()
	assert.Equal(t, "127.0.0.1", got)
}

func TestForwarderUDPUnreachableGuestKeepsServing(t *testing.T) {
	// The guest port is closed at first: the client's datagram is lost (as
	// UDP allows), and the flow survives the ICMP error, so a service that
	// starts afterwards on that port answers the same client.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	guestAddr := pc.LocalAddr().(*net.UDPAddr)
	require.NoError(t, pc.Close())

	f, err := StartForwarder("127.0.0.1", []PortForward{
		{GuestPort: uint16(guestAddr.Port), Protocol: "udp", BindAddr: "127.0.0.1"},
	})
	require.NoError(t, err)
	defer f.Close()
	c := dialUDP(t, f.udp[0].conn.LocalAddr().String())
	_, err = c.Write([]byte("lost"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return udpFlowCount(f) == 1 }, wait, time.Millisecond)
	f.mu.Lock()
	var flow *udpFlow
	for _, fl := range f.udp[0].flows {
		flow = fl
	}
	f.mu.Unlock()

	pc, err = net.ListenPacket("udp", guestAddr.String())
	require.NoError(t, err)
	guest := pc.(*net.UDPConn)
	defer guest.Close()
	// Resend until the service sees a datagram: the first may race its bind.
	buf := make([]byte, 64)
	require.Eventually(t, func() bool {
		_, _ = c.Write([]byte("retry"))
		_ = guest.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		n, from, err := guest.ReadFromUDP(buf)
		if err != nil || string(buf[:n]) != "retry" {
			return false
		}
		_, err = guest.WriteToUDP([]byte("answer"), from)
		return err == nil
	}, wait, time.Millisecond)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	n, err := c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "answer", string(buf[:n]))
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Len(t, f.udp[0].flows, 1)
	for _, fl := range f.udp[0].flows {
		assert.Same(t, flow, fl, "the refused datagram ended the flow")
	}
}

func TestPublishPortsProxiesUDPWhenKernelNATFails(t *testing.T) {
	// Without kernel NAT translations (here: they fail to install) the
	// userspace proxy serves UDP ports itself instead of only holding them.
	withNAT(t, &fakeNAT{failAdd: true})
	g := startUDPGuest(t)
	f, err := PublishPorts("127.0.0.1", "jerboa-br0", []PortForward{
		{GuestPort: g.port(), Protocol: "udp", BindAddr: "127.0.0.1"},
	})
	require.NoError(t, err)
	defer f.Close()
	c := dialUDP(t, f.udp[0].conn.LocalAddr().String())
	assert.Equal(t, "fallback", roundTrip(t, c, "fallback"))
}

func TestForwarderUDPFlowCapWarnsAgainLater(t *testing.T) {
	withUDPLimits(t, udpFlowIdleTimeout, 1)
	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	warnings := func() int { return strings.Count(logs.String(), "too many udp clients") }

	g := startUDPGuest(t)
	f, addr := startUDPForwarder(t, g)
	a := dialUDP(t, addr)
	require.Equal(t, "a", roundTrip(t, a, "a"))
	// dropDatagram sends from a new client over the cap; a's next round trip
	// proves the host socket has handled it.
	dropDatagram := func() {
		_, err := dialUDP(t, addr).Write([]byte("over the cap"))
		require.NoError(t, err)
		require.Equal(t, "a", roundTrip(t, a, "a"))
	}

	dropDatagram()
	dropDatagram()
	assert.Equal(t, 1, warnings(), "a flood must not log a warning per datagram")
	// A later saturation is logged again once the interval has passed.
	f.mu.Lock()
	f.udpCapWarned = time.Now().Add(-udpCapWarnInterval)
	f.mu.Unlock()
	dropDatagram()
	assert.Equal(t, 2, warnings())
}

// syncBuffer is a bytes.Buffer safe for the logger's goroutines.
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
