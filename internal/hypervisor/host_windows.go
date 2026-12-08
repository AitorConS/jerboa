//go:build windows

package hypervisor

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// enableWHP is the one step that needs an administrator.
const enableWHP = `enable it as administrator with "Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All" and restart Windows`

// unsupported reports why Spark cannot run VMs on this Windows: it needs an
// x86_64 machine and the Windows Hypervisor Platform, installed and running.
func unsupported() string {
	if runtime.GOARCH != "amd64" {
		return "Spark on Windows needs an x86_64 machine"
	}
	whp := windows.NewLazySystemDLL("WinHvPlatform.dll")
	getCapability := whp.NewProc("WHvGetCapability")
	if err := getCapability.Find(); err != nil {
		return "the Windows Hypervisor Platform feature is not installed: " + enableWHP
	}
	// WHvCapabilityCodeHypervisorPresent (0) answers a BOOL.
	var present, written uint32
	hr, _, _ := getCapability.Call(0, uintptr(unsafe.Pointer(&present)), unsafe.Sizeof(present), uintptr(unsafe.Pointer(&written)))
	return whpProblem(uint32(hr), present)
}

// whpProblem explains a WHvGetCapability answer: hr is its HRESULT and
// present the hypervisor-present capability.
func whpProblem(hr, present uint32) string {
	if hr != 0 {
		return "the Windows Hypervisor Platform did not answer (HRESULT 0x" + hex32(hr) + "): " + enableWHP
	}
	if present == 0 {
		return "the Windows Hypervisor Platform is installed but the hypervisor is not running: " +
			"turn on virtualization (VT-x/AMD-V) in the firmware, or nested virtualization when Windows is itself a VM, and restart Windows"
	}
	return ""
}

func hex32(v uint32) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = digits[v&0xf]
		v >>= 4
	}
	return string(b)
}
