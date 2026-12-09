package hypervisor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A missing /dev/kvm is reported with the error that says so, and nothing
// about how some other system would enable it.
func TestNoKVMSaysWhy(t *testing.T) {
	_, err := os.OpenFile(filepath.Join(t.TempDir(), "kvm"), os.O_RDWR, 0)
	require.Error(t, err)
	got := noKVM(err)
	require.Equal(t, "KVM is not available: "+err.Error(), got)
	require.Contains(t, got, "no such file or directory")
	require.NotContains(t, got, "wsl")
}
