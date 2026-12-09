package image

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// An image stored by a Jerboa that ran the C kernel is not listed and does
// not resolve, with what to do, and can still be removed by its name.
func TestStore_ImageOfTheCKernel(t *testing.T) {
	s := makeStore(t)
	require.NoError(t, s.Put("hello", "latest", validManifest(), makeDiskFile(t)))
	require.NoError(t, s.Put("rust", "latest", validManifest(), makeDiskFile(t)))
	m, _, err := s.Get("hello:latest")
	require.NoError(t, err)

	// What a release of the C kernel wrote: schema 1, no kernel.
	old := []byte(`{"schemaVersion":1,"name":"hello","tag":"latest","created":"2026-01-01T00:00:00Z",` +
		`"config":{"memory":"256M","cpus":1},"diskDigest":"` + m.DiskDigest + `","diskSize":` + "23" + `,"layout":"compact"}`)
	imgDir := filepath.Join(s.root, strings.TrimPrefix(m.DiskDigest, "sha256:"))
	require.NoError(t, os.WriteFile(filepath.Join(imgDir, "manifest.json"), old, 0o644))
	require.NoError(t, os.WriteFile(tagManifestPath(imgDir, "hello:latest"), old, 0o644))

	list, err := s.List()
	require.NoError(t, err)
	require.Len(t, list, 1, "the other images are still listed")
	require.Equal(t, "rust", list[0].Name)
	old2, err := s.CKernelRefs()
	require.NoError(t, err)
	require.Equal(t, []string{"hello:latest"}, old2, "the daemon names the images it no longer lists")

	_, _, err = s.Get("hello:latest")
	require.ErrorIs(t, err, ErrCKernel)
	require.ErrorContains(t, err, "rebuild it with this version of jerboa")

	require.NoError(t, s.Remove("hello:latest"))
	_, _, err = s.Get("hello:latest")
	require.ErrorIs(t, err, ErrNotFound)
	old2, err = s.CKernelRefs()
	require.NoError(t, err)
	require.Empty(t, old2)
}

// A damaged index rebuilt from the stored images keeps the names of images of
// the C kernel: they stay reported and removable, and prune does not take
// their disks as unnamed.
func TestStore_RebuiltIndexKeepsImagesOfTheCKernel(t *testing.T) {
	for _, perTag := range []bool{true, false} {
		s := makeStore(t)
		require.NoError(t, s.Put("hello", "latest", validManifest(), makeDiskFile(t)))
		m, _, err := s.Get("hello:latest")
		require.NoError(t, err)
		old := []byte(`{"schemaVersion":1,"name":"hello","tag":"latest","created":"2026-01-01T00:00:00Z",` +
			`"config":{"memory":"256M","cpus":1},"diskDigest":"` + m.DiskDigest + `","diskSize":23,"layout":"compact"}`)
		imgDir := filepath.Join(s.root, strings.TrimPrefix(m.DiskDigest, "sha256:"))
		require.NoError(t, os.WriteFile(filepath.Join(imgDir, "manifest.json"), old, 0o644))
		if perTag {
			require.NoError(t, os.WriteFile(tagManifestPath(imgDir, "hello:latest"), old, 0o644))
		} else {
			// Stored before per-tag manifests.
			require.NoError(t, os.RemoveAll(filepath.Join(imgDir, "tags")))
		}
		require.NoError(t, os.WriteFile(filepath.Join(s.root, "refs.json"), []byte("{"), 0o644))

		names, err := s.CKernelRefs()
		require.NoError(t, err)
		require.Equal(t, []string{"hello:latest"}, names, "per-tag manifest: %v", perTag)
		pruned, err := s.PruneUnreferenced(func(string) bool { return false })
		require.NoError(t, err)
		require.Empty(t, pruned, "per-tag manifest: %v", perTag)
		require.FileExists(t, filepath.Join(imgDir, "disk.img"))
		require.NoError(t, s.Remove("hello:latest"))
		require.NoDirExists(t, imgDir)
	}
}
