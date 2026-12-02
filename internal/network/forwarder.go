package network

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PortForward describes a single host-to-guest port forwarding rule.
type PortForward struct {
	HostPort  uint16
	GuestPort uint16
	Protocol  string
	// BindAddr is the host address to listen on. Empty publishes on all
	// interfaces (reachable from the LAN, and mirrored to the Windows host by
	// WSL2); set it to "127.0.0.1" to restrict a port to the local host.
	BindAddr string
}

// Forwarder publishes guest ports on the host by proxying real listening
// sockets to the guest over the bridge.
//
// It replaces iptables DNAT, which never worked for host-local access (the
// PREROUTING rule matched the wrong direction) and is invisible to WSL2's
// localhost forwarding (a DNAT rule opens no listening socket, so a Windows
// host cannot reach it). A userspace listener is a normal socket: reachable
// from the host itself and mirrored by WSL2 to the Windows side.
type Forwarder struct {
	mu          sync.Mutex
	listeners   []net.Listener
	wg          sync.WaitGroup
	closed      bool
	connections map[net.Conn]struct{}
	// Kernel translations (see portnat.go): connections made on this host go
	// straight to the guest; the listeners above still serve other hosts.
	// Empty with the userspace proxy only.
	nat        portNAT
	natEntries []natEntry
	// UDP ports, proxied per client address (forwarder_udp.go).
	udp          []*udpProxy
	udpFlows     int       // open flows across udp
	udpCapWarned time.Time // when the maxUDPFlows warning was last logged
}

// dialTimeout bounds how long a proxied connection waits to reach the guest.
const dialTimeout = 10 * time.Second

// maxProxyConns bounds the connections one forwarder proxies at a time;
// further clients are closed until a slot frees up.
const maxProxyConns = 4096

// StartForwarder opens a host socket for each port map and proxies TCP
// connections and UDP datagrams to guestIP. The returned Forwarder must be
// closed when the VM stops.
func StartForwarder(guestIP string, ports []PortForward) (*Forwarder, error) {
	return PublishPorts(guestIP, "", ports)
}

// PublishPorts publishes ports of a guest on bridge. It always opens the
// userspace listeners: they reserve the ports and serve clients on other
// hosts (and every client when kernel NAT is off), for TCP and UDP alike.
// With kernel NAT active (InitPortPublishing), connections and datagrams sent
// on this host go straight to the guest. A bridge of "" means proxy only.
func PublishPorts(guestIP, bridge string, ports []PortForward) (*Forwarder, error) {
	if guestIP == "" {
		return nil, fmt.Errorf("guest IP is required for port forwarding")
	}
	f := &Forwarder{}
	nat := currentNAT()
	if bridge == "" {
		nat = nil
	}
	for _, pm := range ports {
		if strings.EqualFold(pm.Protocol, "udp") {
			if err := f.listenUDP(guestIP, pm); err != nil {
				f.Close()
				return nil, err
			}
			continue
		}
		listenAddr := net.JoinHostPort(pm.BindAddr, strconv.Itoa(int(pm.HostPort)))
		ln, err := net.Listen("tcp", listenAddr)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("listen on %s: %w", listenAddr, err)
		}
		target := net.JoinHostPort(guestIP, fmt.Sprintf("%d", pm.GuestPort))
		f.mu.Lock()
		f.listeners = append(f.listeners, ln)
		f.mu.Unlock()
		f.wg.Add(1)
		go f.serve(ln, target)
		slog.Info("port forward started", "listen", listenAddr, "target", target)
	}
	if nat != nil {
		f.startNAT(nat, guestIP, bridge, ports)
	}
	return f, nil
}

// startNAT installs kernel translations for ports already reserved by f. On
// failure the ports stay on the userspace proxy.
func (f *Forwarder) startNAT(nat portNAT, guestIP, bridge string, ports []PortForward) {
	entries, err := natEntries(guestIP, ports)
	if err == nil && len(entries) > 0 {
		if err = nat.prepareBridge(bridge); err == nil {
			err = nat.add(entries)
		}
	}
	if err != nil {
		slog.Warn("port forward: kernel NAT failed, using the userspace proxy", "guest", guestIP, "err", err)
		return
	}
	f.mu.Lock()
	f.nat, f.natEntries = nat, entries
	f.mu.Unlock()
	slog.Info("port forward: kernel NAT", "guest", guestIP, "ports", len(entries))
}

// serve accepts connections on ln until it is closed and proxies each to target.
func (f *Forwarder) serve(ln net.Listener, target string) {
	defer f.wg.Done()
	for {
		client, err := ln.Accept()
		if err != nil {
			return // listener closed: stop serving
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			_ = client.Close()
			return
		}
		if f.connections == nil {
			f.connections = make(map[net.Conn]struct{})
		}
		if len(f.connections) >= maxProxyConns {
			f.mu.Unlock()
			_ = client.Close()
			continue
		}
		f.connections[client] = struct{}{}
		f.wg.Add(1)
		f.mu.Unlock()
		go func() {
			defer f.wg.Done()
			defer func() { f.mu.Lock(); delete(f.connections, client); f.mu.Unlock() }()
			proxyConn(client, target)
		}()
	}
}

// proxyConn dials the guest target and copies bytes in both directions until
// either side closes.
func proxyConn(client net.Conn, target string) {
	defer client.Close()
	backend, err := net.DialTimeout("tcp", target, dialTimeout)
	if err != nil {
		slog.Debug("port forward: dial guest failed", "target", target, "err", err)
		return
	}
	defer backend.Close()

	// Propagate a clean EOF as a TCP FIN in that direction. Closing both sockets
	// on the first EOF discards a response sent after the client half-closes.
	// Close still interrupts both copies via the tracked client connection.
	copyDir := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if err == nil {
			if half, ok := dst.(interface{ CloseWrite() error }); ok {
				err = half.CloseWrite()
			} else {
				err = net.ErrClosed
			}
		}
		if err != nil {
			_ = client.Close()
			_ = backend.Close()
		}
	}
	done := make(chan struct{}, 2)
	go func() { copyDir(backend, client); done <- struct{}{} }()
	go func() { copyDir(client, backend); done <- struct{}{} }()
	<-done
	<-done
}

// Close stops all listeners and waits for in-flight connections and UDP
// flows to end.
func (f *Forwarder) Close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	listeners := f.listeners
	f.listeners = nil
	nat, entries, udp := f.nat, f.natEntries, f.udp
	f.nat, f.natEntries, f.udp = nil, nil, nil
	clients := make([]net.Conn, 0, len(f.connections))
	for client := range f.connections {
		clients = append(clients, client)
	}
	var flows []*net.UDPConn
	for _, p := range udp {
		for _, fl := range p.flows {
			flows = append(flows, fl.backend)
		}
	}
	f.mu.Unlock()

	// Translations first: no new connection may reach a guest being stopped.
	if nat != nil {
		if err := nat.remove(entries); err != nil {
			slog.Warn("port forward: remove kernel NAT", "err", err)
		}
	}
	// No flow opens once closed is set, so these are all of them; their
	// reply goroutines end on the closed sockets.
	for _, p := range udp {
		_ = p.conn.Close()
	}
	for _, backend := range flows {
		_ = backend.Close()
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}
	for _, client := range clients {
		_ = client.Close()
	}
	f.wg.Wait()
}
