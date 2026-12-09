package transfer

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
)

// noMkfs fails a test that runs mkfs: images of the Rust kernel need none.
func noMkfs(t *testing.T) MkfsFor {
	return func(context.Context, string) (string, error) {
		t.Error("mkfs was asked for a disk recipe")
		return "", os.ErrNotExist
	}
}

func chunkOf(seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, recipe.ChunkSize)
	for i := range b {
		b[i] = byte(r.Uint32()) | 1
	}
	return b
}

// recordDisk records data as the disk of an image of the Rust kernel in
// store and returns its recipe's digest.
func recordDisk(t *testing.T, store *cas.Store, data []byte) string {
	t.Helper()
	disk := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(disk, data, 0o644))
	digest, err := diskclone.HashFile(disk)
	require.NoError(t, err)
	d, err := recipe.Recorder{Store: store}.Record(context.Background(), image.BuildRecord{
		Manifest: image.Manifest{
			SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
			Platform: "linux/amd64", Architecture: "amd64", Config: image.Config{Memory: "256M", CPUs: 1},
			DiskDigest: digest, DiskSize: int64(len(data)),
		},
		DiskPath: disk,
	})
	require.NoError(t, err)
	return d
}

func TestDiskRecipePushPullRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)

	// Two chunks of data and a large empty tail, as a burrow disk has.
	v1Disk := append(append(chunkOf(1), chunkOf(2)...), make([]byte, 30*recipe.ChunkSize)...)
	v1 := recordDisk(t, local, v1Disk)
	res, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1, Mkfs: noMkfs(t)})
	require.NoError(t, err)
	require.Equal(t, 2, res.Blobs, "the empty chunks are not blobs")
	require.Equal(t, 2, res.BlobsUploaded)
	// What the registry stored is what it takes (registrytest checks the
	// registry's own rules for a recipe).
	_, ok := e.reg.Object("recipes/" + v1[len("sha256:"):] + ".json")
	require.True(t, ok)

	// A new version that changes one chunk uploads that chunk only.
	v2Disk := bytes.Clone(v1Disk)
	copy(v2Disk[recipe.ChunkSize:], chunkOf(3))
	v2 := recordDisk(t, local, v2Disk)
	res, err = Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v2"), Store: local, Recipe: v2, Mkfs: noMkfs(t)})
	require.NoError(t, err)
	require.Equal(t, 1, res.BlobsUploaded)

	// Another machine pulls both, fetching the shared chunk once.
	remote := newStore(t)
	out := filepath.Join(t.TempDir(), "disk.img")
	pulled, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Mkfs: noMkfs(t), Out: out})
	require.NoError(t, err)
	require.True(t, pulled.Parsed.IsDisk())
	require.Equal(t, 2, pulled.BlobsFetched)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	require.True(t, bytes.Equal(v1Disk, got), "the pulled disk is not the pushed one")

	pulled, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v2"), Store: remote, Mkfs: noMkfs(t), Out: out})
	require.NoError(t, err)
	require.Equal(t, 1, pulled.BlobsFetched)
	got, err = os.ReadFile(out)
	require.NoError(t, err)
	require.True(t, bytes.Equal(v2Disk, got))
}

func TestFaults_DiskPullWithADamagedLocalChunk(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	data := append(chunkOf(4), make([]byte, recipe.ChunkSize)...)
	d := recordDisk(t, local, data)
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: d, Mkfs: noMkfs(t)})
	require.NoError(t, err)

	// The pulling store holds the chunk, damaged: the pull fetches it again.
	remote := newStore(t)
	out := filepath.Join(t.TempDir(), "disk.img")
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Mkfs: noMkfs(t), Out: out})
	require.NoError(t, err)
	r, err := recipe.Load(remote, d)
	require.NoError(t, err)
	damageBlob(t, remote, r.Blobs[0].Digest)
	pulled, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Mkfs: noMkfs(t), Out: out})
	require.NoError(t, err)
	require.Equal(t, 1, pulled.Repaired)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, got))

	// Without the registry, the damage cannot be repaired and nothing is left.
	damageBlob(t, remote, r.Blobs[0].Digest)
	e.reg.Close()
	out2 := filepath.Join(t.TempDir(), "disk.img")
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Mkfs: noMkfs(t), Out: out2})
	require.Error(t, err)
	assert.NoFileExists(t, out2)
}

// The space a disk pull needs is what it writes: the chunks, not the runs of
// zeros, however large the disk says it is.
func TestDiskPullNeedsSpaceForItsChunksOnly(t *testing.T) {
	local := newStore(t)
	d := recordDisk(t, local, append(chunkOf(5), make([]byte, 200*recipe.ChunkSize)...))
	r, err := recipe.Load(local, d)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		// A disk file is not sparse there: it takes its whole size.
		require.Equal(t, r.DiskSize, assembledDiskNeed(r))
		return
	}
	require.Equal(t, int64(recipe.ChunkSize), assembledDiskNeed(r))
}
