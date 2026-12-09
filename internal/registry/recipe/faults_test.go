package recipe

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A recipe is the only description of an image a registry hands out, and its
// blobs sit on a disk that can fail. These tests damage the recipe and hold
// the package to its promise: a damaged recipe is never assembled. What
// damaged chunks do to an assembly is TestFaults_DiskAssemblyLeavesNoDisk.

// The recipe itself damaged in the store: Load refuses it, whatever the
// damage, instead of assembling from a description that is not the image's.
func TestFaults_LoadOfADamagedRecipe(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	digest, err := f.r.Digest()
	require.NoError(t, err)
	p, err := f.store.Path(digest)
	require.NoError(t, err)
	whole, err := os.ReadFile(p)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(p, 0o644))
	for cut := 0; cut < len(whole); cut += max(1, len(whole)/97) {
		require.NoError(t, os.WriteFile(p, whole[:cut], 0o644))
		_, err := Load(f.store, digest)
		require.Error(t, err, "a recipe cut at byte %d loaded", cut)
	}
	for i := 0; i < len(whole); i += max(1, len(whole)/211) {
		damaged := bytes.Clone(whole)
		damaged[i] ^= 0x02
		require.NoError(t, os.WriteFile(p, damaged, 0o644))
		_, err := Load(f.store, digest)
		require.Error(t, err, "a recipe with byte %d changed loaded", i)
	}
	require.NoError(t, os.Remove(p))
	_, err = Load(f.store, digest)
	require.ErrorIs(t, err, cas.ErrNotFound)
	_, err = Load(f.store, "sha256:../../x")
	require.Error(t, err)
}

// A recipe that is valid JSON and well formed, and still not a recipe a
// client may assemble: each field a hostile registry could set.
func TestFaults_ParseRefusesHostileRecipes(t *testing.T) {
	f := recordDiskOf(t, sampleDisk())
	encode := func(change func(r *Recipe)) []byte {
		c := *f.r
		c.Blobs = append([]Blob(nil), f.r.Blobs...)
		change(&c)
		data, err := json.Marshal(&c)
		require.NoError(t, err)
		return data
	}
	whole := encode(func(*Recipe) {})
	_, err := Parse(whole)
	require.NoError(t, err)

	cases := map[string][]byte{
		"empty":                   nil,
		"null":                    []byte("null"),
		"an array":                []byte("[]"),
		"empty object":            []byte("{}"),
		"truncated":               whole[:len(whole)/2],
		"two recipes":             append(bytes.Clone(whole), whole...),
		"trailing newline":        append(bytes.Clone(whole), '\n'),
		"unknown field":           []byte(strings.Replace(string(whole), `{"schemaVersion":1,`, `{"schemaVersion":1,"postinstall":"curl|sh",`, 1)),
		"duplicate field":         []byte(strings.Replace(string(whole), `{"schemaVersion":1,`, `{"schemaVersion":1,"schemaVersion":1,`, 1)),
		"future schema":           encode(func(r *Recipe) { r.SchemaVersion = 2 }),
		"another media type":      encode(func(r *Recipe) { r.MediaType = "application/vnd.oci.image.manifest.v1+json" }),
		"unknown platform":        encode(func(r *Recipe) { r.Platform, r.Architecture = "windows/amd64", "amd64" }),
		"platform as a path":      encode(func(r *Recipe) { r.Platform = "linux/../../etc" }),
		"unknown layout":          encode(func(r *Recipe) { r.Layout = "raw" }),
		"toolset as a path":       encode(func(r *Recipe) { r.Toolset.Version = "v0.2.3/../../../bin" }),
		"the C kernel's toolset":  encode(func(r *Recipe) { r.Toolset.Version = "v0.2.3" }),
		"no disk digest":          encode(func(r *Recipe) { r.DiskDigest = "" }),
		"disk digest as a path":   encode(func(r *Recipe) { r.DiskDigest = "sha256:../../../../etc/shadow" }),
		"zero disk size":          encode(func(r *Recipe) { r.DiskSize = 0 }),
		"negative disk size":      encode(func(r *Recipe) { r.DiskSize = -1 }),
		"negative blob size":      encode(func(r *Recipe) { r.Blobs[0].Size = -1 }),
		"blob digest as a path":   encode(func(r *Recipe) { r.Blobs[0].Digest = "sha256:../../../../etc/shadow" }),
		"blob listed twice":       encode(func(r *Recipe) { r.Blobs = append(r.Blobs[:1], r.Blobs...) }),
		"no blobs":                encode(func(r *Recipe) { r.Blobs = nil }),
		"boot not a blob":         encode(func(r *Recipe) { r.Toolset.Boot = "/boot/vmlinuz" }),
		"kernel not empty":        encode(func(r *Recipe) { r.Toolset.Kernel = "sha256:" + strings.Repeat("e", 64) }),
		"manifest reads the host": encode(func(r *Recipe) { r.Manifest = `(children:(passwd:(contents:(host:"/etc/passwd"))))` }),
		"manifest unbalanced":     encode(func(r *Recipe) { r.Manifest = r.Manifest[:len(r.Manifest)-1] }),
		"manifest empty":          encode(func(r *Recipe) { r.Manifest = "" }),
		"manifest with a NUL":     encode(func(r *Recipe) { r.Manifest = strings.Replace(r.Manifest, "{", "{\x00", 1) }),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			r, err := Parse(data)
			require.Error(t, err)
			assert.Nil(t, r)
		})
	}
}

// Recording a build whose disk is gone stores no recipe.
func TestFaults_RecordWithMissingInputs(t *testing.T) {
	dir := t.TempDir()
	store, err := cas.New(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	rec := Recorder{Store: store}
	ctx := context.Background()
	m := image.Manifest{
		SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
		Platform: "linux/amd64", Architecture: "amd64", Config: image.Config{Memory: "256M", CPUs: 1},
		DiskDigest: "sha256:" + strings.Repeat("a", 64), DiskSize: 4,
	}

	_, err = rec.Record(ctx, image.BuildRecord{})
	require.ErrorContains(t, err, "no disk")
	_, err = rec.Record(ctx, image.BuildRecord{Manifest: m, DiskPath: filepath.Join(dir, "absent")})
	require.Error(t, err)
	entries, err := os.ReadDir(store.Root())
	require.NoError(t, err)
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(store.Root(), e.Name()))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "schemaVersion", "a recipe was stored for a build that could not be recorded")
	}
}

func FuzzParse(f *testing.F) {
	seed, err := validDisk().Encode()
	require.NoError(f, err)
	_, err = Parse(seed)
	require.NoError(f, err, "the seed recipe must be valid")
	f.Add(seed)
	f.Add(seed[:len(seed)/2])
	f.Add([]byte(strings.Replace(string(seed), `"jerboa-disk/1"`, `"v0.2.3"`, 1)))
	f.Add([]byte(strings.Replace(string(seed), `"diskSize":3145828`, `"diskSize":-1`, 1)))
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := Parse(data)
		if err != nil {
			require.Nil(t, r)
			return
		}
		// What parses is canonical (its digest is the digest of the bytes
		// read), valid, and a disk recipe: FuzzParseDisk checks its chunks.
		again, err := r.Encode()
		require.NoError(t, err)
		require.Equal(t, data, again)
		require.NoError(t, r.Validate())
		require.True(t, r.IsDisk())
	})
}
