//go:build linux || (windows && amd64)

package network

import (
	"net"
	"sync/atomic"
)

// Direct VM-to-VM links are made of descriptor passing between Spark
// processes, which only the macOS switch does: Windows has no SCM_RIGHTS, and
// on Linux every frame between VMs crosses the switch too.
const peerPromoteFrames = 32

type peering struct{}

// peerMember is never created here; the counters keep NativeLink.Stats shared.
type peerMember struct{ tx, rx atomic.Uint64 }

func newPeering() *peering { return nil }

func (p *peering) register(net.HardwareAddr, net.IP) *peerMember { return nil }

func (p *peering) unregister(*peerMember) {}

func (p *peering) serve(*peerMember, net.Listener) {}

func (p *peering) observe(*peerMember, [6]byte) {}
