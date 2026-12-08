//go:build e2e && linux

package e2e

import (
	"fmt"
	"os"
	"os/exec"
)

// platformPreflight checks what the suite needs of a Linux host: KVM for
// Spark, the Rust kernel and burrow, and bubblewrap for the build sandbox.
// Guest networks are switches inside the daemon, so nothing needs root.
func platformPreflight() []lack {
	var out []lack
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		out = append(out, lack{fmt.Sprintf("/dev/kvm cannot be opened (%v)", err), "sudo usermod -aG kvm \"$USER\" and restart the runner; on a VM, enable nested virtualization"})
	} else {
		_ = f.Close()
	}
	for _, f := range []struct{ path, what, fix string }{
		{suite.spark, "Spark", "scripts/spark.sh DIR, then JERBOA_E2E_SPARK=DIR/spark"},
		{suite.kernel, "the Rust kernel", "scripts/rust-kernel.sh DIR, then JERBOA_E2E_KERNEL=DIR/jkernel-$(uname -m).boot"},
		{suite.burrow, "burrow", "scripts/rust-kernel.sh DIR, then JERBOA_E2E_BURROW=DIR/burrow"},
	} {
		if _, err := os.Stat(f.path); err != nil {
			out = append(out, lack{f.what + " is not at " + f.path, f.fix})
		}
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		out = append(out, lack{"bwrap is not in PATH (the build sandbox)", "sudo apt-get install -y bubblewrap"})
	} else if msg, err := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-net", "--", "true").CombinedOutput(); err != nil {
		out = append(out, lack{fmt.Sprintf("bubblewrap cannot create a sandbox (%v: %s)", err, msg),
			"allow unprivileged user namespaces: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 (Ubuntu 24.04) or kernel.unprivileged_userns_clone=1, and persist it in /etc/sysctl.d/"})
	}
	if os.Getenv("JERBOA_E2E_SLOW") != "" && os.Geteuid() != 0 {
		if _, err := exec.Command("sudo", "-n", "true").CombinedOutput(); err != nil {
			out = append(out, lack{"not root: the full-disk scenario cannot mount a small filesystem", "run the suite as root, or give the runner user passwordless sudo"})
		}
	}
	return out
}
