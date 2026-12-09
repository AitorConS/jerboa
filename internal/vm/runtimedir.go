//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

// vmRuntimeDir returns a per-user, 0700 directory for VMM sockets, configs
// and logs, creating it on demand. Keeping them in a private directory rather
// than directly under a world-writable temp dir stops another local process
// from name-squatting a path between cleanup and the VMM's bind. A directory
// at the expected path that is not ours (another owner, a symlink, open
// permissions) is never used: the daemon falls back to a fresh private one,
// and when it cannot make one either it fails closed with an error rather
// than use the rejected path. Only a private directory is remembered, so a
// transient failure (a full temp dir) is retried on the next call.
//
// The remembered directory is checked again on every call: a temp-dir
// cleaner (systemd-tmpfiles, macOS's periodic /tmp sweep, a user's rm) can
// remove it under a long-running daemon, and every later bind in it would
// then fail with "no such file or directory" until the daemon restarted. It
// is made again at the same path, so running VMs, whose socket and log paths
// runtimeDirPath names from it, keep one directory for their whole life. Only
// when that path cannot be ours again (someone else took it after it was
// removed) is a new one chosen; the running VMs' entries went with the old
// directory anyway.
func vmRuntimeDir() (string, error) {
	runtimeDir.mu.Lock()
	defer runtimeDir.mu.Unlock()
	if runtimeDir.path != "" {
		err := checkPrivateDir(runtimeDir.path)
		if err == nil {
			return runtimeDir.path, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			// EEXIST means something else took the path since: the check
			// below then refuses it unless it is ours.
			if mkErr := os.Mkdir(runtimeDir.path, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				err = fmt.Errorf("make removed runtime dir again: %w", mkErr)
			} else if again := checkPrivateDir(runtimeDir.path); again == nil {
				slog.Warn("vm runtime dir was removed, made it again", "dir", runtimeDir.path)
				return runtimeDir.path, nil
			} else {
				err = again
			}
		}
		slog.Warn("vm runtime dir cannot be used any more, choosing a new one", "dir", runtimeDir.path, "err", err)
		runtimeDir.path = ""
	}
	dir, err := resolveRuntimeDir(os.TempDir(), os.Getuid(), os.MkdirTemp)
	if err != nil {
		return "", err
	}
	runtimeDir.path = dir
	return dir, nil
}

// resolveRuntimeDir picks the private runtime directory under base: the
// predictable <base>/jerboa-run-<uid> when it is ours, else a fresh one made
// with mkdirTemp. It never returns a directory that failed checkPrivateDir.
func resolveRuntimeDir(base string, uid int, mkdirTemp func(dir, pattern string) (string, error)) (string, error) {
	dir := expectedRuntimeDir(base, uid)
	_ = os.Mkdir(dir, 0o700)
	err := checkPrivateDir(dir)
	if err == nil {
		return dir, nil
	}
	slog.Warn("vm runtime dir is not private, using a new one", "dir", dir, "err", err)
	fresh, tempErr := mkdirTemp(base, "jerboa-run-")
	if tempErr != nil {
		return "", fmt.Errorf("vm runtime dir: %s is not private (%w) and no private one could be made: %w", dir, err, tempErr)
	}
	if err := checkPrivateDir(fresh); err != nil {
		return "", fmt.Errorf("vm runtime dir: %w", err)
	}
	return fresh, nil
}

func expectedRuntimeDir(base string, uid int) string {
	return filepath.Join(base, fmt.Sprintf("jerboa-run-%d", uid))
}

// runtimeDirPath is vmRuntimeDir for code that only names paths in it: the
// socket, config and log helpers, and recovery matching a live VMM's command
// line. Everything that creates or binds an entry there (QEMU and Firecracker
// Start, snapshot restore) calls vmRuntimeDir first and refuses to go on
// without a private directory, so the expected path this returns when none
// could be made is only compared against or cleaned up, never written
// through.
//
// Once a directory has been chosen it returns it as it is, without checking
// or making it again: naming a path has no side effects, and a VM started in
// that directory is stopped and cleaned up there.
func runtimeDirPath() string {
	runtimeDir.mu.Lock()
	chosen := runtimeDir.path
	runtimeDir.mu.Unlock()
	if chosen != "" {
		return chosen
	}
	dir, err := vmRuntimeDir()
	if err != nil {
		return expectedRuntimeDir(os.TempDir(), os.Getuid())
	}
	return dir
}

var runtimeDir struct {
	mu   sync.Mutex
	path string
}

// checkPrivateDir reports an error unless dir is a real directory owned by
// this user and closed to others.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat runtime dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if uid, foreign := runtimeDirOwner(fi); foreign {
		return fmt.Errorf("%s is owned by uid %d", dir, uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("restrict runtime dir: %w", err)
		}
	}
	return nil
}
