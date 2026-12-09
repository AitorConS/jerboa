// Package recipe defines image recipes: how to put an image's disk together
// byte-for-byte from content-addressed blobs.
//
// A registry distributes recipes and blobs instead of disks. A recipe lists
// its disk as chunks (see disk.go); the client fetches the chunks it lacks,
// puts them together and checks the disk against the recipe's digest, and
// never runs a tool on what it downloaded.
package recipe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/AitorConS/jerboa/internal/image"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/registry/cas"
)

// MediaType identifies a recipe document.
const MediaType = "application/vnd.jerboa.image.recipe.v1+json"

// SchemaVersion is the only recipe schema this package reads and writes.
const SchemaVersion = 1

// Recipe is everything needed to assemble one image disk.
type Recipe struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Platform      string          `json:"platform"`
	Architecture  string          `json:"architecture"`
	Layout        string          `json:"layout,omitempty"`
	Config        image.Config    `json:"config"`
	Packages      []pkg.Reference `json:"packages,omitempty"`
	Toolset       Toolset         `json:"toolset"`
	// Manifest lists the disk's chunks (see disk.go).
	Manifest   string `json:"manifest"`
	Blobs      []Blob `json:"blobs"`
	DiskDigest string `json:"diskDigest"`
	DiskSize   int64  `json:"diskSize"`
}

// Toolset is what a recipe of the C kernel named its mkfs with. A disk
// recipe names DiskToolset and the empty digest for both images.
type Toolset struct {
	Version string `json:"version"`
	Boot    string `json:"boot"`
	Kernel  string `json:"kernel"`
}

// Blob is one content-addressed input.
type Blob struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Encode returns the canonical encoding whose SHA-256 identifies the recipe.
func (r *Recipe) Encode() ([]byte, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("recipe: encode: %w", err)
	}
	return data, nil
}

// Digest returns "sha256:<hex>" of the canonical encoding.
func (r *Recipe) Digest() (string, error) {
	data, err := r.Encode()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return cas.Prefix + hex.EncodeToString(sum[:]), nil
}

// Parse decodes and validates a recipe. Only the canonical encoding is
// accepted, so a recipe's digest is the digest of the bytes that were read.
func Parse(data []byte) (*Recipe, error) {
	var r Recipe
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("recipe: parse: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	canonical, err := r.Encode()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, fmt.Errorf("recipe: not in canonical encoding")
	}
	return &r, nil
}

// ErrCKernel is the error of a recipe of an image built for the C kernel,
// which Jerboa no longer runs or assembles.
var ErrCKernel = errors.New("recipe: the image was built for the C kernel, which Jerboa no longer runs: rebuild it and push it again")

// Validate checks the recipe is complete and self-consistent: every chunk
// the manifest uses is listed exactly once, and nothing else is.
func (r *Recipe) Validate() error {
	if r.SchemaVersion != SchemaVersion || r.MediaType != MediaType {
		return fmt.Errorf("recipe: unsupported schema %d %q", r.SchemaVersion, r.MediaType)
	}
	if err := pkg.ValidatePlatform(r.Platform); err != nil {
		return fmt.Errorf("recipe: %w", err)
	}
	if r.Architecture != strings.TrimPrefix(r.Platform, "linux/") {
		return fmt.Errorf("recipe: architecture %q does not match platform %q", r.Architecture, r.Platform)
	}
	if _, ok := cas.ParseDigest(r.DiskDigest); !ok || r.DiskSize <= 0 {
		return fmt.Errorf("recipe: invalid disk digest or size")
	}
	// The run defaults reach the hypervisor's command line when the image
	// runs.
	if err := image.ValidateRunConfig(r.Config); err != nil {
		return fmt.Errorf("recipe: %w", err)
	}
	if err := pkg.ValidateReferences(r.Packages, r.Platform); err != nil {
		return fmt.Errorf("recipe: %w", err)
	}
	listed := map[string]bool{}
	var total int64
	for i, b := range r.Blobs {
		if _, ok := cas.ParseDigest(b.Digest); !ok || b.Size < 0 {
			return fmt.Errorf("recipe: invalid blob %q", b.Digest)
		}
		if b.Size > math.MaxInt64-total {
			return fmt.Errorf("recipe: blob sizes add up to more than can be counted")
		}
		total += b.Size
		if i > 0 && r.Blobs[i-1].Digest >= b.Digest {
			return fmt.Errorf("recipe: blobs must be sorted and unique")
		}
		listed[b.Digest] = true
	}
	if !r.IsDisk() {
		return ErrCKernel
	}
	return r.validateDisk(listed)
}

