package hypervisor

import (
	"os"
	"strings"
)

// unsupported says why this host cannot run Spark, or "". Spark needs KVM,
// read-write by the daemon's user; guest networking runs in the daemon and
// in Spark, so no network capability is needed.
func unsupported() string {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if os.IsPermission(err) {
		return "this user may not use KVM (/dev/kvm: permission denied): add it to the kvm group, then log in again"
	}
	if err != nil {
		return noKVM(err, os.IsNotExist(err) && underWSL())
	}
	_ = f.Close()
	return ""
}

// noKVM says why KVM is out of reach. Inside WSL2 a missing /dev/kvm means
// Windows does not pass virtualization through, which the user can change.
func noKVM(err error, wsl bool) string {
	if wsl {
		return `KVM is not available: set nestedVirtualization=true under [wsl2] in %USERPROFILE%\.wslconfig, then run "wsl --shutdown"`
	}
	return "KVM is not available (/dev/kvm: " + err.Error() + ")"
}

// underWSL reports whether this kernel is a WSL2 one.
func underWSL() bool {
	version, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(version)), "microsoft")
}
