package volume

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/durable"
)

// FileSystem is what a volume's disk holds.
type FileSystem int

const (
	// Blank is a disk nothing was written to: a new volume.
	Blank FileSystem = iota
	// TFS is the C kernel's file system, which Jerboa no longer mounts.
	TFS
	// Burrow is the jerboa kernel's file system.
	Burrow
	// Unknown is anything else.
	Unknown
)

func (f FileSystem) String() string {
	switch f {
	case Blank:
		return "nothing"
	case TFS:
		return "the C kernel's file system (TFS)"
	case Burrow:
		return "the jerboa kernel's file system (Burrow)"
	default:
		return "data of an unknown kind"
	}
}

// burrowMagic starts the superblock of a Burrow file system.
var burrowMagic = []byte("BURROWFS")

// probeBytes is how much of a disk Probe reads: a new volume is zeros
// there, and both file systems start with their magic.
const probeBytes = 4096

// Probe says what the disk at path holds, from its first bytes.
func Probe(path string) (FileSystem, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a volume disk of the store.
	if err != nil {
		return Unknown, fmt.Errorf("open volume %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, probeBytes)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return Unknown, fmt.Errorf("read volume %s: %w", path, err)
	}
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, tfsMagic):
		return TFS, nil
	case bytes.HasPrefix(head, burrowMagic):
		return Burrow, nil
	case len(bytes.Trim(head, "\x00")) == 0:
		return Blank, nil
	default:
		return Unknown, nil
	}
}

// BurrowFormatter writes at img an empty Burrow file system of size bytes
// labeled label (`burrow mkfs IMG --size SIZE --label LABEL`).
type BurrowFormatter func(ctx context.Context, img string, size int64, label string) error

// FormatBurrow makes the blank disk at diskPath an empty Burrow file system
// labeled label, keeping its size rounded down to whole blocks. The file
// system is written beside the disk and renamed over it, so a format cut
// short leaves the blank disk and a temporary file that NewStore removes.
// Anything but a blank disk is refused: its data would be lost.
func FormatBurrow(ctx context.Context, diskPath, label string, format BurrowFormatter) error {
	if label == "" {
		return fmt.Errorf("volume %s: empty label", diskPath)
	}
	held, err := Probe(diskPath)
	if err != nil {
		return err
	}
	if held != Blank {
		return fmt.Errorf("volume %s holds %s: it is not formatted again", diskPath, held)
	}
	info, err := os.Stat(diskPath)
	if err != nil {
		return fmt.Errorf("stat volume %s: %w", diskPath, err)
	}
	size := info.Size() &^ (4096 - 1)
	dir := filepath.Dir(diskPath)
	tmp := filepath.Join(dir, "."+filepath.Base(diskPath)+".tmp-burrow")
	_ = os.Remove(tmp)
	if err := format(ctx, tmp, size, label); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("format volume %s: %w", diskPath, err)
	}
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("format volume %s: %w", diskPath, err)
	}
	if err := os.Rename(tmp, diskPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("format volume %s: %w", diskPath, err)
	}
	durable.SyncDir(dir)
	return nil
}

// BurrowSeeder writes at img a Burrow file system of size bytes labeled
// label, holding the tree at from (`burrow mkfs IMG --from FROM --size SIZE
// --label LABEL`).
type BurrowSeeder func(ctx context.Context, img, from string, size int64, label string) error

// SeedBurrow replaces what the volume disk at diskPath holds with a Burrow
// file system labeled label holding the tree at from, at least size bytes
// and never smaller than the disk, in whole blocks. The file system is
// written beside the
// disk and renamed over it, so a seed cut short leaves the volume as it was
// and a temporary file that NewStore removes. The caller makes sure no VM
// has the volume attached.
func SeedBurrow(ctx context.Context, diskPath, label, from string, size int64, seed BurrowSeeder) error {
	if label == "" {
		return fmt.Errorf("volume %s: empty label", diskPath)
	}
	info, err := os.Stat(diskPath)
	if err != nil {
		return fmt.Errorf("stat volume %s: %w", diskPath, err)
	}
	size = (max(size, info.Size()) + 4095) &^ 4095
	dir := filepath.Dir(diskPath)
	tmp := filepath.Join(dir, "."+filepath.Base(diskPath)+".tmp-seed")
	_ = os.Remove(tmp)
	if err := seed(ctx, tmp, from, size, label); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("seed volume %s: %w", diskPath, err)
	}
	if held, err := Probe(tmp); err != nil || held != Burrow {
		_ = os.Remove(tmp)
		return fmt.Errorf("seed volume %s: burrow did not write a Burrow file system", diskPath)
	}
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("seed volume %s: %w", diskPath, err)
	}
	if err := os.Rename(tmp, diskPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("seed volume %s: %w", diskPath, err)
	}
	durable.SyncDir(dir)
	return nil
}

// removeTemps deletes the temporary files formats cut short left in the
// volumes' directories.
func (s *Store) removeTemps() {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			_, _ = durable.RemoveTemps(filepath.Join(s.root, e.Name()))
		}
	}
}
