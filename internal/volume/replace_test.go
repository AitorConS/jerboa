package volume

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// replaceFixture is a volume disk holding old and a snapshot's copy of it
// holding snap, with snap's SHA-256.
func replaceFixture(t *testing.T, old, snap []byte) (disk, src, sum string) {
	t.Helper()
	disk = filepath.Join(t.TempDir(), "data", "disk.img")
	require.NoError(t, os.MkdirAll(filepath.Dir(disk), 0o700))
	require.NoError(t, os.WriteFile(disk, old, 0o640))
	src = filepath.Join(t.TempDir(), "disk-1.bin")
	require.NoError(t, os.WriteFile(src, snap, 0o600))
	h := sha256.Sum256(snap)
	return disk, src, hex.EncodeToString(h[:])
}

// requireUntouched asserts the volume holds old and nothing is left beside it.
func requireUntouched(t *testing.T, disk string, old []byte) {
	t.Helper()
	got, err := os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, old, got, "the volume changed")
	entries, err := os.ReadDir(filepath.Dir(disk))
	require.NoError(t, err)
	require.Len(t, entries, 1, "a staged copy was left beside the volume")
}

// snapshotBytes is a disk with data, a run of zeros longer than a chunk, and
// a trailing run of zeros, so the sparse copy's skips are exercised.
func snapshotBytes() []byte {
	b := make([]byte, 3*replaceChunk+4096)
	copy(b, "BURROWFS the snapshot's file system")
	copy(b[2*replaceChunk+7:], "a record past the hole")
	return b
}

// The staged copy is checked and renamed over the volume, which then holds
// the snapshot's bytes with its own mode; until Commit, the volume is as it
// was.
func TestStageDiskReplacesTheVolume(t *testing.T) {
	old := bytes.Repeat([]byte("x"), 8192)
	snap := snapshotBytes()
	disk, src, sum := replaceFixture(t, old, snap)

	staged, err := StageDisk(context.Background(), disk, src, int64(len(snap)), sum)
	require.NoError(t, err)
	got, err := os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, old, got, "the volume changed before Commit")
	require.NoError(t, staged.Commit())

	got, err = os.ReadFile(disk)
	require.NoError(t, err)
	require.Equal(t, snap, got)
	info, err := os.Stat(disk)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "the volume's mode was not kept")
	}
	entries, err := os.ReadDir(filepath.Dir(disk))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestStageDiskAbortLeavesTheVolume(t *testing.T) {
	old := []byte("old")
	snap := snapshotBytes()
	disk, src, sum := replaceFixture(t, old, snap)
	staged, err := StageDisk(context.Background(), disk, src, int64(len(snap)), sum)
	require.NoError(t, err)
	staged.Abort()
	requireUntouched(t, disk, old)
}

// The copy is read back from disk and refused unless it is exactly the
// snapshot's: a source whose bytes are not the manifest's, one that is short,
// and one that is long are each refused, and the volume is left as it was.
func TestStageDiskRefusesACopyThatIsNotTheSnapshots(t *testing.T) {
	old := []byte("old")
	snap := snapshotBytes()
	for name, tc := range map[string]struct {
		src  []byte
		size int64
		want string
	}{
		"other bytes": {src: append([]byte("tampered"), snap[8:]...), size: int64(len(snap)), want: "SHA-256"},
		"short":       {src: snap[:len(snap)-1], size: int64(len(snap)), want: "source ends"},
		"long":        {src: append(append([]byte(nil), snap...), 'x'), size: int64(len(snap)) + 1, want: "SHA-256"},
	} {
		t.Run(name, func(t *testing.T) {
			disk, src, sum := replaceFixture(t, old, snap)
			require.NoError(t, os.WriteFile(src, tc.src, 0o600))
			_, err := StageDisk(context.Background(), disk, src, tc.size, sum)
			require.ErrorContains(t, err, tc.want)
			requireUntouched(t, disk, old)
		})
	}
}

// A copy that fails midway (an I/O error halfway through, at the flush, or
// while it is read back) or is canceled leaves the volume as it was and
// nothing beside it.
func TestStageDiskFailureMidwayLeavesTheVolume(t *testing.T) {
	old := []byte("old")
	snap := snapshotBytes()
	for _, step := range []string{"write", "sync", "verify"} {
		t.Run(step, func(t *testing.T) {
			disk, src, sum := replaceFixture(t, old, snap)
			stageFault = func(s string) error {
				if s == step {
					return syscall.EIO
				}
				return nil
			}
			t.Cleanup(func() { stageFault = nil })
			_, err := StageDisk(context.Background(), disk, src, int64(len(snap)), sum)
			require.ErrorIs(t, err, syscall.EIO)
			requireUntouched(t, disk, old)
		})
	}
	t.Run("canceled", func(t *testing.T) {
		disk, src, sum := replaceFixture(t, old, snap)
		ctx, cancel := context.WithCancel(context.Background())
		stageFault = func(s string) error {
			if s == "write" {
				cancel()
			}
			return nil
		}
		t.Cleanup(func() { stageFault = nil })
		_, err := StageDisk(ctx, disk, src, int64(len(snap)), sum)
		require.ErrorIs(t, err, context.Canceled)
		requireUntouched(t, disk, old)
	})
}

// A daemon killed while it copied leaves the staged copy beside the volume:
// the store removes it when it opens, and the volume is as it was.
func TestInterruptedStageIsRemovedOnStart(t *testing.T) {
	root := t.TempDir()
	s, err := NewStore(root)
	require.NoError(t, err)
	v, err := s.Create("data", 1<<20)
	require.NoError(t, err)
	before, err := os.ReadFile(v.DiskPath)
	require.NoError(t, err)
	leftover := filepath.Join(filepath.Dir(v.DiskPath), ".disk.img.tmp-restore")
	require.NoError(t, os.WriteFile(leftover, []byte("half a copy"), 0o600))

	_, err = NewStore(root)
	require.NoError(t, err)
	_, err = os.Stat(leftover)
	require.True(t, errors.Is(err, os.ErrNotExist), "the interrupted copy was left")
	after, err := os.ReadFile(v.DiskPath)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestStageDiskRefusesBadArguments(t *testing.T) {
	disk, src, sum := replaceFixture(t, []byte("old"), []byte("new"))
	_, err := StageDisk(context.Background(), disk, src, -1, sum)
	require.Error(t, err)
	_, err = StageDisk(context.Background(), disk, src, 3, "abc")
	require.Error(t, err)
	_, err = StageDisk(context.Background(), filepath.Join(filepath.Dir(disk), "missing.img"), src, 3, sum)
	require.Error(t, err)
	requireUntouched(t, disk, []byte("old"))
}

// A volume disk that is a link is refused: renaming over it would replace
// the link, not the disk it names.
func TestStageDiskRefusesALink(t *testing.T) {
	disk, src, sum := replaceFixture(t, []byte("old"), []byte("new"))
	link := filepath.Join(filepath.Dir(disk), "link.img")
	if err := os.Symlink(disk, link); err != nil {
		t.Skipf("this host cannot make a link: %v", err)
	}
	_, err := StageDisk(context.Background(), link, src, 3, sum)
	require.ErrorContains(t, err, "not a regular file")
}
