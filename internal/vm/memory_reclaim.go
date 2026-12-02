//go:build linux || (darwin && arm64)

package vm

import (
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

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
// when memory reclaim is off or the QEMU binary has no free page reporting
// (before QEMU 5.1), which would refuse to start with the property.
func qemuBalloonArgs(qemuBin string) []string {
	if !MemoryReclaim() || !qemuFreePageReporting(qemuBin) {
		return nil
	}
	return []string{"-device", qemuBalloonDevice}
}

// qemuFreePageReporting reports whether qemuBin's balloon device supports
// free page reporting, asked once per daemon like the sandbox probe.
var qemuFreePageReporting = func(qemuBin string) bool {
	balloonProbe.Do(func() {
		probe := exec.Command(qemuBin, "-device", "virtio-balloon-pci,help") //nolint:gosec,noctx // configured QEMU binary, short probe
		probe.Env = childproc.Minimal()
		out, err := probe.Output()
		balloonProbeOK = parseQEMUBalloonHelp(string(out))
		if err != nil || !balloonProbeOK {
			slog.Warn("QEMU balloon device has no free page reporting; guests keep the memory they free", "qemu", qemuBin, "err", err)
		}
	})
	return balloonProbeOK
}

var (
	balloonProbe   sync.Once
	balloonProbeOK bool
)

// parseQEMUBalloonHelp reports whether the output of
// "qemu -device virtio-balloon-pci,help" lists the free-page-reporting
// property.
func parseQEMUBalloonHelp(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "free-page-reporting=") {
			return true
		}
	}
	return false
}
