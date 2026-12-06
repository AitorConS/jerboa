//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/AitorConS/jerboa/internal/netconst"
)

// A VM of the Rust kernel on QEMU: the machine of contract/machine.md (the
// control channel in PCI slot 1, the network card in 2, the balloon in 4,
// the root disk in 8 and the volumes from 9), the kernel loaded directly,
// and its configuration on the control channel, which the daemon answers.

// WithJerboaKernel lets QEMU boot images built for the Rust kernel, with
// the kernel at path.
func WithJerboaKernel(path string) Option {
	return func(m *QEMUManager) { m.jerboaKernel = path }
}

// Slots of the contract's machine.
const (
	slotControl = 1
	slotNet     = 2
	slotRNG     = 3
	slotBalloon = 4
	slotRoot    = 8
	slotVolume  = 9
	// maxJerboaVolumes are the slots from slotVolume to 15.
	maxJerboaVolumes = 7
)

// jerboaStopGrace is what the program is given to end after SIGTERM: less
// than the manager waits for QEMU, so the kernel has time to settle the
// disks and power off before it is killed.
const jerboaStopGrace = gracePeriod - 10*time.Second

func (m *QEMUManager) validateJerboaKernel() error {
	if m.jerboaKernel == "" {
		return fmt.Errorf("the image is for the jerboa kernel and this daemon has none; start jerboad with --jerboa-kernel PATH")
	}
	if info, err := os.Stat(m.jerboaKernel); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("the image is for the jerboa kernel, which is not at %s", m.jerboaKernel)
	}
	return nil
}

// controlSocketPath is where QEMU finds a VM's control channel: in the
// private runtime dir, next to its QMP socket.
func controlSocketPath(id string) string {
	return filepath.Join(qmpRuntimeDir(), "ctl-"+id)
}

// jerboaMachine is QEMU's machine, accelerator and CPU for the host.
func jerboaMachine() []string {
	if runtime.GOOS == "darwin" {
		return []string{"-machine", "virt,gic-version=3,highmem=on", "-accel", "hvf", "-cpu", "host"}
	}
	machine := []string{"-machine", "q35"}
	if runtime.GOARCH == "arm64" {
		machine = []string{"-machine", "virt,gic-version=3"}
	}
	accel := kvmAccelArgs()
	if len(accel) == 0 {
		accel = []string{"-accel", "tcg", "-cpu", "max"}
	}
	return append(machine, accel...)
}

// jerboaQEMUBin is the QEMU that runs the Rust kernel: the host's own
// architecture, since the kernel is built for it. On an ARM64 Linux host the
// daemon's default QEMU is the x86 one the C kernel needs, so the ARM64
// binary beside it is used instead; a QEMU named with --qemu is kept.
func (m *QEMUManager) jerboaQEMUBin() string {
	const x86 = "qemu-system-x86_64"
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" || filepath.Base(m.qemuBin) != x86 {
		return m.qemuBin
	}
	if m.qemuBin == x86 {
		return "qemu-system-aarch64"
	}
	return filepath.Join(filepath.Dir(m.qemuBin), "qemu-system-aarch64")
}

// buildJerboaCmd is QEMU's command line for a VM of the Rust kernel.
func (m *QEMUManager) buildJerboaCmd(ctx context.Context, cfg Config, qmpAddr, control string) (*exec.Cmd, error) {
	if len(cfg.Volumes) > maxJerboaVolumes {
		return nil, fmt.Errorf("the jerboa kernel's machine takes at most %d volumes", maxJerboaVolumes)
	}
	args := jerboaMachine()
	args = append(args,
		"-m", cfg.Memory,
		"-kernel", m.jerboaKernel,
		"-display", "none", "-serial", "stdio", "-monitor", "none", "-no-reboot",
		// Slot 1 is where QEMU puts a display or a card of its own unless
		// told not to.
		"-vga", "none", "-nic", "none",
	)
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		// The program's status also reaches QEMU's through this port.
		args = append(args, "-device", "isa-debug-exit,iobase=0x501,iosize=1")
	}
	if cfg.CPUs > 0 {
		args = append(args, "-smp", strconv.Itoa(cfg.CPUs))
	}
	root := "file=" + qemuOptValue(cfg.ImagePath) + ",format=raw,if=none,id=root" + bootDiskSnapshotOpt(cfg) + qemuDriveIOOpts(cfg)
	if cfg.DiskIOPS > 0 {
		root += fmt.Sprintf(",throttling.iops-total=%d", cfg.DiskIOPS)
	}
	if cfg.DiskBPS > 0 {
		root += fmt.Sprintf(",throttling.bps-total=%d", cfg.DiskBPS)
	}
	args = append(args, "-drive", root, "-device", fmt.Sprintf("virtio-blk-pci,drive=root,disable-legacy=on,addr=%#x", slotRoot))
	for i, vol := range cfg.Volumes {
		drive := fmt.Sprintf("file=%s,format=raw,if=none,id=vol%d", qemuOptValue(vol.DiskPath), i)
		if vol.ReadOnly {
			drive += ",readonly=on"
		}
		drive += qemuVolumeCacheOpts(cfg) + qemuDriveIOOpts(cfg)
		args = append(args, "-drive", drive,
			"-device", fmt.Sprintf("virtio-blk-pci,drive=vol%d,disable-legacy=on,addr=%#x", i, slotVolume+i))
	}
	args = append(args,
		// A message for each queue and the configuration's.
		"-device", fmt.Sprintf("virtio-serial-pci,addr=%#x,disable-legacy=on,vectors=4", slotControl),
		"-chardev", "socket,id=ctl,path="+qemuOptValue(control),
		"-device", "virtconsole,chardev=ctl",
		"-device", fmt.Sprintf("virtio-rng-pci,addr=%#x,disable-legacy=on", slotRNG),
	)
	if netdev := jerboaNetdev(cfg); netdev != "" {
		args = append(args, "-netdev", netdev,
			"-device", fmt.Sprintf("virtio-net-pci,netdev=net0,addr=%#x,disable-legacy=on,mac=%s", slotNet, jerboaMAC(cfg)))
	}
	qemu := m.jerboaQEMUBin()
	if MemoryReclaim() && qemuFreePageReporting(qemu) {
		args = append(args, "-device", fmt.Sprintf("virtio-balloon-pci,addr=%#x,disable-legacy=on,free-page-reporting=on,vectors=5", slotBalloon))
	}
	if qmpAddr != "" {
		args = append(args, "-qmp", qmpAddr+",server,nowait")
	}
	return m.mkCmd(ctx, qemu, args...), nil
}

