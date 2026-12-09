package recipe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/registry/cas"
)

// An image of the Rust kernel (image.KernelJerboa) has no mkfs that rebuilds
// its disk on another host, so its recipe carries the disk itself: a disk
// recipe. Its manifest is a JSON document
//
//	{"chunkSize":1048576,"chunks":["sha256:…","zero:3","sha256:…"]}
//
// that lists the disk in order, one chunk of chunkSize bytes at a time (the
// last one is shorter when the disk size is not a multiple of it). An entry
// is the digest of the chunk's bytes, which is one of the recipe's blobs, or
// "zero:N" for N chunks of zeros, which are neither uploaded nor
// downloaded. A pull puts the chunks together and checks the result against
// the recipe's disk digest; no tool ever reads them.
//
// The recipe keeps the schema and fields of a recipe of the C kernel, which
// is all a registry accepts. What marks it is its toolset version,
// DiskToolset: a client that knows only recipes of the C kernel refuses it
// as an invalid toolset version rather than run an mkfs for it.
const DiskToolset = "jerboa-disk/1"

// ChunkSize is the size of the chunks of a disk recipe. It is a trade-off:
// smaller chunks skip more of a disk's empty space and share more between
// images that differ in a few files, larger ones make fewer blobs. At 1 MiB
// a disk at the default pull limit (64 GiB) is 65536 chunks, under the
// 100000 blobs a pull accepts, and a chunk is well under a pack
// (pack.TargetSize).
const ChunkSize = 1 << 20

// EmptyDigest is the SHA-256 of no bytes. A disk recipe names it as the boot
// and kernel images of its toolset, which a registry requires to be digests:
// the disk needs neither, since the daemon boots the image with its own
// Rust kernel, and the empty digest says exactly that.
const EmptyDigest = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// zeroPrefix starts a run of chunks of zeros in a disk manifest.
const zeroPrefix = "zero:"

type diskManifest struct {
	ChunkSize int64    `json:"chunkSize"`
	Chunks    []string `json:"chunks"`
}

// diskEntry is one entry of a disk manifest: a chunk's digest, or a run of
// zeros chunks long.
type diskEntry struct {
	digest string
	zeros  int64
}

// IsDisk reports whether r is a disk recipe, of an image of the Rust kernel.
func (r *Recipe) IsDisk() bool { return r.Toolset.Version == DiskToolset }

// diskChunks is the number of chunks of a disk of size bytes.
func diskChunks(size int64) int64 {
	n := size / ChunkSize
	if size%ChunkSize != 0 {
		n++
	}
	return n
}

// chunkLen is the length of chunk pos of a disk of size bytes.
func chunkLen(size, pos int64) int64 {
	return min(ChunkSize, size-pos*ChunkSize)
}

// parseDiskManifest reads a disk manifest for a disk of size bytes. Only the
// canonical encoding is accepted: one spelling per disk, with adjacent runs
// of zeros merged, so that equal disks give equal recipes.
func parseDiskManifest(text string, size int64) ([]diskEntry, error) {
	var m diskManifest
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("recipe: disk manifest: %w", err)
	}
	if canonical, err := json.Marshal(m); err != nil || string(canonical) != text {
		return nil, fmt.Errorf("recipe: disk manifest is not in canonical encoding")
	}
	if m.ChunkSize != ChunkSize {
		return nil, fmt.Errorf("recipe: disk manifest has chunks of %d bytes, not %d", m.ChunkSize, ChunkSize)
	}
	total := diskChunks(size)
	entries := make([]diskEntry, 0, len(m.Chunks))
	var pos int64
	for _, c := range m.Chunks {
		if pos >= total {
			return nil, fmt.Errorf("recipe: disk manifest lists more than the %d chunks of the disk", total)
		}
		if rest, ok := strings.CutPrefix(c, zeroPrefix); ok {
			n, err := strconv.ParseInt(rest, 10, 64)
			if err != nil || n < 1 || strconv.FormatInt(n, 10) != rest {
				return nil, fmt.Errorf("recipe: disk manifest has an invalid run of zeros %q", c)
			}
			if len(entries) > 0 && entries[len(entries)-1].zeros > 0 {
				return nil, fmt.Errorf("recipe: disk manifest has two runs of zeros in a row")
			}
			if n > total-pos {
				return nil, fmt.Errorf("recipe: disk manifest lists more than the %d chunks of the disk", total)
			}
			entries = append(entries, diskEntry{zeros: n})
			pos += n
			continue
		}
		if _, ok := cas.ParseDigest(c); !ok {
			return nil, fmt.Errorf("recipe: disk manifest has an invalid chunk %q", c)
		}
		entries = append(entries, diskEntry{digest: c})
		pos++
	}
	if pos != total {
		return nil, fmt.Errorf("recipe: disk manifest lists %d chunks, the disk has %d", pos, total)
	}
	return entries, nil
}

