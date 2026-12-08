//go:build !windows

package main

import (
	"fmt"
	"os"
)

// secretExposed reports why a secret file can be read by other local users,
// or "" when it cannot: its mode lets its group or others read it.
func secretExposed(path string, info os.FileInfo) (string, error) {
	if info.Mode().Perm()&0o077 == 0 {
		return "", nil
	}
	return fmt.Sprintf("its mode is %04o; run chmod 600 %s", info.Mode().Perm(), path), nil
}
