//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import "sync/atomic"

// Memory reclaim gives a Rust-kernel guest a virtio-balloon with free page
// reporting, when Spark announces it. The guest reports the pages it frees
// and Spark releases their host memory, so a VM's host footprint follows
// what the guest uses instead of staying at its peak. The balloon is never
// inflated: no daemon policy takes memory the guest is using.

// memoryReclaimOff is the daemon-wide switch, read when a VM starts.
var memoryReclaimOff atomic.Bool

// SetMemoryReclaim enables or disables memory reclaim for VMs started from
// now on. It is on by default. Call once at daemon startup.
func SetMemoryReclaim(enabled bool) { memoryReclaimOff.Store(!enabled) }

// MemoryReclaim reports whether VMs started now get memory reclaim.
func MemoryReclaim() bool { return !memoryReclaimOff.Load() }
