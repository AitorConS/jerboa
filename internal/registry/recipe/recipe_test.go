package recipe

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/stretchr/testify/require"
)

func TestParseRequiresCanonicalValidRecipe(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	data, err := f.r.Encode()
	require.NoError(t, err)
	_, err = Parse(data)
	require.NoError(t, err)

	_, err = Parse(append([]byte(" "), data...))
	require.ErrorContains(t, err, "canonical")

	mutate := func(fn func(r *Recipe)) error {
		c := *f.r
		c.Blobs = append([]Blob(nil), f.r.Blobs...)
		fn(&c)
		return c.Validate()
	}
	require.ErrorContains(t, mutate(func(r *Recipe) { r.Blobs = r.Blobs[1:] }), "not listed")
	require.ErrorContains(t, mutate(func(r *Recipe) {
		r.Blobs = append(r.Blobs, Blob{Digest: "sha256:" + strings.Repeat("f", 64), Size: 1})
	}), "not used")
	require.ErrorContains(t, mutate(func(r *Recipe) { r.Blobs[0], r.Blobs[1] = r.Blobs[1], r.Blobs[0] }), "sorted")
	require.ErrorContains(t, mutate(func(r *Recipe) { r.Architecture = "arm64" }), "architecture")
}

// A recipe of the C kernel, which pushes before the Rust kernel recorded,
// is refused with what to do rather than assembled.
func TestValidateRefusesARecipeOfTheCKernel(t *testing.T) {
	program := "sha256:" + strings.Repeat("a", 64)
	boot, kernel := "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
	r := &Recipe{
		SchemaVersion: SchemaVersion, MediaType: MediaType,
		Platform: "linux/amd64", Architecture: "amd64", Layout: "compact",
		Config:     image.Config{Memory: "256M", CPUs: 1},
		Toolset:    Toolset{Version: "v0.2.3", Boot: boot, Kernel: kernel},
		Manifest:   `(children:(program:(contents:(host:"blob:` + program + `"))) program:/program)`,
		Blobs:      []Blob{{Digest: program, Size: 1}, {Digest: boot, Size: 1}, {Digest: kernel, Size: 1}},
		DiskDigest: "sha256:" + strings.Repeat("d", 64), DiskSize: 4,
	}
	require.ErrorIs(t, r.Validate(), ErrCKernel)
	data, err := r.Encode()
	require.NoError(t, err)
	_, err = Parse(data)
	require.ErrorIs(t, err, ErrCKernel)
	require.ErrorContains(t, err, "rebuild it and push it again")
}

func TestAssembleNeedsEveryBlob(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	p, _ := f.store.Path(f.r.Blobs[0].Digest)
	require.NoError(t, os.Remove(p))
	err := Assemble(context.Background(), f.r, f.store, filepath.Join(t.TempDir(), "d"))
	require.ErrorContains(t, err, "not in the store")
}

func TestCheckLimitsBoundsWhatAPullFetches(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	r := *f.r
	require.NoError(t, r.CheckLimits(DefaultLimits))
	require.NoError(t, r.CheckLimits(Limits{}), "a zero limit is no limit")

	cases := map[string]struct {
		limits Limits
		edit   func(r *Recipe)
		want   string
	}{
		"too many files":    {Limits{MaxBlobs: len(r.Blobs) - 1}, nil, "JERBOA_PULL_MAX_BLOBS"},
		"files too large":   {Limits{MaxBytes: r.BlobBytes() - 1}, nil, "JERBOA_PULL_MAX_BYTES"},
		"disk too large":    {DefaultLimits, func(r *Recipe) { r.DiskSize = DefaultLimits.MaxDiskSize + 1 }, "JERBOA_PULL_MAX_DISK_SIZE"},
		"VM disk too large": {DefaultLimits, func(r *Recipe) { r.Config.MinDiskSize = DefaultLimits.MaxDiskSize + 1 }, "JERBOA_PULL_MAX_DISK_SIZE"},
		"files beyond the default": {DefaultLimits, func(r *Recipe) {
			r.Blobs = append([]Blob{}, r.Blobs...)
			r.Blobs[0].Size = DefaultLimits.MaxBytes
		}, "JERBOA_PULL_MAX_BYTES"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := *f.r
			if c.edit != nil {
				c.edit(&r)
			}
			err := r.CheckLimits(c.limits)
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
		})
	}
}

func TestValidateRefusesBlobSizesThatOverflow(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	r := *f.r
	r.Blobs = append([]Blob{}, r.Blobs...)
	r.Blobs[0].Size = math.MaxInt64
	r.Blobs[1].Size = 1
	require.ErrorContains(t, r.Validate(), "add up")
}

// A recipe's run defaults reach the hypervisor's command line when the
// pulled image runs: they are checked like the rest of the recipe, and the
// ones official images carry stay valid.
func TestValidateChecksRunDefaults(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	for _, cfg := range []image.Config{
		{Memory: "256M", CPUs: 1},
		{Memory: "1G", CPUs: 2},
		{Memory: "512Mi", CPUs: 1, MinDiskSize: 1 << 30},
		{},
	} {
		r := *f.r
		r.Config = cfg
		require.NoError(t, r.Validate(), "%+v", cfg)
	}
	for name, cfg := range map[string]image.Config{
		"memory with options": {Memory: "1G,maxmem=64G", CPUs: 1},
		"memory too large":    {Memory: "4096T", CPUs: 1},
		"memory not a size":   {Memory: "lots", CPUs: 1},
		"negative CPUs":       {Memory: "256M", CPUs: -1},
		"too many CPUs":       {Memory: "256M", CPUs: 100000},
		"negative disk":       {Memory: "256M", CPUs: 1, MinDiskSize: -1},
		"disk too large":      {Memory: "256M", CPUs: 1, MinDiskSize: image.MaxMinDiskSize + 1},
	} {
		r := *f.r
		r.Config = cfg
		require.Error(t, r.Validate(), name)
		// And a pulled recipe carrying it does not parse.
		data, err := r.Encode()
		require.NoError(t, err)
		_, err = Parse(data)
		require.Error(t, err, name)
	}
}