// Limits bounds what one recipe may make a pull download and assemble.
type Limits struct {
	// MaxBlobs is the number of files the recipe may list.
	MaxBlobs int
	// MaxBytes is the total size of those files.
	MaxBytes int64
	// MaxDiskSize is the size of the assembled disk, and of the disk a VM
	// of the image is given at least (Config.MinDiskSize).
	MaxDiskSize int64
}

// DefaultLimits are generous for any image: an application's files are one
// blob each, and a Node or Python application can hold tens of thousands.
var DefaultLimits = Limits{MaxBlobs: 100_000, MaxBytes: 64 << 30, MaxDiskSize: 64 << 30}

// BlobBytes returns the total size of the recipe's blobs. Validate has
// checked that it does not overflow.
func (r *Recipe) BlobBytes() int64 {
	var n int64
	for _, b := range r.Blobs {
		n += b.Size
	}
	return n
}

// CheckLimits refuses a recipe that exceeds l, naming the limit, so a
// registry cannot make a pull fill the disk or run without end. A zero
// field of l is no limit.
func (r *Recipe) CheckLimits(l Limits) error {
	if l.MaxBlobs > 0 && len(r.Blobs) > l.MaxBlobs {
		return fmt.Errorf("recipe: lists %d files, more than the %d a pull accepts (JERBOA_PULL_MAX_BLOBS)", len(r.Blobs), l.MaxBlobs)
	}
	if n := r.BlobBytes(); l.MaxBytes > 0 && n > l.MaxBytes {
		return fmt.Errorf("recipe: its files add up to %d bytes, more than the %d a pull accepts (JERBOA_PULL_MAX_BYTES)", n, l.MaxBytes)
	}
	if l.MaxDiskSize > 0 && r.DiskSize > l.MaxDiskSize {
		return fmt.Errorf("recipe: its disk is %d bytes, more than the %d a pull accepts (JERBOA_PULL_MAX_DISK_SIZE)", r.DiskSize, l.MaxDiskSize)
	}
	if l.MaxDiskSize > 0 && r.Config.MinDiskSize > l.MaxDiskSize {
		return fmt.Errorf("recipe: asks for a %d-byte VM disk, more than the %d a pull accepts (JERBOA_PULL_MAX_DISK_SIZE)", r.Config.MinDiskSize, l.MaxDiskSize)
	}
	return nil
}

// Recorder records builds as recipes in a blob store.
type Recorder struct {
	Store *cas.Store
}

// Record stores the chunks of a build's disk and the recipe that lists
// them, and returns the recipe's digest.
func (rec Recorder) Record(ctx context.Context, b image.BuildRecord) (string, error) {
	return rec.recordDisk(ctx, b)
}

// Load reads and validates the recipe stored under digest.
func Load(store *cas.Store, digest string) (*Recipe, error) {
	data, err := store.ReadBytes(digest)
	if err != nil {
		return nil, fmt.Errorf("recipe: %w", err)
	}
	return Parse(data)
}

// Assemble writes the recipe's disk to out from the chunks in store, and
// fails unless the result is exactly the recipe's disk. It never runs a tool.
func Assemble(ctx context.Context, r *Recipe, store *cas.Store, out string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	for _, b := range r.Blobs {
		if !store.Has(b.Digest) {
			return fmt.Errorf("recipe: blob %s is not in the store", b.Digest)
		}
	}
	return assembleDisk(ctx, r, store, out)
}
