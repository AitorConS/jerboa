//go:build linux || darwin

package apiserver

import (
	"io/fs"
	"syscall"
)

// allocated returns the space a file really occupies. Volumes and VM disks
// are sparse: their length says how big they may grow, not what they hold.
func allocated(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512 //nolint:unconvert // Blocks is int64 on some platforms and not others
	}
	return info.Size()
}

// statfsSpace returns the size and the space available to the daemon on the
// filesystem holding dir, or zeros when it cannot tell.
func statfsSpace(dir string) (total, free int64) {
	if dir == "" {
		return 0, 0
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0
	}
	bs := int64(st.Bsize)                               //nolint:unconvert // Bsize differs in type across platforms
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs //nolint:gosec,unconvert // block counts fit in int64
}

const (
	sigUSR1 = syscall.SIGUSR1
	sigUSR2 = syscall.SIGUSR2
)
