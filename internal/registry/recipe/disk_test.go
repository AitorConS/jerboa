package recipe

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/registry/cas"
)

// randomBytes returns n bytes that are not zeros, the same for a seed.
func randomBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32()) | 1
	}
	return b
}

type diskFixture struct {
	store *cas.Store
	r     *Recipe
	disk  string
	data  []byte
}

// recordDiskOf records data as the disk of an image of the Rust kernel.
func recordDiskOf(t *testing.T, data []byte) diskFixture {
	t.Helper()
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk.img")
	require.NoError(t, os.WriteFile(disk, data, 0o644))
	digest, err := diskclone.HashFile(disk)
	require.NoError(t, err)
	store, err := cas.New(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	d, err := Recorder{Store: store}.Record(context.Background(), image.BuildRecord{
		Manifest: image.Manifest{
			SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
			Platform: "linux/amd64", Architecture: "amd64",
			Config:     image.Config{Memory: "256M", CPUs: 1},
			DiskDigest: digest, DiskSize: int64(len(data)),
		},
		DiskPath: disk,
	})
	require.NoError(t, err)
	r, err := Load(store, d)
	require.NoError(t, err)
	return diskFixture{store: store, r: r, disk: disk, data: data}
}

// sampleDisk is a disk of three and a half chunks: one, zeros, the first
// one again, and half a chunk of something else.
func sampleDisk() []byte {
	a := randomBytes(1, ChunkSize)
	var b bytes.Buffer
	b.Write(a)
	b.Write(make([]byte, ChunkSize))
	b.Write(a)
	b.Write(randomBytes(2, ChunkSize/2))
	return b.Bytes()
}

func TestDiskRecipe_RecordsTheDiskAndAssemblesIt(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	require.True(t, f.r.IsDisk())
	require.Equal(t, Toolset{Version: DiskToolset, Boot: EmptyDigest, Kernel: EmptyDigest}, f.r.Toolset)

	// The repeated chunk is one blob, the zeros none, and the last chunk is
	// as long as what is left of the disk.
	require.Len(t, f.r.Blobs, 2)
	a, err := f.store.PutBytes(f.data[:ChunkSize])
	require.NoError(t, err)
	b, err := f.store.PutBytes(f.data[3*ChunkSize:])
	require.NoError(t, err)
	assert.Equal(t, `{"chunkSize":1048576,"chunks":["`+a+`","zero:1","`+a+`","`+b+`"]}`, f.r.Manifest)
	sizes := map[string]int64{}
	for _, blob := range f.r.Blobs {
		sizes[blob.Digest] = blob.Size
	}
	assert.Equal(t, map[string]int64{a: ChunkSize, b: ChunkSize / 2}, sizes)
	assert.Equal(t, int64(2*ChunkSize+ChunkSize/2), f.r.AssembledBytes(), "the run of zeros is not written")

	out := filepath.Join(t.TempDir(), "pulled.img")
	require.NoError(t, Assemble(context.Background(), f.r, f.store, out))
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	require.True(t, bytes.Equal(f.data, got), "the assembled disk is not the recorded one")
}

func TestDiskRecipe_DiskOfOneShortChunk(t *testing.T) {
	f := recordDiskOf(t, []byte("superblock"))
	require.Len(t, f.r.Blobs, 1)
	require.Equal(t, int64(len("superblock")), f.r.Blobs[0].Size)
	out := filepath.Join(t.TempDir(), "pulled.img")
	require.NoError(t, Assemble(context.Background(), f.r, f.store, out))
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "superblock", string(got))
}

