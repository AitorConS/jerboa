package main

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSourceDateEpoch(t *testing.T) {
	t.Setenv("SOURCE_DATE_EPOCH", "")
	require.Empty(t, sourceDateEpoch())
	t.Setenv("SOURCE_DATE_EPOCH", "1767225600")
	require.Equal(t, "2026-01-01T00:00:00Z", sourceDateEpoch())
	t.Setenv("SOURCE_DATE_EPOCH", "yesterday")
	require.Empty(t, sourceDateEpoch())
	t.Setenv("SOURCE_DATE_EPOCH", "-5")
	require.Empty(t, sourceDateEpoch())
}

func TestResolveLayout(t *testing.T) {
	require.Equal(t, "standard", resolveLayout("standard", "arm64"))
	require.Equal(t, "compact", resolveLayout("compact", "amd64"))
	require.Equal(t, "compact", resolveLayout("", "arm64"))
	if runtime.GOOS == "darwin" {
		require.Equal(t, "standard", resolveLayout("", "amd64"), "x86 images on macOS run under x86 emulation")
	} else {
		require.Equal(t, "compact", resolveLayout("", "amd64"))
	}
}

// An image for the Rust kernel has no layout; one for the C kernel keeps
// the layout rules it had.
func TestBuildLayout(t *testing.T) {
	got, err := buildLayout("", "", false, "arm64")
	require.NoError(t, err)
	require.Equal(t, "compact", got)

	got, err = buildLayout("jerboa", "", false, "arm64")
	require.NoError(t, err)
	require.Equal(t, "", got)
	got, err = buildLayout("jerboa", "compact", false, "arm64")
	require.NoError(t, err, "a layout from unikernel.toml is for the C kernel and does not apply")
	require.Equal(t, "", got)

	_, err = buildLayout("jerboa", "compact", true, "arm64")
	require.ErrorContains(t, err, "--layout does not apply")
	_, err = buildLayout("linux", "", false, "arm64")
	require.ErrorContains(t, err, `--kernel "linux"`)
}