// validateDisk is Validate for a disk recipe, past the checks every recipe
// takes: the manifest lists the disk, each chunk's blob is listed with the
// size of every place it fills, and nothing else is listed.
func (r *Recipe) validateDisk(listed map[string]bool) error {
	if r.Toolset.Boot != EmptyDigest || r.Toolset.Kernel != EmptyDigest {
		return fmt.Errorf("recipe: a disk recipe names no boot or kernel image")
	}
	// The Rust kernel loads the disk as its root file system: there is no
	// boot code and no layout to choose (image.Manifest.Validate).
	if r.Layout != image.LayoutStandard {
		return fmt.Errorf("recipe: a disk recipe has no layout, got %q", r.Layout)
	}
	entries, err := parseDiskManifest(r.Manifest, r.DiskSize)
	if err != nil {
		return err
	}
	sizes := map[string]int64{}
	var pos int64
	for _, e := range entries {
		if e.zeros > 0 {
			pos += e.zeros
			continue
		}
		n := chunkLen(r.DiskSize, pos)
		if prev, ok := sizes[e.digest]; ok && prev != n {
			return fmt.Errorf("recipe: chunk %s fills places of %d and %d bytes", e.digest, prev, n)
		}
		sizes[e.digest] = n
		pos++
	}
	if len(sizes) == 0 {
		// A registry takes no recipe without blobs, and an image's disk is
		// never all zeros.
		return fmt.Errorf("recipe: a disk recipe lists no chunks")
	}
	for _, b := range r.Blobs {
		n, ok := sizes[b.Digest]
		if !ok {
			return fmt.Errorf("recipe: blob %s is listed but not used", b.Digest)
		}
		if b.Size != n {
			return fmt.Errorf("recipe: blob %s is listed as %d bytes, its chunk is %d", b.Digest, b.Size, n)
		}
	}
	for d := range sizes {
		if !listed[d] {
			return fmt.Errorf("recipe: blob %s is used but not listed", d)
		}
	}
	return nil
}

// AssembledBytes is how many bytes assembling r writes: the files mkfs reads
// for a recipe of the C kernel, every chunk that is not zeros for a disk
// recipe (a chunk can fill more than one place). r must be valid.
func (r *Recipe) AssembledBytes() int64 {
	if !r.IsDisk() {
		return r.BlobBytes()
	}
	entries, err := parseDiskManifest(r.Manifest, r.DiskSize)
	if err != nil {
		return r.DiskSize
	}
	var n, pos int64
	for _, e := range entries {
		if e.zeros > 0 {
			pos += e.zeros
			continue
		}
		n += chunkLen(r.DiskSize, pos)
		pos++
	}
	return n
}

// assembleDisk writes the disk of a valid disk recipe to out from its chunks
// in store, leaving the runs of zeros as holes, and checks it against the
// recipe's digest. On any failure out is removed.
func assembleDisk(ctx context.Context, r *Recipe, store *cas.Store, out string) (err error) {
	entries, err := parseDiskManifest(r.Manifest, r.DiskSize)
	if err != nil {
		return err
	}
	_ = os.Remove(out)
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // caller-owned path
	if err != nil {
		return fmt.Errorf("recipe: create disk: %w", err)
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if err != nil {
			_ = os.Remove(out)
		}
	}()
	if err := f.Truncate(r.DiskSize); err != nil {
		return fmt.Errorf("recipe: size disk: %w", err)
	}
	var pos int64
	for _, e := range entries {
		if e.zeros > 0 {
			pos += e.zeros
			continue
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("recipe: assemble disk: %w", err)
		}
		if err := copyChunk(f, store, e.digest, pos*ChunkSize, chunkLen(r.DiskSize, pos)); err != nil {
			return err
		}
		pos++
	}
	cerr := f.Close()
	f = nil
	if cerr != nil {
		return fmt.Errorf("recipe: write disk: %w", cerr)
	}
	got, err := diskclone.HashFile(out)
	if err != nil {
		return fmt.Errorf("recipe: hash disk: %w", err)
	}
	if got != r.DiskDigest {
		return fmt.Errorf("recipe: assembled disk %s does not match %s", got, r.DiskDigest)
	}
	return nil
}

