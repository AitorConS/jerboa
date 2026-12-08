//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/AitorConS/jerboa/internal/diskclone"
)

// prepareBootDisk creates dst as the VM's private, writable boot disk from the
// shared store image at src. It uses a copy-on-write clone when the filesystem
// supports one and a hole-preserving copy otherwise, so starting a VM no longer
// writes the whole image.
//
// TrustedImageFunc reports whether the store disk at path holds exactly digest
// without reading it: the store hashed it once and it is the same, unmodified
// file since (see image.Store.Trusted).
type TrustedImageFunc func(path, digest string) bool

// When digest is set, the private disk itself is hashed after it is created.
// A clone is a point-in-time copy, so this verifies exactly the bytes the VM
// boots from, even if the source changed during a fallback copy. The hash is
// skipped when trusted confirms, after the copy, that the source is still the
// verified, unmodified store file, so the copy holds the verified bytes. The
// verified disk is then extended to minSize when it is smaller (the image's
// disk_size), which only changes the length of a sparse file. On any error
// dst is removed.
func prepareBootDisk(dst, src, digest string, minSize int64, trusted TrustedImageFunc) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("create boot disk dir: %w", err)
	}
	method, err := diskclone.Clone(dst, src)
	if err != nil {
		return fmt.Errorf("create boot disk: %w", err)
	}
	if digest != "" && (trusted == nil || !trusted(src, digest)) {
		got, err := diskclone.HashFile(dst)
		if err != nil {
			_ = os.Remove(dst)
			return fmt.Errorf("verify boot disk: %w", err)
		}
		if got != digest {
			_ = os.Remove(dst)
			return fmt.Errorf("boot image integrity mismatch")
		}
	}
	if err := extendDisk(dst, minSize); err != nil {
		_ = os.Remove(dst)
		return err
	}
	slog.Debug("vm: prepared private boot disk", "path", dst, "method", method)
	return nil
}

// diskSizeAlign is the granularity a boot disk is extended to: the TFS log
// extension size, which is also what mkfs padded images to.
const diskSizeAlign = 512 << 10

// extendDisk grows a disk smaller than minSize bytes to minSize rounded up to
// diskSizeAlign. A disk of at least minSize bytes is left alone.
func extendDisk(path string, minSize int64) error {
	if minSize <= 0 {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("extend boot disk: %w", err)
	}
	if info.Size() >= minSize {
		return nil
	}
	want := (minSize + diskSizeAlign - 1) / diskSizeAlign * diskSizeAlign
	if err := os.Truncate(path, want); err != nil {
		return fmt.Errorf("extend boot disk: %w", err)
	}
	return nil
}

// Private boot disk file names. The VM ID is embedded so a sweep can match a
// leftover disk to its VM.
const (
	qemuBootDiskPrefix = "qemu-"
	qemuBootDiskSuffix = "-boot.img"
	fcRootfsPrefix     = "fc-"
	fcRootfsSuffix     = "-rootfs.img"
)

// bootDiskDir returns the directory for private boot disks. Empty keeps the
// historical system temp dir. A dedicated directory on the image store's
// filesystem lets prepareBootDisk clone instead of copy, and keeps large disks
// off a RAM-backed /tmp.
func bootDiskDir(dir string) string {
	if dir == "" {
		return os.TempDir()
	}
	return dir
}

// SweepBootDisks removes private boot disks in dir left behind by VMs that are
// no longer running, e.g. after a daemon crash or a re-adopted VM that exited
// while the daemon was down. Only call it for a dedicated directory: sweeping a
// shared temp dir could remove disks owned by another daemon.
func SweepBootDisks(dir string, s Store) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("vm: sweep boot disks", "dir", dir, "err", err)
		}
		return
	}
	live := make(map[string]bool)
	for _, v := range s.List() {
		switch v.GetState() {
		case StateStopped, StateCreated:
		default:
			live[v.ID] = true
		}
	}
	for _, e := range entries {
		id, ok := bootDiskVMID(e.Name())
		if !ok || e.IsDir() || live[id] {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if err := os.Remove(p); err != nil {
			slog.Warn("vm: remove orphaned boot disk", "path", p, "err", err)
			continue
		}
		slog.Info("vm: removed orphaned boot disk", "path", p, "vm_id", id)
	}
}

// OrphanBootDisks returns the private boot disks in dir that belong to no VM
// that is running or about to: what SweepBootDisks would remove. dir must be a
// directory dedicated to boot disks.
func OrphanBootDisks(dir string, vms []*VM) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	live := make(map[string]bool)
	for _, v := range vms {
		switch v.GetState() {
		case StateStopped, StateCreated:
		default:
			live[v.ID] = true
		}
	}
	var out []string
	for _, e := range entries {
		if id, ok := bootDiskVMID(e.Name()); ok && !e.IsDir() && !live[id] {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// bootDiskVMID extracts the VM ID from a private boot disk file name.
func bootDiskVMID(name string) (string, bool) {
	for _, affix := range [][2]string{{qemuBootDiskPrefix, qemuBootDiskSuffix}, {fcRootfsPrefix, fcRootfsSuffix}} {
		if strings.HasPrefix(name, affix[0]) && strings.HasSuffix(name, affix[1]) && len(name) > len(affix[0])+len(affix[1]) {
			return name[len(affix[0]) : len(name)-len(affix[1])], true
		}
	}
	return "", false
}
