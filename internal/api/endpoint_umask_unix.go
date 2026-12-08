//go:build unix

package api

import (
	"fmt"
	"os"
	"syscall"
)

func restrictUnixSocketUmask() func() {
	old := syscall.Umask(0o177)
	return func() {
		syscall.Umask(old)
	}
}

// restrictSocket closes the socket to every other user.
func restrictSocket(address string) error {
	if err := os.Chmod(address, 0o600); err != nil {
		return fmt.Errorf("restrict socket: %w", err)
	}
	return nil
}
