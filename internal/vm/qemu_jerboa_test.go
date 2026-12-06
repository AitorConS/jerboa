//go:build linux || (darwin && arm64)

package vm

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/stretchr/testify/require"
)

// arm64ELFHeader is the header of an ARM64 executable: what the daemon
// checks of a boot kernel before it starts a VM.
func arm64ELFHeader() []byte {
	h := make([]byte, 64)
	copy(h, "\x7fELF")
	h[4], h[5], h[6] = 2, 1, 1                 // 64-bit, little-endian, version 1
	binary.LittleEndian.PutUint16(h[16:], 2)   // executable
	binary.LittleEndian.PutUint16(h[18:], 183) // EM_AARCH64
	binary.LittleEndian.PutUint32(h[20:], 1)
	binary.LittleEndian.PutUint16(h[52:], 64) // header size
	return h
}

const fakeJerboaEnv = "JERBOA_TEST_FAKE_JERBOA_QEMU"

// fakeJerboaQEMU stands in for QEMU running the Rust kernel: it answers
// the control channel named on its command line as the kernel does, and
// prints what CONFIG said. Modes:
//
//	exit:N   start the program, report status N, power off
//	stop     wait for SHUTDOWN, acknowledge it, report 143, power off
func fakeJerboaQEMU(mode string, args *[]string) CommandFunc {
	return func(_ context.Context, _ string, a ...string) *exec.Cmd {
		*args = a
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHelperFakeJerboaQEMU$", "--"}, a...)...)
		cmd.Env = append(os.Environ(), fakeJerboaEnv+"="+mode)
		return cmd
	}
}

func TestHelperFakeJerboaQEMU(t *testing.T) {
	mode := os.Getenv(fakeJerboaEnv)
	if mode == "" {
		t.Skip("helper process standing in for QEMU")
	}
	var path string
	for _, a := range os.Args {
		if p, ok := strings.CutPrefix(a, "socket,id=ctl,path="); ok {
			path = p
		}
	}
	actAsJerboaGuest(path, mode)
}

// actAsJerboaGuest answers the control channel at path as the Rust kernel
// does, in mode (see fakeJerboaQEMU), and ends the process.
func actAsJerboaGuest(path, mode string) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		fmt.Println("no control channel:", err)
		os.Exit(1)
	}
	r := bufio.NewReader(conn)
	hello := ctlWriter{}
	hello.u16(1)
	hello.u32(ctlFeatureSignal)
	hello.str("fake")
	_ = writeControlFrame(conn, ctlHello, hello.b)
	typ, body, err := readControlFrame(r)
	if err != nil || typ != ctlConfig {
		fmt.Println("no CONFIG:", typ, err)
		os.Exit(1)
	}
	printConfig(body)
	_ = writeControlFrame(conn, ctlReady, nil)
	code := uint32(0)
	if n, ok := strings.CutPrefix(mode, "exit:"); ok {
		_, _ = fmt.Sscan(n, &code)
	} else {
		for {
			typ, body, err := readControlFrame(r)
			if err != nil {
				os.Exit(1)
			}
			if typ == ctlShutdown {
				fmt.Printf("shutdown: grace %d ms, signal %d\n", binary.LittleEndian.Uint32(body[8:]), body[12])
				_ = writeControlFrame(conn, ctlShutdownAck, body[:8])
				code = 143
				break
			}
		}
	}
	_ = writeControlFrame(conn, ctlExit, binary.LittleEndian.AppendUint32(nil, code))
	_ = conn.Close()
	os.Exit(0)
}

// printConfig prints CONFIG as a test reads it back.
func printConfig(body []byte) {
	r := ctlReader{b: body}
	r.u16()
	r.u32()
	r.u64()
	r.str()
	for n := r.u16(); n > 0; n-- {
		k, v := r.str(), r.str()
		fmt.Printf("env %s=%s\n", k, v)
	}
	for n := r.u16(); n > 0; n-- {
		mac := r.take(6)
		prefix := r.u8()
		addr, gw := r.take(4), r.take(4)
		mtu := r.u16()
		fmt.Printf("net %x %d.%d.%d.%d/%d via %d.%d.%d.%d mtu %d\n", mac, addr[0], addr[1], addr[2], addr[3], prefix, gw[0], gw[1], gw[2], gw[3], mtu)
	}
	for n := r.u16(); n > 0; n-- {
		kind, flags, slot := r.u8(), r.u8(), r.u8()
		fmt.Printf("mount %d %d %d %s:%s\n", kind, flags, slot, r.str(), r.str())
	}
	for n := r.u16(); n > 0; n-- {
		fmt.Printf("dns %s\n", r.str())
	}
	if err := r.done(); err != nil {
		fmt.Println("bad CONFIG:", err)
	}
}

func jerboaManager(t *testing.T, mode string, args *[]string) (*QEMUManager, string) {
	t.Helper()
	kernel := filepath.Join(t.TempDir(), "jkernel")
	require.NoError(t, os.WriteFile(kernel, arm64ELFHeader(), 0o644))
	return NewQEMUManager("fake-qemu", WithCommandFunc(fakeJerboaQEMU(mode, args)), WithJerboaKernel(kernel), WithDiskDir(t.TempDir())), kernel
}

func jerboaCfg() Config {
	return Config{
		ImagePath: "root.img", Memory: "256M", CPUs: 2, Architecture: "arm64", ImageKernel: imageKernelJerboa,
		Env:     []string{"TOKEN=secret", "A=b"},
		Volumes: []VolumeMount{{DiskPath: "/v/data.img", GuestPath: "/data", Label: "data", ReadOnly: true}},
		Attach:  true,
	}
}

