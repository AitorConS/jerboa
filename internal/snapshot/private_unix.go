//go:build unix

package snapshot

import (
	"os"
	"path/filepath"
	"syscall"
)

func owner(info os.FileInfo) (uint32, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, uint64(st.Nlink), true //nolint:unconvert // Nlink width differs by platform
}

// privateDir requires a real directory (not a link) owned by this user with no
// group or other permissions.
func privateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return integrity("%v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return integrity("%s is not a directory", path)
	}
	uid, _, ok := owner(info)
	if !ok || int(uid) != os.Geteuid() {
		return integrity("%s is not owned by the daemon user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return integrity("%s must not be accessible by group or others", path)
	}
	return nil
}

func openPrivateFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // path is resolved inside the private store
	if err != nil {
		return nil, integrity("open %s: %v", filepath.Base(path), err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, integrity("stat %s: %v", filepath.Base(path), err)
	}
	uid, links, ok := owner(info)
	if !info.Mode().IsRegular() || !ok || int(uid) != os.Geteuid() || links != 1 || info.Mode().Perm()&0o077 != 0 {
		_ = f.Close()
		return nil, integrity("%s must be a private single-link regular file owned by the daemon user", filepath.Base(path))
	}
	return f, nil
}
