package vm

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const sparkV1 = `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"profiles":["v1","legacy"],"memory_reclaim":true}`

// sparkWithJerboaKernel is a Spark that answers --capabilities, and a
// daemon given the Rust kernel at a file that exists.
func sparkWithJerboaKernel(t *testing.T, capabilities string) (*FirecrackerManager, string) {
	t.Helper()
	kernel := filepath.Join(t.TempDir(), "jkernel")
	require.NoError(t, os.WriteFile(kernel, []byte("ELF"), 0o644))
	m := NewFirecrackerManager("fc", "/c-kernel", WithFCJerboaKernel(kernel), WithFCCommandFunc(func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `echo "$CAPS"`, "fc"}, args...)...)
		cmd.Env = append(os.Environ(), "CAPS="+capabilities)
		return cmd
	}))
	return m, kernel
}

// An image for the Rust kernel boots that kernel in Spark's v1 profile,
// where the settings the daemon writes reach the guest on the control
// channel; an image of the C kernel boots as before.
func TestSparkBootsTheKernelTheImageIsFor(t *testing.T) {
	m, kernel := sparkWithJerboaKernel(t, sparkV1)
	for _, tc := range []struct {
		image   string
		kernel  string
		profile string
	}{
		{"", "/c-kernel", ""},
		{imageKernelJerboa, kernel, "v1"},
	} {
		p, err := m.writeFCConfig("test", Config{Memory: "256M", CPUs: 1, ImageKernel: tc.image, Env: []string{"A=b"}}, "/private-root.img")
		require.NoError(t, err)
		t.Cleanup(func() { cleanupFCConfig(p) })
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		var c nativeFCConfig
		require.NoError(t, json.Unmarshal(data, &c))
		require.Equal(t, tc.kernel, c.BootSource.Kernel)
		require.Equal(t, tc.profile, c.Profile)
		require.Equal(t, tc.image == imageKernelJerboa, c.Machine.MemoryReclaim,
			"the Rust kernel gives back the memory it frees")
		env, err := os.ReadFile(c.Firmware["opt/uni/env"])
		require.NoError(t, err)
		require.Equal(t, "A=b", string(env), "the same settings for either kernel")
		if tc.profile == "" {
			require.NotContains(t, string(data), `"profile"`, "a C kernel VM is configured as before")
		}
	}
}

// Where the Rust kernel cannot boot the daemon says why before anything
// starts.
func TestSparkRefusesTheRustKernelWithAReason(t *testing.T) {
	m, _ := sparkWithJerboaKernel(t, sparkV1)
	require.NoError(t, m.ValidateImageKernel(imageKernelJerboa))
	require.NoError(t, m.ValidateImageKernel(""))
	require.ErrorContains(t, m.ValidateImageKernel("linux"), "unknown kernel")

	old, _ := sparkWithJerboaKernel(t, `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4}`)
	require.ErrorContains(t, old.ValidateImageKernel(imageKernelJerboa), "v1 profile")

	none := NewFirecrackerManager("fc", "/c-kernel")
	require.ErrorContains(t, none.ValidateImageKernel(imageKernelJerboa), "--jerboa-kernel")

	gone := NewFirecrackerManager("fc", "/c-kernel", WithFCJerboaKernel(filepath.Join(t.TempDir(), "missing")))
	require.ErrorContains(t, gone.ValidateImageKernel(imageKernelJerboa), "not at")

	require.ErrorContains(t, NewQEMUManager("qemu").ValidateImageKernel(imageKernelJerboa), "--jerboa-kernel")
}

// A VM of the Rust kernel takes volumes: the daemon has readied them as
// Burrow, and Spark tells the kernel to mount each by its label, read-only
// where asked.
func TestSparkGivesTheRustKernelItsVolumes(t *testing.T) {
	m, kernel := sparkWithJerboaKernel(t, sparkV1)
	require.NoError(t, os.WriteFile(kernel, arm64ELFHeader(), 0o644))
	cfg := Config{Memory: "256M", CPUs: 1, Architecture: "arm64", ImageKernel: imageKernelJerboa,
		Volumes: []VolumeMount{
			{DiskPath: "/v/data.img", Label: "data", GuestPath: "/data"},
			{DiskPath: "/v/seeds.img", Label: "seeds", GuestPath: "/seeds", ReadOnly: true},
		}}
	require.NoError(t, m.validateFCPlatform(cfg))
	p, err := m.writeFCConfig("test", cfg, "/private-root.img")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(p) })
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Len(t, c.Drives, 3)
	require.Equal(t, "/v/seeds.img", c.Drives[2].PathOnHost)
	require.True(t, c.Drives[2].IsReadOnly)
	mounts, err := os.ReadFile(c.Firmware["opt/uni/mounts"])
	require.NoError(t, err)
	require.Equal(t, "data:/data\nseeds:/seeds", string(mounts))
}

// With memory reclaim switched off for the daemon, no VM gets the balloon.
func TestSparkMemoryReclaimFollowsTheDaemon(t *testing.T) {
	m, _ := sparkWithJerboaKernel(t, sparkV1)
	SetMemoryReclaim(false)
	t.Cleanup(func() { SetMemoryReclaim(true) })
	p, err := m.writeFCConfig("test", Config{Memory: "256M", CPUs: 1, ImageKernel: imageKernelJerboa}, "/private-root.img")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(p) })
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	require.NotContains(t, string(data), "memory_reclaim")
}

// A Spark that does not announce the balloon rejects a config that asks for
// it, so its VMs of the Rust kernel boot without one.
func TestSparkWithoutTheBalloonIsNotAskedForIt(t *testing.T) {
	m, _ := sparkWithJerboaKernel(t, `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":4,"profiles":["v1","legacy"]}`)
	p, err := m.writeFCConfig("test", Config{Memory: "256M", CPUs: 1, ImageKernel: imageKernelJerboa}, "/private-root.img")
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(p) })
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Contains(t, string(data), `"profile": "v1"`)
	require.NotContains(t, string(data), "memory_reclaim")
}

func TestSnapshotOfARustKernelVMIsRefused(t *testing.T) {
	err := snapshotPlatformEligible(Config{ImageKernel: imageKernelJerboa})
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
	require.NoError(t, snapshotPlatformEligible(Config{}))
}
