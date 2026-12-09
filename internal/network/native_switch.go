//go:build linux || (darwin && arm64) || (windows && amd64)

package network

// The macOS backend uses gVisor's userspace IP stack and gvproxy's Ethernet
// switch. Each logical network has its own stack; no host routes or TAP driver
// are required. All sockets and goroutines are owned by the network lifecycle.
import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"

	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	"github.com/containers/gvisor-tap-vsock/pkg/types"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"github.com/AitorConS/jerboa/internal/netconst"
)

type NativeNetwork struct {
	stack     *stack.Stack
	egress    *nativeEgressPool
	publishMu sync.Mutex
	published map[string]*nativePublication
	sw        *tap.Switch
	gso       *gsoEndpoint
	dns       []net.PacketConn
	peers     *peering // nil: direct VM-to-VM links disabled
	once      sync.Once
}

// linkLocalEgress (cloud metadata services among it) is never forwarded.
var linkLocalEgress = &net.IPNet{IP: net.IPv4(169, 254, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}

const (
	dnsRelaySlots      = 64 // concurrent guest DNS queries per relay address
	dnsRelaySlotsPerVM = dnsRelaySlots / 4
)

// egressPermitted is the address check of the guest forwarders. Without a
// policy (host access) guests reach any address but link-local ones and,
// over UDP, the limited broadcast address, as gvproxy's forwarders allowed.
func egressPermitted(subnet *net.IPNet, gateway string, allow func(string, string, uint16, bool) bool) func(stack.TransportEndpointID, bool) bool {
	return func(id stack.TransportEndpointID, udp bool) bool {
		if allow == nil {
			ip := net.IP(id.LocalAddress.AsSlice())
			return !linkLocalEgress.Contains(ip) && (!udp || !ip.Equal(net.IPv4bcast))
		}
		address := id.LocalAddress.String()
		if address == gateway {
			address = "127.0.0.1"
		} else if subnet.Contains(net.ParseIP(address)) {
			return false
		}
		return allow(id.RemoteAddress.String(), address, id.LocalPort, udp)
	}
}

func NewNativeNetwork(cidr, gateway string, answer func([]byte, string) ([]byte, error)) (*NativeNetwork, error) {
	return NewNativeNetworkWithPolicy(cidr, gateway, answer, nil)
}
func NewNativeNetworkWithPolicy(cidr, gateway string, answer func([]byte, string) ([]byte, error), allow func(string, string, uint16, bool) bool) (*NativeNetwork, error) {
	_, subnet, err := net.ParseCIDR(cidr)
	if err != nil || subnet.IP.To4() == nil || !subnet.Contains(net.ParseIP(gateway)) {
		return nil, fmt.Errorf("invalid native subnet/gateway %s/%s", cidr, gateway)
	}
	ep, err := tap.NewLinkEndpoint(false, netconst.NativeMTU, gatewayMAC.String(), gateway, []string{netconst.DNSAnycastIP, "10.0.2.3"})
	if err != nil {
		return nil, fmt.Errorf("create native link endpoint: %w", err)
	}
	sw := tap.NewSwitch(false)
	ep.Connect(sw)
	sw.Connect(ep)
	s := stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4}})
	fail := func(err error) (*NativeNetwork, error) { s.Close(); return nil, err }
	gso := newGSOEndpoint(ep)
	if e := s.CreateNIC(1, gso); e != nil {
		return fail(fmt.Errorf("native NIC: %s", e))
	}
	for _, ip := range []string{gateway, netconst.DNSAnycastIP, "10.0.2.3"} {
		if e := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4Slice(net.ParseIP(ip).To4()).WithPrefix()}, stack.AddressProperties{}); e != nil {
			return fail(fmt.Errorf("native address: %s", e))
		}
	}
	_ = s.SetSpoofing(1, true)
	_ = s.SetPromiscuousMode(1, true)
	sn, e := tcpip.NewSubnet(tcpip.AddrFrom4Slice(subnet.IP.To4()), tcpip.MaskFromBytes(subnet.Mask))
	if e != nil {
		return fail(e)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: sn, NIC: 1}})
	// The pool owns every guest flow and holds the flow caps, with or
	// without an address policy (host access only widens the addresses).
	n := &NativeNetwork{stack: s, sw: sw, gso: gso, egress: newEgressPool()}
	if NativePeeringEnabled() {
		n.peers = newPeering()
	}
	n.egress.install(s, gateway, egressPermitted(subnet, gateway, allow))
	// A relay handler holds its slot while the query is forwarded upstream,
	// for seconds if the upstream is silent. One VM may hold a quarter of
	// the slots, across all its addresses, so the other VMs keep being answered.
	relayShare := newSourceBudget(dnsRelaySlotsPerVM)
	// Bind each address explicitly so replies preserve the queried source IP.
	// The gateway too: Spark names it as the resolver to the Rust kernel on a
	// unix-stream network, where images of the C kernel ask the anycast
	// address their resolv.conf names.
	for _, address := range []string{netconst.DNSAnycastIP, "10.0.2.3", gateway} {
		dns, err := gonet.DialUDP(s, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4Slice(net.ParseIP(address).To4()), Port: 53}, nil, ipv4.ProtocolNumber)
		if err != nil {
			return fail(err)
		}
		n.dns = append(n.dns, dns)
		go func() {
			slots := make(chan struct{}, dnsRelaySlots)
			for {
				b := make([]byte, 4096)
				size, src, err := dns.ReadFrom(b)
				if err != nil {
					return
				}
				ip, _, _ := net.SplitHostPort(src.String())
				if !relayShare.acquire(ip) {
					continue
				}
				select {
				case slots <- struct{}{}:
					go func() {
						defer func() { <-slots; relayShare.release(ip) }()
						if answer != nil {
							if resp, err := answer(b[:size], ip); err == nil {
								_, _ = dns.WriteTo(resp, src)
							}
						}
					}()
				default:
					relayShare.release(ip)
				}
			}
		}()
	}
	return n, nil
}
func (n *NativeNetwork) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("parse guest address %q: %w", addr, err)
	}
	p, err := net.LookupPort("tcp", port)
	if err != nil {
		return nil, fmt.Errorf("parse guest port %q: %w", port, err)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return nil, fmt.Errorf("invalid guest IP %s", host)
	}
	c, err := gonet.DialContextTCP(ctx, n.stack, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4Slice(ip), Port: uint16(p)}, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("dial guest %s: %w", addr, err)
	}
	return c, nil
}
func (n *NativeNetwork) Expose(proto, local, remote string) error {
	return n.exposeOwned(proto, local, remote)
}
func (n *NativeNetwork) Unexpose(proto, local string) error {
	return n.unexposeOwned(proto, local)
}
func (n *NativeNetwork) Close() {
	n.once.Do(func() {
		n.egress.closeSource("")
		n.publishMu.Lock()
		for key, p := range n.published {
			p.close()
			delete(n.published, key)
		}
		n.publishMu.Unlock()
		for _, c := range n.dns {
			_ = c.Close()
		}
		n.stack.Close()
	})
}

