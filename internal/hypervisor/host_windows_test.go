//go:build windows

package hypervisor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWHPProblemSaysWhatToDo(t *testing.T) {
	require.Empty(t, whpProblem(0, 1))
	require.Contains(t, whpProblem(0, 0), "hypervisor is not running")
	got := whpProblem(0x80070005, 0)
	require.Contains(t, got, "0x80070005")
	require.Contains(t, got, "HypervisorPlatform")
}
