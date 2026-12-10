package volume

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/AitorConS/jerboa/internal/durable"
)

// StagedDisk is the new content of a volume disk, written and checked beside
// it and not yet in place. Commit renames it over the disk; Abort removes it.
// A staged disk a crash leaves behind is a temporary file NewStore removes.
type StagedDisk struct {
	disk, tmp string
}

// replaceChunk is the unit StageDisk copies, and skips when it is all zero
// so the staged disk stays as sparse as the volume.
const replaceChunk = 1 << 20

// stageFault, when set by a test, is called before each step of StageDisk:
// "write" (after half of the content), "sync" and "verify". A non-nil error
// fails the step as an I/O error would.
var stageFault func(step string) error

func stageCheck(step string) error {
	if stageFault != nil {
		return stageFault(step)
	}
	return nil
}

// StageDisk writes what the file at src holds beside the volume disk at
// disk, as a temporary file in the same directory with the disk's mode and
// owner, and flushes it. It then reads the file back and requires size bytes whose
// SHA-256 is sha256Hex: what is renamed over the volume is what was checked
// on disk, not what was meant to be written. The file system must have room
// for the copy, which is refused up front when it plainly does not. On any
// failure the temporary file is removed and the disk is untouched. The
// caller makes sure no VM has the volume attached.
func StageDisk(ctx context.Context, disk, src string, size int64, sha256Hex string) (_ *StagedDisk, err error) {
	if size < 0 || len(sha256Hex) != sha256.Size*2 {
		return nil, fmt.Errorf("stage volume %s: invalid size %d or SHA-256 %q", disk, size, sha256Hex)
	}
	// Lstat: a link would be replaced by a file, not the file it names.
	info, err := os.Lstat(disk)
	if err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("stage volume %s: not a regular file", disk)
	}
	in, err := os.Open(src) //nolint:gosec // G304: a component of a verified snapshot.
	if err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	defer func() { _ = in.Close() }()
	srcInfo, err := in.Stat()
	if err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	// The copy sits beside the volume until it is renamed over it, and is as
	// sparse as the snapshot's: it needs the space the snapshot's copy takes.
	// The check is made as each volume is staged, so for a second volume on
	// the same file system it already counts the first one's staged copy; it
	// refuses before this copy is written, not before the first one was. A
	// copy that runs out of space anyway fails with the write's error, and
	// the caller removes every staged copy.
	dir := filepath.Dir(disk)
	if free, ok := freeSpace(dir); ok && free < allocated(srcInfo) {
		return nil, fmt.Errorf("stage volume %s: its file system has %d bytes free, and the snapshot's copy of the volume takes %d", disk, free, allocated(srcInfo))
	}
	// A durable temporary name: NewStore removes one a crash leaves.
	tmp := filepath.Join(dir, "."+filepath.Base(disk)+".tmp-restore")
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, info.Mode().Perm()) //nolint:gosec // G304: beside a volume disk of the store.
	if err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	defer func() {
		_ = f.Close()
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	// The mode is meaningful on Unix only: Windows keeps nothing but a
	// read-only bit, as internal/durable also allows.
	if err := f.Chmod(info.Mode().Perm()); err != nil && runtime.GOOS != "windows" {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	if err := keepOwner(f, info); err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	if err := copySparse(ctx, f, in, size); err != nil {
		return nil, fmt.Errorf("stage volume %s: copy: %w", disk, err)
	}
	if err := stageCheck("sync"); err != nil {
		return nil, fmt.Errorf("stage volume %s: sync: %w", disk, err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("stage volume %s: sync: %w", disk, err)
	}
	if err := stageCheck("verify"); err != nil {
		return nil, fmt.Errorf("stage volume %s: verify: %w", disk, err)
	}
	if err := verifyFile(ctx, f, size, sha256Hex); err != nil {
		return nil, fmt.Errorf("stage volume %s: %w", disk, err)
	}
	return &StagedDisk{disk: disk, tmp: tmp}, nil
}

// copySparse copies exactly size bytes of src to f, seeking over chunks that
// are all zero instead of writing them.
func copySparse(ctx context.Context, f *os.File, src io.Reader, size int64) error {
	buf := make([]byte, replaceChunk)
	zero := make([]byte, replaceChunk)
	var done int64
	for done < size {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("copy canceled: %w", err)
		}
		n := int(min(int64(len(buf)), size-done))
		if _, err := io.ReadFull(src, buf[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("source ends after %d of %d bytes", done, size)
			}
			return fmt.Errorf("read the snapshot's copy: %w", err)
		}
		if done <= size/2 && done+int64(n) > size/2 {
			if err := stageCheck("write"); err != nil {
				return err
			}
		}
		if bytes.Equal(buf[:n], zero[:n]) {
			if _, err := f.Seek(int64(n), io.SeekCurrent); err != nil {
				return fmt.Errorf("skip a zero chunk: %w", err)
			}
		} else if _, err := f.Write(buf[:n]); err != nil {
			return fmt.Errorf("write the copy: %w", err)
		}
		done += int64(n)
	}
	// A trailing run of zeros was skipped: the length is set explicitly.
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("set the copy's length: %w", err)
	}
	return nil
}

// ErrDiskDiffers is a disk whose size or SHA-256 is not the one asked for.
var ErrDiskDiffers = errors.New("the disk differs from the snapshot's copy")

// DiskMatches reads the volume disk at disk and returns nil when it holds
// size bytes with SHA-256 sha256Hex, an error wrapping ErrDiskDiffers when it
// does not, and any other error when it cannot be read. It only reads.
func DiskMatches(ctx context.Context, disk string, size int64, sha256Hex string) error {
	f, err := os.Open(disk) //nolint:gosec // G304: a volume disk of the store.
	if err != nil {
		return fmt.Errorf("read volume %s: %w", disk, err)
	}
	defer func() { _ = f.Close() }()
	return verifyFile(ctx, f, size, sha256Hex)
}

// verifyFile reads f from the start and requires size bytes with SHA-256
// sha256Hex; a mismatch wraps ErrDiskDiffers.
func verifyFile(ctx context.Context, f *os.File, size int64, sha256Hex string) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", f.Name(), err)
	}
	if info.Size() != size {
		return fmt.Errorf("%w: it holds %d bytes, the snapshot's copy %d", ErrDiskDiffers, info.Size(), size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind %s: %w", f.Name(), err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, &ctxReader{ctx: ctx, r: f}); err != nil {
		return fmt.Errorf("read back the copy: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha256Hex {
		return fmt.Errorf("%w: it has SHA-256 %s, the snapshot's copy %s", ErrDiskDiffers, got, sha256Hex)
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, fmt.Errorf("read canceled: %w", err)
	}
	// io.Copy needs io.EOF itself, unwrapped, to see the end.
	return c.r.Read(p) //nolint:wrapcheck // io.EOF must reach io.Copy as is.
}

// Commit renames the staged disk over the volume and flushes the directory
// (where the platform can: not on Windows), so after a crash the volume
// holds either its old content or all of the new. The staged file is closed
// by then; on Windows the rename fails, leaving the volume as it was, while
// another process has the volume open, which the caller has ruled out.
func (s *StagedDisk) Commit() error {
	if err := os.Rename(s.tmp, s.disk); err != nil {
		_ = os.Remove(s.tmp)
		return fmt.Errorf("replace volume %s: %w", s.disk, err)
	}
	durable.SyncDir(filepath.Dir(s.disk))
	return nil
}

// Abort removes the staged disk; the volume is left as it is.
func (s *StagedDisk) Abort() { _ = os.Remove(s.tmp) }
