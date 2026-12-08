//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AitorConS/jerboa/internal/childproc"
)

// Memory reclaim attaches a virtio-balloon device with free page reporting to
// Linux Firecracker and QEMU guests. The guest kernel reports the 2 MB pages
// it frees and the VMM releases their host memory, so a VM's host footprint
// follows what the guest uses instead of staying at its peak. The balloon is
// never inflated: no daemon policy takes memory the guest is using.
// Deflate-on-OOM is set so that a balloon inflated by hand through the VMM
// gives its memory back before the guest runs out.

// memoryReclaimOff is the daemon-wide switch, read when a VM starts.
var memoryReclaimOff atomic.Bool

// SetMemoryReclaim enables or disables memory reclaim for VMs started from
// now on. It is on by default. Call once at daemon startup.
func SetMemoryReclaim(enabled bool) { memoryReclaimOff.Store(!enabled) }

// MemoryReclaim reports whether VMs started now get memory reclaim.
func MemoryReclaim() bool { return !memoryReclaimOff.Load() }

// fcBalloon is Firecracker's balloon device configuration.
type fcBalloon struct {
	AmountMib             int  `json:"amount_mib"`
	DeflateOnOOM          bool `json:"deflate_on_oom"`
	StatsPollingIntervalS int  `json:"stats_polling_interval_s"`
	FreePageReporting     bool `json:"free_page_reporting"`
}

// fcBalloonConfig returns the balloon device of a Linux Firecracker VM, or
// nil when memory reclaim is off. Statistics stay off: polling them would
// wake an idle guest for numbers nothing reads.
func fcBalloonConfig() *fcBalloon {
	if !MemoryReclaim() {
		return nil
	}
	return &fcBalloon{DeflateOnOOM: true, FreePageReporting: true}
}

// qemuBalloonDevice is the QEMU balloon device. It sets vectors=5 because
// the Nanos virtio PCI transport needs an MSI-X vector for the configuration
// and one per queue (inflate, deflate, statistics, free page reporting), and
// with QEMU's default of 2 the guest cannot attach the device.
const qemuBalloonDevice = "virtio-balloon-pci,free-page-reporting=on,deflate-on-oom=on,vectors=5"

// qemuBalloonArgs returns the QEMU arguments of the balloon device, or none
// when memory reclaim is off or the QEMU binary's balloon device lacks free
// page reporting (before QEMU 5.1) or a vectors property: QEMU refuses to
// start with a property its device does not have, and without vectors=5 the
// guest cannot attach the device.
func qemuBalloonArgs(qemuBin string) []string {
	if !MemoryReclaim() || !qemuFreePageReporting(qemuBin) {
		return nil
	}
	return []string{"-device", qemuBalloonDevice}
}

// QEMUSupportsMemoryReclaim reports whether qemuBin's balloon device has
// the properties memory reclaim needs, so VMs it runs get the balloon device.
func QEMUSupportsMemoryReclaim(qemuBin string) bool {
	return qemuFreePageReporting(qemuBin)
}

// qemuBalloonProbeTimeout bounds the capability probe, which runs on the VM
// start path.
const qemuBalloonProbeTimeout = 10 * time.Second

// qemuFreePageReporting reports whether qemuBin's balloon device supports
// free page reporting. The answer QEMU gives is kept for the daemon's
// lifetime; a probe that could not run (a timeout, a failed exec) is not, and
// the next VM start asks again.
var qemuFreePageReporting = func(qemuBin string) bool {
	balloonProbe.mu.Lock()
	defer balloonProbe.mu.Unlock()
	if balloonProbe.done {
		return balloonProbe.ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), qemuBalloonProbeTimeout)
	defer cancel()
	probe := exec.CommandContext(ctx, qemuBin, "-device", "virtio-balloon-pci,help") //nolint:gosec // configured QEMU binary, short probe
	probe.Env = childproc.Minimal()
	out, err := probe.Output()
	if err != nil {
		slog.Warn("could not ask QEMU whether its balloon device has free page reporting; this VM keeps the memory it frees", "qemu", qemuBin, "err", err)
		return false
	}
	balloonProbe.done = true
	balloonProbe.ok = parseQEMUBalloonHelp(string(out))
	if !balloonProbe.ok {
		slog.Warn("QEMU balloon device has no free page reporting or no vectors property; guests keep the memory they free", "qemu", qemuBin)
	}
	return balloonProbe.ok
}

var balloonProbe struct {
	mu   sync.Mutex
	done bool
	ok   bool
}

// parseQEMUBalloonHelp reports whether the output of
// "qemu -device virtio-balloon-pci,help" lists both properties
// qemuBalloonDevice sets beyond deflate-on-oom: free-page-reporting and
// vectors. Some QEMU builds have the first but not the second, and refuse to
// start with "Property 'virtio-balloon-pci.vectors' not found".
func parseQEMUBalloonHelp(out string) bool {
	var reporting, vectors bool
	for _, line := range strings.Split(out, "\n") {
		switch l := strings.TrimSpace(line); {
		case strings.HasPrefix(l, "free-page-reporting="):
			reporting = true
		case strings.HasPrefix(l, "vectors="):
			vectors = true
		}
	}
	return reporting && vectors
}