type NativeLink struct {
	listener net.Listener
	mu       sync.Mutex
	conn     net.Conn
	closed   bool
	cleanup  func()
	rx, tx   atomic.Int64
	member   *peerMember
}
type frameCounter struct {
	header    [4]byte
	used      int
	remaining uint32
}

func (f *frameCounter) count(p []byte) int64 {
	var payload int64
	for len(p) > 0 {
		if f.remaining > 0 {
			n := min(len(p), int(f.remaining))
			payload += int64(n)
			p = p[n:]
			f.remaining -= uint32(n)
			continue
		}
		n := copy(f.header[f.used:], p)
		f.used += n
		p = p[n:]
		if f.used == 4 {
			f.remaining = binary.BigEndian.Uint32(f.header[:])
			f.used = 0
		}
	}
	return payload
}

type countedConn struct {
	net.Conn
	link                    *NativeLink
	readFrames, writeFrames frameCounter
}

func (c *countedConn) Read(b []byte) (int, error) {
	n, e := c.Conn.Read(b)
	c.link.tx.Add(c.readFrames.count(b[:n]))
	return n, e //nolint:wrapcheck // passthrough of net.Conn: io.EOF must stay unwrapped
}
func (c *countedConn) Write(b []byte) (int, error) {
	n, e := c.Conn.Write(b)
	c.link.rx.Add(c.writeFrames.count(b[:n]))
	return n, e //nolint:wrapcheck // passthrough of net.Conn, like Read
}
func (n *NativeNetwork) Listen(path string) (*NativeLink, error) { return n.ListenVM(path, "", "") }
func (n *NativeNetwork) ListenVM(path, ip, mac string) (*NativeLink, error) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on VM network socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("restrict VM network socket %s: %w", path, err)
	}
	l := &NativeLink{listener: ln}
	n.egress.activateSource(ip)
	l.cleanup = func() { n.egress.closeSource(ip) }
	if err := n.listenPeers(l, path, ip, mac); err != nil {
		ln.Close()
		if l.cleanup != nil {
			l.cleanup()
		}
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				c.Close()
				return
			}
			l.conn = c
			l.mu.Unlock()
			guard := newEthernetConn(c, ip, mac)
			if hw, err := net.ParseMAC(mac); err == nil && len(hw) == 6 {
				port := tcpip.LinkAddress(hw)
				guard.capabilities = func(flags byte) { n.gso.setLarge(port, guard, flags&switchCapsLarge != 0) }
				guard.closed = func() { n.gso.setLarge(port, guard, false) }
			}
			if m := l.member; m != nil {
				guard.observe = func(dst [6]byte) { n.peers.observe(m, dst) }
			}
			_ = n.sw.Accept(context.Background(), &countedConn{Conn: guard, link: l}, types.QemuProtocol)
		}
	}()
	return l, nil
}
func (l *NativeLink) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	if l.cleanup != nil {
		l.cleanup()
	}
	_ = l.listener.Close()
	if l.conn != nil {
		_ = l.conn.Close()
	}
}

