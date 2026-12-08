//go:build windows

package snapshot

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// owner reports nothing on Windows: there is no uid to compare. The store's
// privacy comes from its directory's ACL instead: jerboad closes it to the
// user, SYSTEM and Administrators when it starts (restrictDataDirs), wherever
// --snapshot-dir puts it.
func owner(os.FileInfo) (uint32, uint64, bool) { return 0, 0, false }

// privateDir requires a real directory: not a symbolic link or junction,
// either of which would let another process redirect the store.
func privateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return integrity("%v", err)
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
		return integrity("%s is not a directory", path)
	}
	return nil
}

// openPrivateFile opens a regular file with a single link that is not a
// reparse point. Windows has no O_NOFOLLOW, so the file is opened without
// following reparse points and checked through its handle.
func openPrivateFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, integrity("open %s: %v", filepath.Base(path), err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, integrity("open %s: %v", filepath.Base(path), err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return nil, integrity("stat %s: %v", filepath.Base(path), err)
	}
	const notRegular = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_DEVICE
	if info.FileAttributes&notRegular != 0 || info.NumberOfLinks != 1 {
		_ = windows.CloseHandle(h)
		return nil, integrity("%s must be a single-link regular file", filepath.Base(path))
	}
	return os.NewFile(uintptr(h), path), nil
}
