package hypervisor

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFindLooksOnThePathThenBesideTheDaemon(t *testing.T) {
	onPath := func(name string) (string, error) { return "/usr/bin/" + name, nil }
	notOnPath := func(string) (string, error) { return "", errors.New("not found") }
	bundled := filepath.Join("/bundle/bin", exeName("spark"))
	beside := func(path string) bool { return path == bundled }
	never := func(string) bool { return false }

	got, err := find("spark", "", onPath, never)
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/spark", got)

	// A bundle keeps the VMM beside the daemon, off PATH.
	got, err = find("spark", "/bundle/bin", notOnPath, beside)
	require.NoError(t, err)
	require.Equal(t, bundled, got)

	_, err = find("spark", "/bundle/bin", notOnPath, never)
	require.ErrorContains(t, err, "no spark executable")
	_, err = find("spark", "", notOnPath, beside)
	require.Error(t, err, "with no daemon dir, nothing is looked for beside it")
}

func TestExeNameAddsTheWindowsSuffixOnlyThere(t *testing.T) {
	if runtime.GOOS == "windows" {
		require.Equal(t, "spark.exe", exeName("spark"))
		require.Equal(t, "spark.exe", exeName("spark.exe"))
	} else {
		require.Equal(t, "spark", exeName("spark"))
	}
}
