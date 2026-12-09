//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/volume"
)

// stageFor stages snap over a volume disk holding old, in its own directory.
func stageFor(t *testing.T, old, snap string) (disk string, s *volume.StagedDisk) {
	t.Helper()
	dir := t.TempDir()
	disk = filepath.Join(dir, "disk.img")
	require.NoError(t, os.WriteFile(disk, []byte(old), 0o600))
	src := filepath.Join(t.TempDir(), "disk-1.bin")
	require.NoError(t, os.WriteFile(src, []byte(snap), 0o600))
	sum := sha256.Sum256([]byte(snap))
	s, err := volume.StageDisk(context.Background(), disk, src, int64(len(snap)), hex.EncodeToString(sum[:]))
	require.NoError(t, err)
	return disk, s
}

// With several volumes each rename is atomic but the set is not: when the
// second fails, the first is already back at the snapshot's content. The
// error names it and says how to finish, and no staged copy is left behind.
func TestCommitStagedVolumesNamesWhatWasReplaced(t *testing.T) {
	diskA, a := stageFor(t, "A after", "A snap")
	diskB, b := stageFor(t, "B after", "B snap")
	diskC, c := stageFor(t, "C after", "C snap")
	// B's rename fails: its disk is now a directory that is not empty.
	require.NoError(t, os.Remove(diskB))
	require.NoError(t, os.MkdirAll(filepath.Join(diskB, "x"), 0o700))

	err := commitStagedVolumes([]*volume.StagedDisk{a, b, c}, []string{"a", "b", "c"})
	require.Error(t, err)
	require.Contains(t, err.Error(), `discard changes to volume "b"`)
	require.Contains(t, err.Error(), `volumes "a" were already put back`)
	require.Contains(t, err.Error(), "run the restore again with --discard-volume-changes")

	got, rerr := os.ReadFile(diskA)
	require.NoError(t, rerr)
	require.Equal(t, "A snap", string(got))
	got, rerr = os.ReadFile(diskC)
	require.NoError(t, rerr)
	require.Equal(t, "C after", string(got), "a volume after the failure was replaced")
	for _, d := range []string{diskB, diskC} {
		entries, derr := os.ReadDir(filepath.Dir(d))
		require.NoError(t, derr)
		require.Len(t, entries, 1, "a staged copy was left beside %s", d)
	}
}

// A failure on the first volume replaces nothing, and says so.
func TestCommitStagedVolumesFirstFailureReplacesNothing(t *testing.T) {
	diskA, a := stageFor(t, "A after", "A snap")
	diskB, b := stageFor(t, "B after", "B snap")
	require.NoError(t, os.Remove(diskA))
	require.NoError(t, os.MkdirAll(filepath.Join(diskA, "x"), 0o700))

	err := commitStagedVolumes([]*volume.StagedDisk{a, b}, []string{"a", "b"})
	require.ErrorContains(t, err, "no volume was replaced")
	got, rerr := os.ReadFile(diskB)
	require.NoError(t, rerr)
	require.Equal(t, "B after", string(got))
}