// jerboaNetdev is the VM's network backend: the TAP of its network on
// Linux, the daemon's userspace network on macOS; empty for none.
func jerboaNetdev(cfg Config) string {
	switch {
	case runtime.GOOS == "darwin" && cfg.nativeSocket != "":
		return "stream,id=net0,addr.type=unix,addr.path=" + qemuOptValue(cfg.nativeSocket) + ",server=off,reconnect-ms=1000"
	case runtime.GOOS == "linux" && cfg.NetworkName != "":
		return "tap,id=net0,ifname=" + cfg.tapDevice() + ",script=no,downscript=no"
	}
	return ""
}

func jerboaMAC(cfg Config) string {
	if runtime.GOOS == "darwin" && cfg.nativeMAC != "" {
		return cfg.nativeMAC
	}
	return guestMACFromIP(cfg.IPAddress)
}

// jerboaControlConfig is the CONFIG of a VM: its environment, its
// interface and name server, and its volumes by label.
func jerboaControlConfig(cfg Config) (controlConfig, error) {
	c := controlConfig{Env: cfg.Env}
	if jerboaNetdev(cfg) != "" {
		ip, gw, mask := cfg.IPAddress, cfg.GatewayIP, cfg.SubnetMask
		if runtime.GOOS == "darwin" && cfg.NetworkName == "" {
			// The private network every macOS VM has.
			ip, gw, mask = "10.0.2.15", "10.0.2.2", "24"
		}
		if mask == "" {
			mask = "24"
		}
		n, err := controlInterface(jerboaMAC(cfg), ip, gw, mask)
		if err != nil {
			return controlConfig{}, err
		}
		c.Nets = []controlNet{n}
		// The daemon answers names at the gateway.
		c.DNS = []string{gw}
	}
	for _, vol := range cfg.Volumes {
		if vol.Label == "" || vol.GuestPath == "" {
			continue
		}
		c.Mounts = append(c.Mounts, controlMount{Kind: 0, ReadOnly: vol.ReadOnly, Label: vol.Label, Path: vol.GuestPath})
	}
	return c, nil
}

func controlInterface(mac, ip, gw, mask string) (controlNet, error) {
	var n controlNet
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return n, fmt.Errorf("guest MAC %q: %w", mac, err)
	}
	if len(hw) != 6 {
		return n, fmt.Errorf("guest MAC %q: %d bytes, not 6", mac, len(hw))
	}
	copy(n.MAC[:], hw)
	addr := net.ParseIP(ip).To4()
	if addr == nil {
		return n, fmt.Errorf("guest address %q is not IPv4", ip)
	}
	copy(n.Addr[:], addr)
	if gateway := net.ParseIP(gw).To4(); gateway != nil {
		copy(n.Gateway[:], gateway)
	}
	prefix, err := strconv.Atoi(mask)
	if err != nil || prefix < 1 || prefix > 30 {
		return n, fmt.Errorf("guest network prefix %q", mask)
	}
	n.Prefix = uint8(prefix)
	n.MTU = jerboaMTU()
	return n, nil
}

// jerboaMTU is the MTU of the network a VM's card is on: the Go switch's
// on macOS, the bridge's on Linux, as the C kernel is told. The kernel
// takes it up to what its card can receive, 1500 on a card without
// mergeable receive buffers.
func jerboaMTU() uint16 {
	if runtime.GOOS == "darwin" {
		return netconst.NativeMTU
	}
	return netconst.BridgeMTU
}

// controlExitCode is the program's status the guest sent, if it did.
func controlExitCode(h *controlHost) (int, bool) {
	if h == nil {
		return 0, false
	}
	return h.ExitCode()
}
