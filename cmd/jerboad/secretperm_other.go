//go:build !windows

package main

import "os"

// readableByOthers reports whether a secret file's mode lets its group or
// other users read it.
func readableByOthers(info os.FileInfo) bool { return info.Mode().Perm()&0o077 != 0 }
