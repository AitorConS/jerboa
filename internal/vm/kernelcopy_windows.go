//go:build windows

package vm

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// kernelForSpark returns the kernel file Spark boots for a VM whose
// configuration is written in dir.
//
// Spark's broker on Windows lets a VM read a file by adding the VM's own
// identity to the file's access list, which only the file's owner or an
// administrator may change. Desktop installs the kernel per machine under
// Program Files, owned by the Administrators, so the Spark of a standard
// user failed every boot with "access list: Access is denied". The VM boots
// a copy in its configuration directory instead: the directory is the
// user's, goes away with the VM, and the installed file is never changed.
func kernelForSpark(kernel, dir string) (path string, err error) {
	src, err := os.Open(kernel)
	if err != nil {
		return "", fmt.Errorf("open the kernel: %w", err)
	}
	defer src.Close() //nolint:errcheck // read only
	path = filepath.Join(dir, "jkernel")
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("copy the kernel: %w", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return "", fmt.Errorf("copy the kernel: %w", err)
	}
	if err := dst.Close(); err != nil {
		return "", fmt.Errorf("copy the kernel: %w", err)
	}
	return path, nil
}
