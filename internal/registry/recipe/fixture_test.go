package recipe

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"slices"
	"sort"
	"testing"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/registry/pack"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// TestWriteWorkerFixture writes the pack upload, recipe and hostile frame the
// registry Worker's tests decode, so both sides of the protocol are checked
// against the same bytes:
//
//	JERBOA_WORKER_FIXTURE=<worker>/test/fixtures/go.json go test ./internal/registry/recipe -run WorkerFixture
//
// where <worker> is a checkout of the registry Worker (AitorConS/jerboa-registry).
func TestWriteWorkerFixture(t *testing.T) {
	out := os.Getenv("JERBOA_WORKER_FIXTURE")
	if out == "" {
		t.Skip("set JERBOA_WORKER_FIXTURE to regenerate the Worker test fixture")
	}
	// A disk of a chunk, a chunk of zeros and a short last chunk.
	chunks := [][]byte{bytes.Repeat([]byte("superblock "), ChunkSize/11+1)[:ChunkSize], []byte("the last chunk")}
	w, err := pack.NewWriter(zstd.SpeedDefault)
	require.NoError(t, err)
	var digests []string
	for _, data := range chunks {
		digests = append(digests, digestOf(data))
		require.NoError(t, w.Add(pack.Blob{Digest: digestOf(data), Size: int64(len(data)),
			Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }}))
	}
	packs := w.Close()
	require.Len(t, packs, 1)
	upload, err := pack.EncodeUpload(packs[0])
	require.NoError(t, err)

	disk := slices.Concat(chunks[0], make([]byte, ChunkSize), chunks[1])
	manifest, err := json.Marshal(diskManifest{ChunkSize: ChunkSize, Chunks: []string{digests[0], "zero:1", digests[1]}})
	require.NoError(t, err)
	r := &Recipe{
		SchemaVersion: SchemaVersion, MediaType: MediaType,
		Platform: "linux/amd64", Architecture: "amd64",
		Config:     image.Config{Memory: "256M", CPUs: 1},
		Toolset:    Toolset{Version: DiskToolset, Boot: EmptyDigest, Kernel: EmptyDigest},
		Manifest:   string(manifest),
		DiskDigest: digestOf(disk), DiskSize: int64(len(disk)),
	}
	for i, data := range chunks {
		r.Blobs = append(r.Blobs, Blob{Digest: digests[i], Size: int64(len(data))})
	}
	sort.Slice(r.Blobs, func(i, j int) bool { return r.Blobs[i].Digest < r.Blobs[j].Digest })
	require.NoError(t, r.Validate())
	recipeBytes, err := r.Encode()
	require.NoError(t, err)
	recipeDigest, err := r.Digest()
	require.NoError(t, err)

	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	bomb := enc.EncodeAll(make([]byte, 8<<20), nil)

	doc := map[string]any{
		"upload":       base64.StdEncoding.EncodeToString(upload),
		"pack":         packs[0].Digest,
		"entries":      packs[0].Entries,
		"recipe":       base64.StdEncoding.EncodeToString(recipeBytes),
		"recipeDigest": recipeDigest,
		"bombFrame":    base64.StdEncoding.EncodeToString(bomb),
		"bombDigest":   digestOf([]byte("small")),
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, append(data, '\n'), 0o644))
}
