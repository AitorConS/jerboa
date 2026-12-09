package hypervisor

import (
	"os"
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
		return noKVM(err)
	}
	_ = f.Close()
	return ""
}

// noKVM says why KVM is out of reach. err comes from opening /dev/kvm and
// names it.
func noKVM(err error) string {
	return "KVM is not available: " + err.Error()
}
