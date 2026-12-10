package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeMkfs writes what burrow mkfs would: the magic, then zeros to size.
func fakeMkfs(_ context.Context, img string, size int64, label string) error {
	data := make([]byte, size)
	copy(data, burrowMagic)
	copy(data[64:], label)
	return os.WriteFile(img, data, 0o644)
}

func disk(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func TestProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want FileSystem
	}{
		{"new volume", make([]byte, 1<<20), Blank},
		{"empty file", nil, Blank},
		{"tfs", append([]byte("NVMTFS"), make([]byte, 4096)...), TFS},
		{"burrow", append([]byte("BURROWFS"), make([]byte, 4096)...), Burrow},
		{"something else", append(make([]byte, 100), 'x'), Unknown},
		{"short and not blank", []byte("ext4"), Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Probe(disk(t, tc.data))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	_, err := Probe(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
}

// A new volume becomes Burrow with its label, its mode and its size in
// whole blocks, and nothing else is left in its directory.
func TestFormatBurrow_NewVolume(t *testing.T) {
	p := disk(t, make([]byte, 1<<20+100))
	var gotSize int64
	require.NoError(t, FormatBurrow(context.Background(), p, "data", func(ctx context.Context, img string, size int64, label string) error {
		gotSize = size
		require.Equal(t, "data", label)
		return fakeMkfs(ctx, img, size, label)
	}))
	require.Equal(t, int64(1<<20), gotSize)
	held, err := Probe(p)
	require.NoError(t, err)
	require.Equal(t, Burrow, held)
	info, err := os.Stat(p)
	require.NoError(t, err)
	// Windows has no file modes; the data directory's ACL guards the disk.
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the disk keeps its mode")
	}
	entries, err := os.ReadDir(filepath.Dir(p))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary file is left")
}

// What is not a new volume is never formatted over: its data stays.
func TestFormatBurrow_RefusesWhatHoldsData(t *testing.T) {
	for _, data := range [][]byte{
		append([]byte("NVMTFS"), make([]byte, 4096)...),
		append([]byte("BURROWFS"), make([]byte, 4096)...),
		append(make([]byte, 10), 'x'),
	} {
		p := disk(t, data)
		called := false
		err := FormatBurrow(context.Background(), p, "data", func(context.Context, string, int64, string) error {
			called = true
			return nil
		})
		require.ErrorContains(t, err, "it is not formatted again")
		require.False(t, called)
		after, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		require.Equal(t, data, after)
	}
}

// A format that fails leaves the new volume as it was and no temporary
// file; one cut short by a crash leaves a temporary file the store removes
// when it opens.
func TestFormatBurrow_Failure(t *testing.T) {
	p := disk(t, make([]byte, 8192))
	err := FormatBurrow(context.Background(), p, "data", func(ctx context.Context, img string, size int64, label string) error {
		require.NoError(t, fakeMkfs(ctx, img, size/2, label))
		return errors.New("disk full")
	})
	require.ErrorContains(t, err, "disk full")
	held, perr := Probe(p)
	require.NoError(t, perr)
	require.Equal(t, Blank, held)
	entries, rerr := os.ReadDir(filepath.Dir(p))
	require.NoError(t, rerr)
	require.Len(t, entries, 1)

	require.ErrorContains(t, FormatBurrow(context.Background(), p, "", fakeMkfs), "empty label")
}

func TestNewStore_RemovesFormatsCutShort(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "disk.img"), make([]byte, 4096), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".disk.img.tmp-burrow"), []byte("BURROWFS"), 0o600))
	_, err := NewStore(root)
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "disk.img", entries[0].Name())
}

// fakeSeed writes what burrow mkfs --from would: the magic, the label, and
// the bytes of the one file under from, to size.
func fakeSeed(_ context.Context, img, from string, size int64, label string) error {
	content, err := os.ReadFile(filepath.Join(from, "data.txt"))
	if err != nil {
		return err
	}
	data := make([]byte, size)
	copy(data, burrowMagic)
	copy(data[64:], label)
	copy(data[128:], content)
	return os.WriteFile(img, data, 0o644)
}

// A seeded volume is Burrow, holds the files it was seeded with, keeps its
// mode, is at least the size asked for in whole blocks, and leaves nothing
// beside it. Seeding replaces what the volume held.
func TestSeedBurrow(t *testing.T) {
	from := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(from, "data.txt"), []byte("seeded"), 0o644))
	for _, before := range [][]byte{make([]byte, 16384), append([]byte("BURROWFS"), make([]byte, 16384-8)...)} {
		p := disk(t, before)
		var gotSize int64
		require.NoError(t, SeedBurrow(context.Background(), p, "db", from, 3*4096+100, func(ctx context.Context, img, dir string, size int64, label string) error {
			gotSize = size
			require.Equal(t, from, dir)
			return fakeSeed(ctx, img, dir, size, label)
		}))
		require.Equal(t, int64(16384), gotSize, "the disk's own size is more than asked for")
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		require.Equal(t, "seeded", string(got[128:134]))
		held, err := Probe(p)
		require.NoError(t, err)
		require.Equal(t, Burrow, held)
		info, err := os.Stat(p)
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		entries, err := os.ReadDir(filepath.Dir(p))
		require.NoError(t, err)
		require.Len(t, entries, 1)
	}

	p := disk(t, make([]byte, 4096))
	var gotSize int64
	require.NoError(t, SeedBurrow(context.Background(), p, "db", from, 3*4096+100, func(ctx context.Context, img, dir string, size int64, label string) error {
		gotSize = size
		return fakeSeed(ctx, img, dir, size, label)
	}))
	require.Equal(t, int64(4*4096), gotSize, "the size asked for, rounded up to whole blocks")
}

// A seed that fails, or writes no Burrow, leaves the volume as it was and
// nothing beside it; one cut short by a crash leaves a temporary file the
// store removes when it opens.
func TestSeedBurrow_Failures(t *testing.T) {
	from := t.TempDir()
	for name, seed := range map[string]BurrowSeeder{
		"burrow fails": func(ctx context.Context, img, _ string, size int64, label string) error {
			require.NoError(t, fakeMkfs(ctx, img, size/2, label))
			return errors.New("disk full")
		},
		"burrow writes no Burrow": func(_ context.Context, img, _ string, _ int64, _ string) error {
			return os.WriteFile(img, []byte("nonsense"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := append([]byte("BURROWFS"), []byte("the data it held")...)
			before = append(before, make([]byte, 8192)...)
			p := disk(t, before)
			require.Error(t, SeedBurrow(context.Background(), p, "db", from, 0, seed))
			got, err := os.ReadFile(p)
			require.NoError(t, err)
			require.Equal(t, before, got)
			entries, err := os.ReadDir(filepath.Dir(p))
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
	require.ErrorContains(t, SeedBurrow(context.Background(), disk(t, nil), "", from, 0, fakeSeed), "empty label")
	require.Error(t, SeedBurrow(context.Background(), filepath.Join(t.TempDir(), "missing"), "db", from, 0, fakeSeed))

	root := t.TempDir()
	dir := filepath.Join(root, "db")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "disk.img"), make([]byte, 4096), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".disk.img.tmp-seed"), []byte("BURROWFS"), 0o600))
	_, err := NewStore(root)
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}
