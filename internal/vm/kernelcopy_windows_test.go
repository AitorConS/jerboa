//go:build windows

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

// A VM boots a copy of the kernel in its own configuration directory, not
// the installed file: Spark changes the access list of the file it boots,
// which a standard user may not do to a file under Program Files. The copy
// goes with the configuration, and the installed kernel is left as it was.
func TestSparkBootsACopyOfTheKernelInTheVMsDirectory(t *testing.T) {
	installed := filepath.Join(t.TempDir(), "jkernel")
	require.NoError(t, os.WriteFile(installed, []byte("the kernel"), 0o600))
	before, err := os.Stat(installed)
	require.NoError(t, err)
	m := NewFirecrackerManager("spark-missing", installed, WithFCCommandFunc(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, filepath.Join(t.TempDir(), "spark-missing.exe"))
	}))

	p, err := m.writeNativeFCConfig("test", Config{Memory: "256M", CPUs: 1, ImageKernel: imageKernelJerboa}, `C:\private-root.img`)
	require.NoError(t, err)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var c nativeFCConfig
	require.NoError(t, json.Unmarshal(data, &c))
	require.Equal(t, filepath.Join(filepath.Dir(p), "jkernel"), c.BootSource.Kernel)
	booted, err := os.ReadFile(c.BootSource.Kernel)
	require.NoError(t, err)
	require.Equal(t, "the kernel", string(booted))

	// Two VMs never share a copy.
	q, err := m.writeNativeFCConfig("other", Config{Memory: "256M", CPUs: 1, ImageKernel: imageKernelJerboa}, `C:\private-root.img`)
	require.NoError(t, err)
	t.Cleanup(func() { cleanupFCConfig(q) })
	require.NotEqual(t, filepath.Dir(p), filepath.Dir(q))

	cleanupFCConfig(p)
	_, err = os.Stat(c.BootSource.Kernel)
	require.ErrorIs(t, err, os.ErrNotExist, "the copy goes with the VM's configuration")
	after, err := os.Stat(installed)
	require.NoError(t, err)
	require.Equal(t, before.ModTime(), after.ModTime())
	require.Equal(t, before.Size(), after.Size())
}

// A kernel that cannot be read stops the boot before Spark runs, and leaves
// no configuration directory behind.
func TestSparkKernelCopyFailureLeavesNothing(t *testing.T) {
	m := NewFirecrackerManager("spark-missing", filepath.Join(t.TempDir(), "missing"))
	tmp := t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	_, err := m.writeNativeFCConfig("test", Config{Memory: "256M", CPUs: 1, ImageKernel: imageKernelJerboa}, `C:\private-root.img`)
	require.ErrorContains(t, err, "open the kernel")
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, left)
}
