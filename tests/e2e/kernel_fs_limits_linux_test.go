//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/stretchr/testify/require"
)

// TestKernelFilesystemLimits boots tests/guest/fs_limits.c on the kernel under
// test: symbolic links are followed at most 40 times per path (a deep nested
// chain fails with ELOOP instead of overflowing the kernel stack), and on a
// read-only root utime*() and setxattr() fail with EROFS.
func TestKernelFilesystemLimits(t *testing.T) {
	requireBinary(t, "qemu-system-x86_64")
	prog := t.TempDir() + "/fs_limits"
	cmd := exec.Command("gcc", "-O2", "-Wall", "-Wextra", "-static", "-o", prog, "../guest/fs_limits.c")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run(), "failed to compile fs_limits.c")

	for _, tc := range []struct {
		mode, marker string
		tuple        []string
	}{
		{"links", "FS LINKS PASS", nil},
		{"readonly", "FS READONLY PASS", []string{"-t", "(readonly_rootfs:t)"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			img := buildImageWith(t, image.BuildConfig{BinaryPath: prog, Args: []string{tc.mode}}, tc.tuple...)
			output := runQEMU(t, img, 120*time.Second)
			require.Contains(t, output, tc.marker, "guest output:\n%s", output)
		})
	}
}

// buildImageWith is buildImage with the manifest of cfg and extra mkfs
// arguments.
func buildImageWith(t *testing.T, cfg image.BuildConfig, mkfsArgs ...string) string {
	t.Helper()
	mkfs := "../../kernel/output/tools/bin/mkfs"
	if _, err := os.Stat(mkfs); err != nil {
		missing(t, "kernel not built: %s not found (run make kernel && make -C kernel tools first)", mkfs)
	}
	out := t.TempDir() + "/test.img"
	args := append([]string{"-s", "64M", "-b", "../../kernel/output/platform/pc/boot/boot.img",
		"-k", "../../kernel/output/platform/pc/bin/kernel.img"}, mkfsArgs...)
	cmd := exec.Command(mkfs, append(args, out)...)
	cmd.Stdin = strings.NewReader(image.BuildManifest(cfg))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run(), "mkfs failed")
	return out
}
