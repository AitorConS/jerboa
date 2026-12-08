//go:build windows

package main

import (
	"fmt"
	"os"

	"github.com/AitorConS/jerboa/internal/api"
)

// restrictDataDirs closes each directory the daemon keeps state in to the
// user, SYSTEM and Administrators. On Unix every store checks the owner and
// the mode of its own files; Windows has neither, and a directory given by
// flag outside ~/.jerboa (--store D:\images, --snapshot-dir) would otherwise
// grant whatever its parent does, letting another local user swap a disk or
// a snapshot before it is verified. Each directory is closed itself, never
// its parent, which may be a drive's root. What is closed is access from now
// on: a file another user already put in a directory they could write to is
// theirs, and they keep the right to change its ACL.
func restrictDataDirs(dirs ...string) error {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		if err := api.RestrictToOwner(dir, true); err != nil {
			return err
		}
	}
	return nil
}
