//go:build windows && amd64

package network

import (
	"net"
	"sync/atomic"
)

// Windows has no descriptor passing (SCM_RIGHTS), which direct VM-to-VM
// links are made of: every frame between VMs crosses the switch.
const peerPromoteFrames = 32

type peering struct{}

// peerMember is never created here; the counters keep NativeLink.Stats shared.
type peerMember struct{ tx, rx atomic.Uint64 }

func newPeering() *peering { return nil }

func (p *peering) register(net.HardwareAddr, net.IP) *peerMember { return nil }

func (p *peering) unregister(*peerMember) {}

func (p *peering) serve(*peerMember, net.Listener) {}

func (p *peering) observe(*peerMember, [6]byte) {}
