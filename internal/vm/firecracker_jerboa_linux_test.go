//go:build linux

package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const fakeJerboaFCEnv = "JERBOA_TEST_FAKE_JERBOA_FC"

// fakeJerboaFC stands in for Firecracker running the Rust kernel: it prints
// what its configuration asks for, then answers the control channel where
// Firecracker would connect the guest's vsock connection, in the modes of
// fakeJerboaQEMU.
func fakeJerboaFC(mode string) CommandFunc {
	return func(_ context.Context, _ string, a ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHelperFakeJerboaFC$", "--"}, a...)...)
		cmd.Env = append(os.Environ(), fakeJerboaFCEnv+"="+mode)
		return cmd
	}
}

func TestHelperFakeJerboaFC(t *testing.T) {
	mode := os.Getenv(fakeJerboaFCEnv)
	if mode == "" {
		t.Skip("helper process standing in for Firecracker")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	i := slices.Index(args, "--config-file")
	data, err := os.ReadFile(args[i+1])
	if err != nil {
		fmt.Println("no config:", err)
		os.Exit(1)
	}
	var cfg fcVMConfig
	if err := json.Unmarshal(data, &cfg); err != nil || cfg.Vsock == nil {
		fmt.Println("bad config:", err)
		os.Exit(1)
	}
	fmt.Printf("kernel %s\nboot_args %q\npci %t\n", cfg.BootSource.KernelImagePath, cfg.BootSource.BootArgs, slices.Contains(args, "--enable-pci"))
	for _, d := range cfg.Drives {
		fmt.Printf("drive %s root=%t ro=%t\n", d.DriveID, d.IsRootDevice, d.IsReadOnly)
	}
	actAsJerboaGuest(fmt.Sprintf("%s_%d", cfg.Vsock.UDSPath, fcControlPort), mode)
}

func jerboaFCManager(t *testing.T, mode string) (*FirecrackerManager, string) {
	t.Helper()
	kernel := filepath.Join(t.TempDir(), "jkernel")
	require.NoError(t, os.WriteFile(kernel, arm64ELFHeader(), 0o644))
	return NewFirecrackerManager("fake-firecracker", "/nanos-kernel",
		WithFCCommandFunc(fakeJerboaFC(mode)), WithFCJerboaKernel(kernel), WithFCDiskDir(t.TempDir())), kernel
}

func jerboaFCCfg(t *testing.T) Config {
	t.Helper()
	cfg := jerboaCfg()
	cfg.Architecture = runtime.GOARCH
	cfg.ImagePath = filepath.Join(t.TempDir(), "root.img")
	require.NoError(t, os.WriteFile(cfg.ImagePath, []byte("a root filesystem"), 0o600))
	return cfg
}

func startJerboaFC(t *testing.T, m *FirecrackerManager, cfg Config) (*VM, <-chan string) {
	t.Helper()
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, m.Start(context.Background(), v.ID))
	t.Cleanup(func() { _ = m.Kill(context.Background(), v.ID) })
	v.mu.RLock()
	pipe := v.logPipeReader
	v.mu.RUnlock()
	got := make(chan string, 1)
	go func() {
		out, err := io.ReadAll(pipe)
		if err != nil {
			out = append(out, "\nerror: "+err.Error()...)
		}
		got <- string(out)
	}()
	return v, got
}

func console(t *testing.T, got <-chan string) string {
	t.Helper()
	select {
	case out := <-got:
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("the VM did not stop")
		return ""
	}
}

// A VM of the Rust kernel on Firecracker boots that kernel with its devices
// on PCI, gets its environment and volumes on the control channel over vsock
// (never on the kernel's command line), and its program's status is what
// the run ends with, Firecracker's own being 0.
func TestFirecrackerBootsTheRustKernel(t *testing.T) {
	m, kernel := jerboaFCManager(t, "exit:3")
	v, got := startJerboaFC(t, m, jerboaFCCfg(t))
	out := console(t, got)
	require.Contains(t, out, "kernel "+kernel+"\n")
	require.Contains(t, out, "pci true\n")
	require.Contains(t, out, "drive rootfs root=true ro=false\ndrive vol0 root=false ro=true\n")
	require.Contains(t, out, "env TOKEN=secret\nenv A=b\n")
	require.Contains(t, out, "mount 0 1 0 data:/data\n")
	require.NotContains(t, out, "boot_args \"console", "the C kernel's options are not the Rust kernel's")
	require.NotContains(t, strings.SplitN(out, "env ", 2)[0], "secret", "the environment stays off the command line")
	require.Contains(t, out, "error: guest exited with code 3")
	<-v.Done()
	_, err := os.Stat(fcControlPath(v.ID))
	require.ErrorIs(t, err, os.ErrNotExist, "the channel's socket goes with the VM")
}

// The C kernel's VMs keep the machine they had: no PCI, Nanos's kernel and
// options, no control channel.
func TestFirecrackerBootsTheCKernelAsBefore(t *testing.T) {
	m, _ := jerboaFCManager(t, "exit:0")
	cfg := jerboaFCCfg(t)
	cfg.ImageKernel = ""
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	p, err := m.writeFCConfig(v.ID, cfg, "/root.img")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(p) })
	var fc fcVMConfig
	readJSONFile(t, p, &fc)
	require.Equal(t, "/nanos-kernel", fc.BootSource.KernelImagePath)
	require.Contains(t, fc.BootSource.BootArgs, "environment.TOKEN=secret")
	require.Nil(t, v.control)
}

// A stop goes to the kernel on its channel, with less grace for the
// program than the stop waits for the VMM; the run then ends without an
// error.
func TestFirecrackerStopsTheRustKernelOnItsChannel(t *testing.T) {
	m, _ := jerboaFCManager(t, "stop")
	m.shutdownAPI = func(string) error {
		t.Error("the C kernel's power-down request was sent to the Rust kernel")
		return nil
	}
	v, got := startJerboaFC(t, m, jerboaFCCfg(t))
	require.NoError(t, m.Stop(context.Background(), v.ID))
	out := console(t, got)
	require.Contains(t, out, fmt.Sprintf("shutdown: grace %d ms, signal 15", fcJerboaGrace(fcStopGracePeriod).Milliseconds()))
	require.NotContains(t, out, "error:")
	<-v.Done()
	require.Equal(t, StateStopped, v.GetState())
}

func TestFirecrackerValidatesTheRustKernel(t *testing.T) {
	require.ErrorContains(t, NewFirecrackerManager("fc", "/k").ValidateImageKernel(imageKernelJerboa), "--jerboa-kernel")
	gone := NewFirecrackerManager("fc", "/k", WithFCJerboaKernel(filepath.Join(t.TempDir(), "missing")))
	err := gone.ValidateImageKernel(imageKernelJerboa)
	m, _ := jerboaFCManager(t, "exit:0")
	if runtime.GOARCH != "amd64" {
		require.ErrorContains(t, err, "Firecracker on ARM64")
		require.ErrorContains(t, m.ValidateImageKernel(imageKernelJerboa), "Firecracker on ARM64")
		return
	}
	require.ErrorContains(t, err, "not at")
	require.NoError(t, m.ValidateImageKernel(imageKernelJerboa))
}

func TestFCJerboaGraceLeavesTimeToPowerOff(t *testing.T) {
	for _, outer := range []time.Duration{time.Second, 20 * time.Second, fcStopGracePeriod} {
		g := fcJerboaGrace(outer)
		require.Greater(t, g, time.Duration(0))
		require.Less(t, g, outer)
	}
	require.Equal(t, 30*time.Second, fcJerboaGrace(40*time.Second))
}