func runToEnd(t *testing.T, m *QEMUManager, cfg Config) (*VM, string, error) {
	t.Helper()
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, m.Start(context.Background(), v.ID))
	v.mu.RLock()
	pipe := v.logPipeReader
	v.mu.RUnlock()
	out, readErr := io.ReadAll(pipe)
	select {
	case <-v.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the VM did not stop")
	}
	return v, string(out), readErr
}

// A VM of the Rust kernel boots that kernel on the contract's machine, gets
// its environment and volumes on the control channel (never on QEMU's
// command line), and its program's status is what the run ends with.
func TestQEMUBootsTheRustKernel(t *testing.T) {
	var args []string
	m, kernel := jerboaManager(t, "exit:3", &args)
	v, out, err := runToEnd(t, m, jerboaCfg())
	require.ErrorContains(t, err, "guest exited with code 3")
	require.Contains(t, out, "env TOKEN=secret\nenv A=b\n")
	require.Contains(t, out, "mount 0 1 0 data:/data\n")

	line := strings.Join(args, " ")
	require.Contains(t, line, "-kernel "+kernel)
	require.Contains(t, line, "virtio-blk-pci,drive=root,disable-legacy=on,addr=0x8")
	require.Contains(t, line, "virtio-blk-pci,drive=vol0,disable-legacy=on,addr=0x9")
	require.Contains(t, line, "readonly=on")
	require.Contains(t, line, "virtio-serial-pci,addr=0x1,disable-legacy=on")
	require.NotContains(t, line, "secret", "the environment stays off the command line")
	require.NotContains(t, line, "fw_cfg")
	_, err = os.Stat(controlSocketPath(v.ID))
	require.ErrorIs(t, err, os.ErrNotExist, "the channel's socket goes with the VM")
}

// A stop goes to the kernel, which ends the program and powers off; the
// run then ends without an error.
func TestQEMUStopsTheRustKernelOnItsChannel(t *testing.T) {
	var args []string
	m, _ := jerboaManager(t, "stop", &args)
	cfg := jerboaCfg()
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, m.Start(context.Background(), v.ID))
	v.mu.RLock()
	pipe := v.logPipeReader
	v.mu.RUnlock()
	got := make(chan string, 1)
	go func() { out, _ := io.ReadAll(pipe); got <- string(out) }()
	require.NoError(t, m.Stop(context.Background(), v.ID))
	select {
	case out := <-got:
		require.Contains(t, out, fmt.Sprintf("shutdown: grace %d ms, signal 15", jerboaStopGrace.Milliseconds()))
	case <-time.After(10 * time.Second):
		t.Fatal("the VM did not stop")
	}
	require.Equal(t, StateStopped, v.GetState())
}

func TestQEMUValidatesTheRustKernel(t *testing.T) {
	require.ErrorContains(t, NewQEMUManager("q").ValidateImageKernel(imageKernelJerboa), "--jerboa-kernel")
	gone := NewQEMUManager("q", WithJerboaKernel(filepath.Join(t.TempDir(), "missing")))
	require.ErrorContains(t, gone.ValidateImageKernel(imageKernelJerboa), "not at")
	var args []string
	m, _ := jerboaManager(t, "exit:0", &args)
	require.NoError(t, m.ValidateImageKernel(imageKernelJerboa))
	require.ErrorContains(t, m.ValidateImageKernel("linux"), "unknown kernel")

	cfg := jerboaCfg()
	cfg.Volumes = make([]VolumeMount, maxJerboaVolumes+1)
	_, err := m.buildJerboaCmd(context.Background(), cfg, "", "/c")
	require.ErrorContains(t, err, "at most 7 volumes")
}

func TestJerboaControlConfigNetwork(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the TAP network is Linux's")
	}
	cfg := jerboaCfg()
	cfg.NetworkName, cfg.IPAddress, cfg.GatewayIP, cfg.SubnetMask = "n", "172.20.0.5", "172.20.0.1", "16"
	c, err := jerboaControlConfig(cfg)
	require.NoError(t, err)
	require.Len(t, c.Nets, 1)
	require.Equal(t, [4]byte{172, 20, 0, 5}, c.Nets[0].Addr)
	require.Equal(t, uint8(16), c.Nets[0].Prefix)
	// The bridge's MTU, as the C kernel gets it; not the 1500 that left
	// the Rust kernel with six times the packets.
	require.Equal(t, uint16(netconst.BridgeMTU), c.Nets[0].MTU)
	require.Equal(t, []string{"172.20.0.1"}, c.DNS)
	cfg.SubnetMask = "40"
	_, err = jerboaControlConfig(cfg)
	require.Error(t, err)
}

// The Rust kernel is built for the host's architecture, so on an ARM64 Linux
// host it is run by the ARM64 QEMU, not the x86 one the daemon defaults to
// for the C kernel.
func TestJerboaRunsOnTheHostsQEMU(t *testing.T) {
	want := map[string]string{
		"qemu-system-x86_64":            "qemu-system-x86_64",
		"/opt/q/bin/qemu-system-x86_64": "/opt/q/bin/qemu-system-x86_64",
		"/opt/q/my-qemu":                "/opt/q/my-qemu",
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		want["qemu-system-x86_64"] = "qemu-system-aarch64"
		want["/opt/q/bin/qemu-system-x86_64"] = "/opt/q/bin/qemu-system-aarch64"
	}
	for bin, run := range want {
		require.Equal(t, run, NewQEMUManager(bin).jerboaQEMUBin(), bin)
	}
}
