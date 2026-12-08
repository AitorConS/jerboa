//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AitorConS/jerboa/internal/api"
)

// restrictDataDirs closes each directory the daemon keeps state in to the
// user, SYSTEM and Administrators. On Unix every store checks the owner and
// the mode of its own files; Windows has neither, and a directory given by
// flag outside ~/.jerboa (--store D:\images, --snapshot-dir) would otherwise
// grant whatever its parent does, letting another local user swap a disk or
// a snapshot before it is verified.
//
// Closing a directory makes Windows rewrite the ACL of everything under it,
// so it is done only where that is jerboa's to do and costs nothing on the
// next start:
//   - a directory that is closed already is left alone;
//   - a new or empty directory, or one under home (~/.jerboa, whose files
//     are jerboa's), is closed;
//   - any other directory that already holds files is refused, since those
//     files may not be jerboa's and their access is the user's decision.
//
// Each directory is closed itself, never its parent, which may be a drive's
// root. What is closed is access from now on: a file another user already
// put in a directory they could write to is theirs, and they keep the right
// to change its ACL.
func restrictDataDirs(home string, dirs ...string) error {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		closed, err := api.OwnerOnly(dir)
		if err != nil {
			return err
		}
		if closed {
			continue
		}
		if !within(home, dir) {
			empty, err := emptyDir(dir)
			if err != nil {
				return err
			}
			if !empty {
				return fmt.Errorf("%s already holds files and other users can reach it; "+
					"jerboad does not change the access of files it did not create. "+
					"Give it a new or empty directory, or one closed to other users", dir)
			}
		}
		if err := api.RestrictToOwner(dir, true); err != nil {
			return err
		}
	}
	return nil
}

// within reports whether path is root or lies under it.
func within(root, path string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func emptyDir(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", dir, err)
	}
	defer f.Close() //nolint:errcheck // read-only
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	return false, nil
}
