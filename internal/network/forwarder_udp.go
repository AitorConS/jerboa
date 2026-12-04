package network

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

// udpFlowIdleTimeout is how long a UDP flow lives without a datagram in
// either direction, as Docker's userland proxy does. A variable so tests can
// shorten it.
var udpFlowIdleTimeout = 90 * time.Second

// maxUDPFlows bounds the UDP flows one forwarder proxies at a time. Each flow
// holds a socket, a goroutine and a receive buffer, so a client that sends
// from many source ports cannot exhaust the host; datagrams from a new
// client are dropped until a flow expires. A variable so tests can lower it.
var maxUDPFlows = 1024

// udpCapWarnInterval spaces the warnings logged while the flow cap is hit.
const udpCapWarnInterval = time.Minute

// maxUDPDatagram is the largest UDP payload over IPv4 or IPv6 (without
// jumbograms); a smaller buffer would truncate datagrams silently.
const maxUDPDatagram = 65535

// udpProxy forwards the datagrams one host socket receives to a guest port.
// UDP has no connections, so each client address gets its own flow: a socket
// connected to the guest, from its own source port, whose replies go back to
// that client only.
type udpProxy struct {
	f      *Forwarder
	conn   *net.UDPConn
	target *net.UDPAddr
	idle   time.Duration
	flows  map[netip.AddrPort]*udpFlow // guarded by f.mu
}

type udpFlow struct {
	client  netip.AddrPort
	backend *net.UDPConn
	last    atomic.Int64 // unix nanoseconds of the last datagram either way
}

func (fl *udpFlow) touch() { fl.last.Store(time.Now().UnixNano()) }

func (fl *udpFlow) lastActive() time.Time { return time.Unix(0, fl.last.Load()) }

// listenUDP opens the host socket of a UDP port map and starts proxying it to
// guestIP. With kernel NAT the socket only sees the clients the kernel does
// not translate (other hosts, unless --port-publish nat-lan), as the TCP
// listeners do.
func (f *Forwarder) listenUDP(guestIP string, pm PortForward) error {
	listenAddr := net.JoinHostPort(pm.BindAddr, fmt.Sprintf("%d", pm.HostPort))
	target, err := net.ResolveUDPAddr("udp", net.JoinHostPort(guestIP, fmt.Sprintf("%d", pm.GuestPort)))
	if err != nil {
		return fmt.Errorf("guest address for udp %s: %w", listenAddr, err)
	}
	pc, err := net.ListenPacket("udp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on udp %s: %w", listenAddr, err)
	}
	p := &udpProxy{
		f:      f,
		conn:   pc.(*net.UDPConn), // "udp" always yields a *net.UDPConn
		target: target,
		idle:   udpFlowIdleTimeout,
		flows:  make(map[netip.AddrPort]*udpFlow),
	}
	f.mu.Lock()
	f.udp = append(f.udp, p)
	f.wg.Add(1)
	f.mu.Unlock()
	go p.serve()
	slog.Info("port forward started", "listen", listenAddr, "target", target.String(), "protocol", "udp")
	return nil
}

// serve reads datagrams from clients until the host socket is closed and
// sends each through the flow of its client.
func (p *udpProxy) serve() {
	defer p.f.wg.Done()
	buf := make([]byte, maxUDPDatagram)
	for {
		n, client, err := p.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// An unconnected socket reports no ICMP errors; whatever else
			// fails concerns one datagram, so keep serving.
			slog.Debug("port forward: udp read failed", "listen", p.conn.LocalAddr().String(), "err", err)
			continue
		}
		p.forward(client, buf[:n])
	}
}

// forward sends one client datagram to the guest. A flow evicted between the
// lookup and the write has its socket closed already: the datagram then
// opens a new flow instead of being lost.
func (p *udpProxy) forward(client netip.AddrPort, b []byte) {
	for range 2 {
		fl := p.flow(client)
		if fl == nil {
			return
		}
		fl.touch()
		_, err := fl.backend.Write(b)
		if err == nil || !errors.Is(err, net.ErrClosed) {
			if err != nil {
				slog.Debug("port forward: udp send to guest failed", "target", p.target.String(), "err", err)
			}
			return
		}
	}
}

// flow returns the flow of client, opening it when there is none. It returns
// nil once the forwarder is closed, at the flow cap, or when the guest socket
// cannot be opened; the datagram is then dropped, as UDP allows.
func (p *udpProxy) flow(client netip.AddrPort) *udpFlow {
	f := p.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	if fl, ok := p.flows[client]; ok {
		return fl
	}
	if f.udpFlows >= maxUDPFlows {
		// Warn on every saturation, but at most once per interval: a flood
		// keeps the cap hit on nearly every datagram.
		if now := time.Now(); now.Sub(f.udpCapWarned) >= udpCapWarnInterval {
			f.udpCapWarned = now
			slog.Warn("port forward: too many udp clients, dropping datagrams from new ones until a flow is idle",
				"max_flows", maxUDPFlows, "idle_timeout", p.idle)
		}
		return nil
	}
	backend, err := net.DialUDP("udp", nil, p.target)
	if err != nil {
		slog.Debug("port forward: open udp socket to guest failed", "target", p.target.String(), "err", err)
		return nil
	}
	fl := &udpFlow{client: client, backend: backend}
	fl.touch()
	p.flows[client] = fl
	f.udpFlows++
	f.wg.Add(1)
	go p.reply(fl)
	return fl
}

// reply sends the guest's datagrams on fl back to its client until the flow
// has been idle for p.idle or is closed. The read deadline is the idle timer:
// when it fires, the flow ends unless a datagram arrived meanwhile.
func (p *udpProxy) reply(fl *udpFlow) {
	defer p.f.wg.Done()
	defer p.evict(fl)
	buf := make([]byte, maxUDPDatagram)
	for {
		if err := fl.backend.SetReadDeadline(fl.lastActive().Add(p.idle)); err != nil {
			return // closed
		}
		n, err := fl.backend.Read(buf)
		if err != nil {
			switch {
			case errors.Is(err, os.ErrDeadlineExceeded):
				if time.Since(fl.lastActive()) >= p.idle {
					return
				}
			case errors.Is(err, syscall.ECONNREFUSED):
				// The guest port is not open (ICMP port unreachable). The
				// service may still start: keep the flow until it is idle.
			default:
				return // closed, or a failure the next read would repeat
			}
			continue
		}
		fl.touch()
		if _, err := p.conn.WriteToUDPAddrPort(buf[:n], fl.client); err != nil {
			slog.Debug("port forward: udp reply to client failed", "client", fl.client.String(), "err", err)
		}
	}
}

// evict forgets fl and closes its socket. The map entry goes first, so a
// datagram that then fails on the closed socket opens a fresh flow.
func (p *udpProxy) evict(fl *udpFlow) {
	f := p.f
	f.mu.Lock()
	if p.flows[fl.client] == fl {
		delete(p.flows, fl.client)
		f.udpFlows--
	}
	f.mu.Unlock()
	_ = fl.backend.Close()
}
