//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/AitorConS/jerboa/internal/network"
)

type nativeNetworkState map[string]*nativeNetworkGroup

type nativeNetworkGroup struct {
	network       *network.NativeNetwork
	refs          int
	cidr, gateway string
	members       map[string]bool
}

var nonPublicEgress = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// publicEgressAddress reports whether address is a public IPv4 address.
func publicEgressAddress(address string) bool {
	ip := net.ParseIP(address).To4()
	if ip == nil {
		return false
	}
	for _, n := range nonPublicEgress {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

func (m *nativeNetworkHost) prepareHostVM(v *VM) (func(), error) {
	key := v.Cfg.NetworkName
	ip, gateway, mask := v.Cfg.IPAddress, v.Cfg.GatewayIP, v.Cfg.SubnetMask
	if key == "" {
		key = "vm:" + v.ID
		ip = "10.0.2.15"
		gateway = "10.0.2.2"
		mask = "24"
	}
	if mask == "" {
		mask = "24"
	}
	_, subnet, err := net.ParseCIDR(ip + "/" + mask)
	if err != nil {
		return nil, fmt.Errorf("native network: %w", err)
	}
	if !subnet.Contains(net.ParseIP(gateway)) {
		return nil, fmt.Errorf("gateway %s is outside %s", gateway, subnet)
	}
	g, err := m.acquireNativeNetwork(key, subnet.String(), gateway)
	if err != nil {
		return nil, err
	}
	m.nativeMu.Lock()
	if g.members == nil {
		g.members = map[string]bool{}
	}
	if g.members[ip] {
		g.refs--
		m.nativeMu.Unlock()
		return nil, fmt.Errorf("guest IP %s is already attached", ip)
	}
	g.members[ip] = true
	m.nativeMu.Unlock()
	var ports []network.PortForward
	var link *network.NativeLink
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if link != nil {
				link.Close()
			}
			for _, p := range ports {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				_ = g.network.Unexpose(proto, net.JoinHostPort(p.BindAddr, fmt.Sprint(p.HostPort)))
			}
			m.nativeMu.Lock()
			defer m.nativeMu.Unlock()
			delete(g.members, ip)
			g.refs--
			if g.refs == 0 {
				g.network.Close()
				delete(m.nativeState, key)
			}
		})
	}
	// Setup owns a reference until success or rollback.
	failed := func(err error) (func(), error) { cleanup(); return nil, err }
	for _, p := range toNetworkPortForwards(v.Cfg.PortMaps) {
		if p.BindAddr == "" {
			p.BindAddr = "0.0.0.0"
		}
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		if err := g.network.Expose(proto, net.JoinHostPort(p.BindAddr, fmt.Sprint(p.HostPort)), net.JoinHostPort(ip, fmt.Sprint(p.GuestPort))); err != nil {
			return failed(fmt.Errorf("publish ports: %w", err))
		}
		ports = append(ports, p)
	}
	// The config is written under the VM's lock: a second Start of the same
	// VM, on its way to losing the transition, reads it.
	nativeSocket := filepath.Join(runtimeDirPath(), "net-"+v.ID+".sock")
	sum := sha256.Sum256([]byte(v.ID))
	nativeMAC := fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
	_ = os.Remove(nativeSocket)
	link, err = g.network.ListenVM(nativeSocket, ip, nativeMAC)
	if err != nil {
		return failed(err)
	}
	nativeControl := ""
	if link.Peering() {
		nativeControl = network.PeerControlPath(nativeSocket)
	}
	v.mu.Lock()
	v.Cfg.nativeSocket = nativeSocket
	v.Cfg.nativeMAC = nativeMAC
	v.Cfg.nativeControl = nativeControl
	v.mu.Unlock()
	v.mu.Lock()
	v.hostCleanup = cleanup
	v.healthAddress = ip
	v.healthDial = g.network.DialContext
	v.networkStats = link.Stats
	v.mu.Unlock()
	return cleanup, nil
}

func (m *nativeNetworkHost) acquireNativeNetwork(key, cidr, gateway string) (*nativeNetworkGroup, error) {
	m.nativeMu.Lock()
	defer m.nativeMu.Unlock()
	if m.nativeState == nil {
		m.nativeState = make(nativeNetworkState)
	}
	g := m.nativeState[key]
	if g == nil {
		n, err := network.NewNativeNetworkWithPolicy(cidr, gateway, m.guestDNS, m.nativeEgress)
		if err != nil {
			return nil, err
		}
		g = &nativeNetworkGroup{network: n, cidr: cidr, gateway: gateway}
		m.nativeState[key] = g
	} else if g.cidr != cidr || g.gateway != gateway {
		return nil, fmt.Errorf("inconsistent configuration for network %s", key)
	}
	g.refs++
	return g, nil
}
