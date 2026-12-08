package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the disk keeps its mode")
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

// fakeConvert writes a Burrow disk that carries the TFS disk's bytes after
// the magic, so a test can tell the copy came from the source.
func fakeConvert(_ context.Context, src, dst string, size int64) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, append(append([]byte{}, burrowMagic...), data...), 0o644)
}

func TestConvertToBurrow(t *testing.T) {
	tfs := append([]byte("NVMTFS"), []byte("files of the application")...)
	p := disk(t, tfs)
	kept, err := ConvertToBurrow(context.Background(), p, fakeConvert)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(p), TFSKeptName), kept)
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, append([]byte("BURROWFS"), tfs...), got)
	old, err := os.ReadFile(kept)
	require.NoError(t, err)
	require.Equal(t, tfs, old, "the TFS disk is kept as it was")
	info, err := os.Stat(p)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Again: the volume is Burrow, and nothing changes.
	again, err := ConvertToBurrow(context.Background(), p, func(context.Context, string, string, int64) error {
		t.Fatal("a Burrow volume is not converted")
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, again)
}

func TestConvertToBurrow_Failures(t *testing.T) {
	tfs := append([]byte("NVMTFS"), make([]byte, 100)...)
	for _, tc := range []struct {
		name    string
		data    []byte
		convert BurrowConverter
		msg     string
	}{
		{"converter fails", tfs, func(ctx context.Context, src, dst string, size int64) error {
			require.NoError(t, os.WriteFile(dst, []byte("half"), 0o600))
			return errors.New("attributes: use --drop-attributes")
		}, "--drop-attributes"},
		{"converter writes no Burrow", tfs, func(ctx context.Context, src, dst string, size int64) error {
			return os.WriteFile(dst, []byte("nonsense"), 0o600)
		}, "did not write a Burrow"},
		{"new volume", make([]byte, 4096), fakeConvert, "nothing to convert"},
		{"unknown", []byte("ext4 or so"), fakeConvert, "nothing to convert"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := disk(t, tc.data)
			_, err := ConvertToBurrow(context.Background(), p, tc.convert)
			require.ErrorContains(t, err, tc.msg)
			got, rerr := os.ReadFile(p)
			require.NoError(t, rerr)
			require.Equal(t, tc.data, got, "the volume is as it was")
			entries, rerr := os.ReadDir(filepath.Dir(p))
			require.NoError(t, rerr)
			require.Len(t, entries, 1, "nothing is left beside it")
		})
	}
}

// A conversion cut short after the TFS disk got its second name: the next
// one replaces that name and finishes.
func TestConvertToBurrow_AfterACrash(t *testing.T) {
	tfs := append([]byte("NVMTFS"), []byte("data")...)
	p := disk(t, tfs)
	dir := filepath.Dir(p)
	require.NoError(t, os.Link(p, filepath.Join(dir, TFSKeptName)))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".disk.img.tmp-convert"), []byte("BURROWFS"), 0o600))
	_, err := NewStore(filepath.Dir(dir))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, ".disk.img.tmp-convert"))
	require.ErrorIs(t, err, os.ErrNotExist, "the store removes the half-written copy")

	kept, err := ConvertToBurrow(context.Background(), p, fakeConvert)
	require.NoError(t, err)
	old, err := os.ReadFile(kept)
	require.NoError(t, err)
	require.Equal(t, tfs, old)
}
