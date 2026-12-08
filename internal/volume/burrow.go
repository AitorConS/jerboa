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
	// TFS is the C kernel's file system.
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

// TFSKeptName is the file a converted volume's TFS disk is kept as, beside
// the Burrow disk: the way back to the C kernel, until the volume is
// removed.
const TFSKeptName = "disk-tfs.img"

// BurrowConverter copies the TFS file system at src into a new Burrow image
// at dst of size bytes and verifies the copy (`burrow convert SRC DST
// --size SIZE`). It only reads src.
type BurrowConverter func(ctx context.Context, src, dst string, size int64) error

// ConvertToBurrow turns the TFS volume at diskPath into a Burrow one with
// the same files, label and UUID, and keeps the TFS disk as TFSKeptName
// beside it. It returns the kept file's path. A volume already in Burrow is
// left as it is (kept is then ""); anything else is refused.
//
// The TFS disk gets its second name before the Burrow one takes its place
// in a single rename, so at every instant diskPath is the whole TFS volume
// or the whole Burrow one, and the TFS data is never without a name.
func ConvertToBurrow(ctx context.Context, diskPath string, convert BurrowConverter) (kept string, err error) {
	held, err := Probe(diskPath)
	if err != nil {
		return "", err
	}
	switch held {
	case Burrow:
		return "", nil
	case TFS:
	default:
		return "", fmt.Errorf("volume %s holds %s, not the C kernel's file system: there is nothing to convert", diskPath, held)
	}
	info, err := os.Stat(diskPath)
	if err != nil {
		return "", fmt.Errorf("stat volume %s: %w", diskPath, err)
	}
	dir := filepath.Dir(diskPath)
	tmp := filepath.Join(dir, "."+filepath.Base(diskPath)+".tmp-convert")
	_ = os.Remove(tmp)
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if err := convert(ctx, diskPath, tmp, info.Size()&^(4096-1)); err != nil {
		return "", fmt.Errorf("convert volume %s: %w", diskPath, err)
	}
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("convert volume %s: %w", diskPath, err)
	}
	if fs, err := Probe(tmp); err != nil || fs != Burrow {
		return "", fmt.Errorf("convert volume %s: the converter did not write a Burrow file system", diskPath)
	}
	// A kept file left by a conversion cut short names the same TFS disk;
	// one of an earlier conversion cannot be here, since the volume would
	// be Burrow already.
	kept = filepath.Join(dir, TFSKeptName)
	if err := os.Remove(kept); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("convert volume %s: %w", diskPath, err)
	}
	if err := os.Link(diskPath, kept); err != nil {
		return "", fmt.Errorf("convert volume %s: keep the TFS disk: %w", diskPath, err)
	}
	durable.SyncDir(dir)
	if err := os.Rename(tmp, diskPath); err != nil {
		_ = os.Remove(kept)
		return "", fmt.Errorf("convert volume %s: %w", diskPath, err)
	}
	durable.SyncDir(dir)
	return kept, nil
}
