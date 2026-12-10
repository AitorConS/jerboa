//go:build windows

package volume

import (
	"io/fs"
	"os"
)

// allocated is a file's length: Windows does not report the space a sparse
// file takes through os.Stat.
func allocated(info fs.FileInfo) int64 { return info.Size() }

// freeSpace cannot tell on Windows; the copy fails on a full disk instead.
func freeSpace(string) (int64, bool) { return 0, false }

// keepOwner has nothing to do on Windows: the staged copy inherits the
// directory's ACL, as the volume did.
func keepOwner(*os.File, fs.FileInfo) error { return nil }
