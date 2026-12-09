//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Most tests run VMs from made-up image paths with a fake Spark; the host
// path policy has its own tests. The relative paths they use name files in
// a directory of the run's own, since Spark boots a copy of the image.
func TestMain(m *testing.M) {
	hostImagePathCheck = func(_ context.Context, p string) (string, error) { return p, nil }
	os.Exit(runInImageDir(m))
}

func runInImageDir(m *testing.M) int {
	dir, err := os.MkdirTemp("", "apiserver-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"test.img", "a.img", "b.img"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("a root filesystem"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if err := os.Chdir(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}
