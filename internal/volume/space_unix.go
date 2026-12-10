//go:build unix

package volume

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// allocated returns the space a file really occupies: volume disks and the
// snapshot's copies of them are sparse.
func allocated(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512 //nolint:unconvert // Blocks is int64 on some platforms and not others
	}
	return info.Size()
}

// freeSpace returns the space available to this process on the file system
// holding dir; ok is false when it cannot tell.
func freeSpace(dir string) (free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true //nolint:gosec,unconvert // block counts fit in int64; Bsize differs in type across platforms
}

// keepOwner gives f the owner and group of the file info describes, so a
// volume replaced by its staged copy keeps them.
func keepOwner(f *os.File, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
		return fmt.Errorf("give %s the volume's owner: %w", f.Name(), err)
	}
	return nil
}