func TestDiskRecipe_RecordRefusesADiskThatIsNotTheImages(t *testing.T) {
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk.img")
	require.NoError(t, os.WriteFile(disk, sampleDisk(), 0o644))
	store, err := cas.New(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	m := image.Manifest{
		SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
		Platform: "linux/amd64", Architecture: "amd64", Config: image.Config{Memory: "256M", CPUs: 1},
		DiskDigest: "sha256:" + strings.Repeat("a", 64), DiskSize: int64(len(sampleDisk())),
	}
	_, err = Recorder{Store: store}.Record(context.Background(), image.BuildRecord{Manifest: m, DiskPath: disk})
	require.ErrorContains(t, err, "its image says")

	m.DiskSize++
	_, err = Recorder{Store: store}.Record(context.Background(), image.BuildRecord{Manifest: m, DiskPath: disk})
	require.ErrorContains(t, err, "its image says")

	_, err = Recorder{Store: store}.Record(context.Background(), image.BuildRecord{Manifest: m})
	require.ErrorContains(t, err, "no disk")
}

// validDisk returns a valid disk recipe, without blobs in any store, for
// tests of what Parse refuses.
func validDisk() *Recipe {
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	return &Recipe{
		SchemaVersion: SchemaVersion, MediaType: MediaType, Platform: "linux/amd64", Architecture: "amd64",
		Config:     image.Config{Memory: "256M", CPUs: 1},
		Toolset:    Toolset{Version: DiskToolset, Boot: EmptyDigest, Kernel: EmptyDigest},
		Manifest:   `{"chunkSize":1048576,"chunks":["` + a + `","zero:2","` + b + `"]}`,
		Blobs:      []Blob{{Digest: a, Size: ChunkSize}, {Digest: b, Size: 100}},
		DiskDigest: "sha256:" + strings.Repeat("c", 64), DiskSize: 3*ChunkSize + 100,
	}
}

func TestDiskRecipe_ParseRefusesWhatIsNotADisk(t *testing.T) {
	data, err := validDisk().Encode()
	require.NoError(t, err)
	_, err = Parse(data)
	require.NoError(t, err, "the base recipe must be valid")

	a, b, c := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
	chunks := func(entries ...string) string {
		m, _ := json.Marshal(diskManifest{ChunkSize: ChunkSize, Chunks: entries})
		return string(m)
	}
	cases := map[string]func(r *Recipe){
		"spaces in the manifest":  func(r *Recipe) { r.Manifest = strings.Replace(r.Manifest, `,"chunks"`, `, "chunks"`, 1) },
		"another chunk size":      func(r *Recipe) { r.Manifest = strings.Replace(r.Manifest, "1048576", "4096", 1) },
		"unknown manifest field":  func(r *Recipe) { r.Manifest = strings.Replace(r.Manifest, `{"chunkSize"`, `{"x":1,"chunkSize"`, 1) },
		"manifest is not JSON":    func(r *Recipe) { r.Manifest = `(children:())` },
		"two runs of zeros":       func(r *Recipe) { r.Manifest = chunks(a, "zero:1", "zero:1", b) },
		"run of no zeros":         func(r *Recipe) { r.Manifest = chunks(a, "zero:0", "zero:2", b) },
		"run with a leading zero": func(r *Recipe) { r.Manifest = chunks(a, "zero:02", b) },
		"negative run":            func(r *Recipe) { r.Manifest = chunks(a, "zero:-2", b) },
		"huge run":                func(r *Recipe) { r.Manifest = chunks(a, "zero:9223372036854775807", b) },
		"too few chunks":          func(r *Recipe) { r.Manifest = chunks(a, "zero:1", b) },
		"too many chunks":         func(r *Recipe) { r.Manifest = chunks(a, "zero:2", b, b) },
		"not a digest":            func(r *Recipe) { r.Manifest = chunks(a, "zero:2", "/etc/passwd") },
		"chunk not listed":        func(r *Recipe) { r.Manifest = chunks(a, "zero:2", c) },
		"blob listed, not used":   func(r *Recipe) { r.Manifest = chunks(a, "zero:2", a) },
		"one chunk, two sizes": func(r *Recipe) {
			r.Manifest = chunks(b, "zero:2", b)
			r.Blobs = []Blob{{Digest: b, Size: 100}}
		},
		"wrong chunk size":         func(r *Recipe) { r.Blobs[0].Size = ChunkSize - 1 },
		"wrong last chunk size":    func(r *Recipe) { r.Blobs[1].Size = ChunkSize },
		"disk size off by one":     func(r *Recipe) { r.DiskSize++ },
		"no chunks, only zeros":    func(r *Recipe) { r.Manifest, r.Blobs = chunks("zero:4"), nil },
		"unsorted blobs":           func(r *Recipe) { r.Blobs[0], r.Blobs[1] = r.Blobs[1], r.Blobs[0] },
		"a boot image":             func(r *Recipe) { r.Toolset.Boot = a },
		"a kernel image":           func(r *Recipe) { r.Toolset.Kernel = a },
		"a layout":                 func(r *Recipe) { r.Layout = "compact" },
		"run defaults a VM cannot": func(r *Recipe) { r.Config.CPUs = 100000 },
		"no disk":                  func(r *Recipe) { r.DiskSize = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := validDisk()
			mutate(r)
			data, err := r.Encode()
			require.NoError(t, err)
			_, err = Parse(data)
			require.Error(t, err)
		})
	}
}

// A disk manifest under the C kernel's toolset is a recipe of the C kernel,
// which is refused.
func TestDiskRecipe_IsNotTakenForAnMkfsRecipe(t *testing.T) {
	r := validDisk()
	r.Toolset.Version = "v0.2.3"
	data, err := r.Encode()
	require.NoError(t, err)
	_, err = Parse(data)
	require.ErrorIs(t, err, ErrCKernel)
}

