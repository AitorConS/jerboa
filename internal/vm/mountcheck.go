//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"strings"
	"time"
)

// mountCheckInterval and mountCheckTimeout bound the post-start scan of the
// guest serial log for a volume-mount failure. They are vars so tests can shrink
// them.
var (
	mountCheckInterval = 500 * time.Millisecond
	mountCheckTimeout  = 20 * time.Second
)

// kernelMountLine matches the line the Rust kernel prints when a mount the
// host asked for is not made (crates/kernel/src/fs/mount.rs, set_up and
// report): klog's "[seconds.micros] " prefix, then "mount <path>: <why>".
// The prefix keeps a program that prints "mount ..." itself from matching.
var kernelMountLine = regexp.MustCompile(`(?m)^\[\s*\d+\.\d+\] mount (/.*?): (.*?)\r?$`)

// kernelMountNotice starts the one "mount <path>: ..." line that does not
// mean the mount failed: a read-only mount asked of a writable disk, which
// the kernel mounts as the disk is.
const kernelMountNotice = "asked for read-only"

// detectMountFailure scans captured guest serial output for the line the Rust
// kernel prints when it does not mount one of guestPaths, and returns that
// path and the kernel's reason on the first match.
//
// The kernel makes a mount point that is missing from the image, so a missing
// directory is no longer a failure. A mount still fails when the path runs
// through a file, the disk carries no file system the kernel reads, or the
// label does not match; the kernel says so on the console and starts the
// program anyway, which then writes to the VM's copy of the root disk and loses
// the data on stop. Only paths the VM attaches a volume at are reported, so a
// guest line about anything else never raises a warning.
func detectMountFailure(log []byte, guestPaths []string) (mountPoint, reason string, failed bool) {
	if len(guestPaths) == 0 {
		return "", "", false
	}
	want := make(map[string]bool, len(guestPaths))
	for _, p := range guestPaths {
		want[path.Clean(p)] = true
	}
	for _, m := range kernelMountLine.FindAllSubmatch(log, -1) {
		mp, why := string(m[1]), strings.TrimSpace(string(m[2]))
		if !want[path.Clean(mp)] || strings.HasPrefix(why, kernelMountNotice) {
			continue
		}
		return mp, why, true
	}
	return "", "", false
}

// volumeGuestPaths lists the paths the guest kernel is asked to mount a
// volume at: the volumes writeNativeFCConfig passes in opt/uni/mounts.
func volumeGuestPaths(vols []VolumeMount) []string {
	var paths []string
	for _, vol := range vols {
		if vol.Label != "" && vol.GuestPath != "" {
			paths = append(paths, vol.GuestPath)
		}
	}
	return paths
}

// watchVolumeMounts scans v's captured serial output for a volume-mount failure
// and, on the first match, records a warning on the VM (surfaced by
// `jerboa inspect`) and logs it. It converts silent data loss — a volume that
// never mounts, so the app writes to ephemeral rootfs storage lost on stop —
// into a visible signal. Because it reacts only to the kernel's own failure
// line for one of the VM's volumes, it never flags a VM whose volumes mounted.
//
// paths are the volumes' guest paths (volumeGuestPaths). It is spawned only
// for VMs that actually attach a volume, and exits on the
// first detection, when the VM stops, on ctx cancellation, or after
// mountCheckTimeout — so it never outlives the boot window it is watching.
func watchVolumeMounts(ctx context.Context, v *VM, paths []string) {
	defer recoverGoroutine("volume mount watch", v.ID)
	deadline := time.NewTimer(mountCheckTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(mountCheckInterval)
	defer ticker.Stop()
	for {
		if mp, why, failed := detectMountFailure(v.Logs(), paths); failed {
			v.AddWarning(fmt.Sprintf(
				"volume at %q did not mount (%s): writes to that path go to the VM's root disk and are lost when the VM stops",
				mp, why))
			slog.Warn("vm: volume failed to mount in guest", "vm_id", v.ID, "mount_point", mp, "reason", why)
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return
		case <-v.Done():
			return
		case <-ctx.Done():
			return
		}
	}
}