// copyChunk writes the stored chunk digest, which must be n bytes long, at
// offset off of f.
func copyChunk(f *os.File, store *cas.Store, digest string, off, n int64) error {
	path, err := store.Path(digest)
	if err != nil {
		return fmt.Errorf("recipe: %w", err)
	}
	src, err := os.Open(path) //nolint:gosec // store-owned path
	if err != nil {
		return fmt.Errorf("recipe: chunk %s: %w", digest, err)
	}
	defer func() { _ = src.Close() }()
	// One byte more than the chunk tells a stored blob that is too long.
	written, err := io.Copy(io.NewOffsetWriter(f, off), io.LimitReader(src, n+1))
	if err != nil {
		return fmt.Errorf("recipe: chunk %s: %w", digest, err)
	}
	if written != n {
		return fmt.Errorf("recipe: chunk %s is %d bytes in the store, not %d", digest, written, n)
	}
	return nil
}

// zeroChunk is a chunk of zeros, compared with each chunk a build records.
var zeroChunk = make([]byte, ChunkSize)

// recordDisk records the disk of a build of the Rust kernel as a disk
// recipe: each chunk that is not all zeros goes into the store.
func (rec Recorder) recordDisk(ctx context.Context, b image.BuildRecord) (string, error) {
	if b.DiskPath == "" {
		return "", fmt.Errorf("recipe: build has no disk")
	}
	f, err := os.Open(b.DiskPath)
	if err != nil {
		return "", fmt.Errorf("recipe: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("recipe: %w", err)
	}
	size := b.Manifest.DiskSize
	if st.Size() != size || size <= 0 {
		return "", fmt.Errorf("recipe: the disk is %d bytes, its image says %d", st.Size(), size)
	}
	h := sha256.New()
	buf := make([]byte, ChunkSize)
	var chunks []string
	var zeros int64
	sizes := map[string]int64{}
	for pos := range diskChunks(size) {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("recipe: %w", err)
		}
		n := chunkLen(size, pos)
		chunk := buf[:n]
		if _, err := io.ReadFull(f, chunk); err != nil {
			return "", fmt.Errorf("recipe: read disk: %w", err)
		}
		_, _ = h.Write(chunk)
		if bytes.Equal(chunk, zeroChunk[:n]) {
			zeros++
			continue
		}
		if zeros > 0 {
			chunks = append(chunks, zeroPrefix+strconv.FormatInt(zeros, 10))
			zeros = 0
		}
		d, err := rec.Store.PutBytes(chunk)
		if err != nil {
			return "", fmt.Errorf("recipe: store chunk: %w", err)
		}
		chunks = append(chunks, d)
		sizes[d] = n
	}
	if zeros > 0 {
		chunks = append(chunks, zeroPrefix+strconv.FormatInt(zeros, 10))
	}
	// The recipe must name the disk the image holds, read here once more.
	if got := cas.Prefix + hex.EncodeToString(h.Sum(nil)); got != b.Manifest.DiskDigest {
		return "", fmt.Errorf("recipe: the disk read %s, its image says %s", got, b.Manifest.DiskDigest)
	}
	manifest, err := json.Marshal(diskManifest{ChunkSize: ChunkSize, Chunks: chunks})
	if err != nil {
		return "", fmt.Errorf("recipe: %w", err)
	}
	r := &Recipe{
		SchemaVersion: SchemaVersion,
		MediaType:     MediaType,
		Platform:      b.Manifest.Platform,
		Architecture:  b.Manifest.Architecture,
		Layout:        b.Manifest.Layout,
		Config:        b.Manifest.Config,
		Packages:      b.Manifest.Packages,
		Toolset:       Toolset{Version: DiskToolset, Boot: EmptyDigest, Kernel: EmptyDigest},
		Manifest:      string(manifest),
		DiskDigest:    b.Manifest.DiskDigest,
		DiskSize:      size,
	}
	for d, n := range sizes {
		r.Blobs = append(r.Blobs, Blob{Digest: d, Size: n})
	}
	sort.Slice(r.Blobs, func(i, j int) bool { return r.Blobs[i].Digest < r.Blobs[j].Digest })
	return rec.store(r)
}

// store validates r and puts its encoding in the store.
func (rec Recorder) store(r *Recipe) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	data, err := r.Encode()
	if err != nil {
		return "", err
	}
	digest, err := rec.Store.PutBytes(data)
	if err != nil {
		return "", fmt.Errorf("recipe: store: %w", err)
	}
	return digest, nil
}