func TestFaults_DiskAssemblyLeavesNoDisk(t *testing.T) {
	ctx := context.Background()
	damage := func(f diskFixture, digest string, how func([]byte) []byte) func() {
		p, err := f.store.Path(digest)
		require.NoError(t, err)
		whole, err := os.ReadFile(p)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(p, 0o644))
		require.NoError(t, os.WriteFile(p, how(whole), 0o644))
		return func() { require.NoError(t, os.WriteFile(p, whole, 0o644)) }
	}
	damages := map[string]func([]byte) []byte{
		"truncated": func(b []byte) []byte { return b[:len(b)/2] },
		"grown":     func(b []byte) []byte { return append(bytes.Clone(b), 1) },
		"bit flip":  func(b []byte) []byte { c := bytes.Clone(b); c[len(c)/2] ^= 4; return c },
		"empty":     func([]byte) []byte { return nil },
	}
	for name, how := range damages {
		t.Run(name, func(t *testing.T) {
			f := recordDiskOf(t, sampleDisk())
			for _, b := range f.r.Blobs {
				restore := damage(f, b.Digest, how)
				out := filepath.Join(t.TempDir(), "disk.img")
				require.Error(t, Assemble(ctx, f.r, f.store, out), "blob %s", b.Digest)
				assert.NoFileExists(t, out)
				// A disk from an earlier assembly does not survive a
				// failed one, where it could be taken for this image's.
				require.NoError(t, os.WriteFile(out, []byte("the previous image's disk"), 0o644))
				require.Error(t, Assemble(ctx, f.r, f.store, out))
				assert.NoFileExists(t, out)
				restore()
			}
			require.NoError(t, Assemble(ctx, f.r, f.store, filepath.Join(t.TempDir(), "disk.img")))
		})
	}

	t.Run("missing chunk", func(t *testing.T) {
		f := recordDiskOf(t, sampleDisk())
		p, err := f.store.Path(f.r.Blobs[0].Digest)
		require.NoError(t, err)
		require.NoError(t, os.Remove(p))
		out := filepath.Join(t.TempDir(), "disk.img")
		require.ErrorContains(t, Assemble(ctx, f.r, f.store, out), "not in the store")
		assert.NoFileExists(t, out)
	})

	t.Run("wrong disk digest", func(t *testing.T) {
		f := recordDiskOf(t, sampleDisk())
		r := *f.r
		r.DiskDigest = "sha256:" + strings.Repeat("d", 64)
		out := filepath.Join(t.TempDir(), "disk.img")
		require.ErrorContains(t, Assemble(ctx, &r, f.store, out), "does not match")
		assert.NoFileExists(t, out)
	})

	t.Run("canceled", func(t *testing.T) {
		f := recordDiskOf(t, sampleDisk())
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		out := filepath.Join(t.TempDir(), "disk.img")
		require.ErrorIs(t, Assemble(canceled, f.r, f.store, out), context.Canceled)
		assert.NoFileExists(t, out)
	})

	t.Run("a disk already at out is replaced", func(t *testing.T) {
		f := recordDiskOf(t, sampleDisk())
		out := filepath.Join(t.TempDir(), "disk.img")
		require.NoError(t, os.WriteFile(out, bytes.Repeat([]byte{7}, 5*ChunkSize), 0o644))
		require.NoError(t, Assemble(ctx, f.r, f.store, out))
		got, err := os.ReadFile(out)
		require.NoError(t, err)
		require.True(t, bytes.Equal(f.data, got))
	})
}

func FuzzParseDisk(f *testing.F) {
	seed, err := validDisk().Encode()
	require.NoError(f, err)
	f.Add(seed)
	f.Add([]byte(strings.Replace(string(seed), `"zero:2"`, `"zero:1","zero:1"`, 1)))
	f.Add([]byte(strings.Replace(string(seed), `"zero:2"`, `"zero:02"`, 1)))
	f.Add([]byte(strings.Replace(string(seed), `"diskSize":3145828`, `"diskSize":9223372036854775807`, 1)))
	f.Add([]byte(strings.Replace(string(seed), `1048576,`, `0,`, 1)))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := Parse(data)
		if err != nil {
			require.Nil(t, r)
			return
		}
		again, err := r.Encode()
		require.NoError(t, err)
		require.Equal(t, data, again)
		if !r.IsDisk() {
			return
		}
		// What parses lists the whole disk, each place once, and its blobs
		// are exactly the chunks it uses, at their sizes.
		entries, err := parseDiskManifest(r.Manifest, r.DiskSize)
		require.NoError(t, err)
		var pos int64
		used := map[string]int64{}
		for _, e := range entries {
			if e.zeros > 0 {
				pos += e.zeros
				continue
			}
			used[e.digest] = chunkLen(r.DiskSize, pos)
			pos++
		}
		require.Equal(t, diskChunks(r.DiskSize), pos)
		require.Len(t, r.Blobs, len(used))
		for _, b := range r.Blobs {
			require.Equal(t, used[b.Digest], b.Size)
		}
		require.LessOrEqual(t, r.AssembledBytes(), r.DiskSize)
	})
}