// Peering reports whether this link offers direct VM-to-VM links.
func (l *NativeLink) Peering() bool { return l.member != nil }

// Stats returns bytes received and sent by the VM, including direct links.
func (l *NativeLink) Stats() (int64, int64) {
	rx, tx := l.rx.Load(), l.tx.Load()
	if m := l.member; m != nil {
		rx += int64(m.rx.Load())
		tx += int64(m.tx.Load())
	}
	return rx, tx
}

// listenPeers opens the VM's peer control socket next to its stream socket.
func (n *NativeNetwork) listenPeers(l *NativeLink, path, ip, mac string) error {
	hw, err := net.ParseMAC(mac)
	addr := net.ParseIP(ip).To4()
	if n.peers == nil || err != nil || len(hw) != 6 || addr == nil {
		// Peering is optional: a VM without a usable MAC or IP gets no
		// direct links and still reaches its peers through the switch.
		return nil //nolint:nilerr // an unparsable MAC disables peering, it is not a failure
	}
	control := PeerControlPath(path)
	_ = os.Remove(control)
	ln, err := net.Listen("unix", control)
	if err != nil {
		return fmt.Errorf("listen on peer control socket %s: %w", control, err)
	}
	if err := os.Chmod(control, 0o600); err != nil {
		ln.Close()
		return fmt.Errorf("restrict peer control socket %s: %w", control, err)
	}
	m := n.peers.register(hw, addr)
	l.member = m
	go n.peers.serve(m, ln)
	previous := l.cleanup
	l.cleanup = func() {
		ln.Close()
		n.peers.unregister(m)
		_ = os.Remove(control)
		if previous != nil {
			previous()
		}
	}
	return nil
}
