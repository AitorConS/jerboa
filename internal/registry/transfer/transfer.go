// Package transfer pushes images to and pulls them from a registry as
// recipes and blobs, assembling pulled disks locally.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/imageindex"
	"github.com/AitorConS/jerboa/internal/registry/pack"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// MkfsFor returns the mkfs binary of a toolset version.
type MkfsFor func(ctx context.Context, version string) (string, error)

// PushOptions describe one push.
type PushOptions struct {
	Client *client.Client
	// Token is a push token for Ref's repository.
	Token  string
	Ref    naming.ImageReference
	Store  *cas.Store
	Recipe string
	Mkfs   MkfsFor
	// WorkDir holds the dry-run disk; empty means the system temp dir.
	WorkDir string
}

// pushInFlightBytes bounds the compressed bytes being uploaded at once: three
// packs of the usual size (pack.TargetSize), or one large pack alone.
const pushInFlightBytes = 3 * pack.TargetSize

// packUploader uploads packs concurrently. What is in flight is bounded in
// bytes, not in requests: a registry verifies each pack in memory, so a pack
// near the size limit travels alone.
type packUploader struct {
	group    *errgroup.Group
	ctx      context.Context
	cancel   context.CancelFunc
	inFlight *semaphore.Weighted
	put      func(context.Context, pack.Pack) error
}

func newPackUploader(ctx context.Context, put func(context.Context, pack.Pack) error) *packUploader {
	ctx, cancel := context.WithCancel(ctx)
	group, ctx := errgroup.WithContext(ctx)
	return &packUploader{group: group, ctx: ctx, cancel: cancel, inFlight: semaphore.NewWeighted(pushInFlightBytes), put: put}
}

// Add starts uploading packs, waiting while the bytes in flight are at their
// bound. It returns the error of an upload that already failed.
func (u *packUploader) Add(packs []pack.Pack) error {
	for _, p := range packs {
		weight := min(int64(len(p.Data)), pushInFlightBytes)
		if err := u.inFlight.Acquire(u.ctx, weight); err != nil {
			return u.Abandon(fmt.Errorf("push: %w", err))
		}
		u.group.Go(func() error {
			defer u.inFlight.Release(weight)
			return u.put(u.ctx, p)
		})
	}
	return nil
}

// Wait returns once every pack is uploaded, or the first error.
func (u *packUploader) Wait() error {
	defer u.cancel()
	return u.group.Wait() //nolint:wrapcheck // put wraps its own errors
}

// Abandon stops the uploads and returns the error of one that failed, which
// explains a canceled push better than err; otherwise err.
func (u *packUploader) Abandon(err error) error {
	u.cancel()
	if uerr := u.group.Wait(); uerr != nil && !errors.Is(uerr, context.Canceled) {
		return uerr //nolint:wrapcheck // put wraps its own errors
	}
	return err
}

// PushResult reports what a push uploaded.
type PushResult struct {
	Recipe        string `json:"recipe"`
	Blobs         int    `json:"blobs"`
	BlobsUploaded int    `json:"blobs_uploaded"`
	PacksUploaded int    `json:"packs_uploaded"`
	BytesUploaded int64  `json:"bytes_uploaded"`
}

// Push publishes a recipe and tags it. It first assembles the image from the
// recipe and the local blob store, so it never publishes a recipe that does
// not rebuild its disk, then uploads only the blobs the registry lacks.
func Push(ctx context.Context, o PushOptions) (PushResult, error) {
	res := PushResult{Recipe: o.Recipe}
	data, err := o.Store.ReadBytes(o.Recipe)
	if err != nil {
		return res, fmt.Errorf("push: recipe: %w", err)
	}
	r, err := recipe.Parse(data)
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	res.Blobs = len(r.Blobs)
	if err := dryRun(ctx, r, o.Store, o.Mkfs, o.WorkDir); err != nil {
		return res, err
	}

	digests := make([]string, len(r.Blobs))
	sizes := map[string]int64{}
	for i, b := range r.Blobs {
		digests[i] = b.Digest
		sizes[b.Digest] = b.Size
	}
	missing, err := o.Client.Missing(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, digests)
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	w, err := pack.NewWriter(zstd.SpeedBestCompression)
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	// Packs upload while the next ones are compressed.
	var mu sync.Mutex
	up := newPackUploader(ctx, func(ctx context.Context, p pack.Pack) error {
		if err := o.Client.PutPack(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, p); err != nil {
			return fmt.Errorf("push: pack: %w", err)
		}
		mu.Lock()
		defer mu.Unlock()
		res.PacksUploaded++
		res.BlobsUploaded += len(p.Entries)
		res.BytesUploaded += int64(len(p.Data))
		return nil
	})
	for _, d := range missing {
		// Upload only this recipe's blobs, whatever the registry asks for.
		if _, ok := sizes[d]; !ok {
			return res, up.Abandon(fmt.Errorf("push: the registry asked for blob %s, which this image does not use", d))
		}
		path, err := o.Store.Path(d)
		if err != nil {
			return res, up.Abandon(fmt.Errorf("push: %w", err))
		}
		if err := w.Add(pack.Blob{Digest: d, Size: sizes[d], Open: func() (io.ReadCloser, error) { return os.Open(path) }}); err != nil {
			return res, up.Abandon(fmt.Errorf("push: %w", err))
		}
		if err := up.Add(w.Take()); err != nil {
			return res, err
		}
	}
	if err := up.Add(w.Close()); err != nil {
		return res, err
	}
	// The recipe and the tag follow every pack: a tag never names a recipe
	// whose blobs are still on their way.
	if err := up.Wait(); err != nil {
		return res, err
	}
	if err := o.Client.PutRecipe(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, o.Recipe, data); err != nil {
		return res, fmt.Errorf("push: recipe: %w", err)
	}
	if err := o.Client.PutTag(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, o.Ref.Tag, o.Recipe); err != nil {
		return res, fmt.Errorf("push: tag: %w", err)
	}
	return res, nil
}

func dryRun(ctx context.Context, r *recipe.Recipe, store *cas.Store, mkfsFor MkfsFor, dir string) error {
	mkfs, err := mkfsOf(ctx, r, mkfsFor)
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	tmp, err := os.MkdirTemp(dir, "jerboa-push-*")
	if err != nil {
		return fmt.Errorf("push: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := recipe.Assemble(ctx, r, store, mkfs, filepath.Join(tmp, "disk.img")); err != nil {
		return fmt.Errorf("push: the recipe does not rebuild this image: %w", err)
	}
	return nil
}

// mkfsOf returns the mkfs that assembles r: the one of its toolset for a
// recipe of the C kernel, none for a disk recipe, which needs no tool.
func mkfsOf(ctx context.Context, r *recipe.Recipe, mkfsFor MkfsFor) (string, error) {
	if r.IsDisk() {
		return "", nil
	}
	if mkfsFor == nil {
		return "", fmt.Errorf("mkfs %s: this daemon has no kernel toolset", r.Toolset.Version)
	}
	mkfs, err := mkfsFor(ctx, r.Toolset.Version)
	if err != nil {
		return "", fmt.Errorf("mkfs %s: %w", r.Toolset.Version, err)
	}
	return mkfs, nil
}

// PullOptions describe one pull.
type PullOptions struct {
	Client *client.Client
	Ref    naming.ImageReference
	Store  *cas.Store
	Mkfs   MkfsFor
	// Out is where the assembled disk is written.
	Out string
	// Parallel bounds concurrent range requests; zero means 4.
	Parallel int
	// NoCount skips reporting the pull to the hub's counter.
	NoCount bool
	// Recipe is the recipe to pull under Ref's tag, when the caller already
	// resolved the tag, and checked the recipe's signatures: the pull fetches
	// that recipe, which the repository must hold, whatever the tag names
	// by now.
	Recipe string
	// Have reports whether the caller already holds, intact, the assembled
	// disk with this digest. When it does and the store lacks none of the
	// recipe's blobs, the pull assembles nothing (PullResult.AlreadyCached).
	Have func(diskDigest string) bool
	// Platform is the platform to pull, such as linux/arm64: a tag naming an
	// image index pulls that platform's recipe, and any other pull fails
	// unless its recipe is for it. Empty means the host's, for an index.
	Platform string
	// Limits bounds what the recipe may make the pull download and
	// assemble; the zero value means recipe.DefaultLimits.
	Limits recipe.Limits
}

// Environment variables that change the daemon's pull limits.
const (
	EnvPullMaxBlobs    = "JERBOA_PULL_MAX_BLOBS"
	EnvPullMaxBytes    = "JERBOA_PULL_MAX_BYTES"
	EnvPullMaxDiskSize = "JERBOA_PULL_MAX_DISK_SIZE"
)

// LimitsFromEnv returns recipe.DefaultLimits with what the environment, read
// through getenv, changes: JERBOA_PULL_MAX_BLOBS (a count),
// JERBOA_PULL_MAX_BYTES and JERBOA_PULL_MAX_DISK_SIZE (bytes, or with a k, m
// or g suffix such as 128G).
func LimitsFromEnv(getenv func(string) string) (recipe.Limits, error) {
	l := recipe.DefaultLimits
	if v := strings.TrimSpace(getenv(EnvPullMaxBlobs)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return l, fmt.Errorf("%s=%q: want a positive number of files", EnvPullMaxBlobs, v)
		}
		l.MaxBlobs = n
	}
	for _, e := range []struct {
		name string
		dst  *int64
	}{{EnvPullMaxBytes, &l.MaxBytes}, {EnvPullMaxDiskSize, &l.MaxDiskSize}} {
		if v := strings.TrimSpace(getenv(e.name)); v != "" {
			n, err := image.ParseDiskSize(v)
			if err != nil {
				return l, fmt.Errorf("%s=%q: want a size such as 128G", e.name, v)
			}
			*e.dst = n
		}
	}
	return l, nil
}

// freeSpace is statfsSpace, replaceable so tests can report a full disk.
var freeSpace = statfsSpace

// assembledDiskMargin is room counted for the filesystem's own metadata on
// top of the files mkfs writes into the disk.
const assembledDiskMargin = 64 << 20

// assembledDiskNeed is how much space the assembled disk can take: mkfs
// writes the recipe's files and the filesystem's metadata, and leaves the
// rest of the declared size unallocated where the filesystem holding out
// keeps files sparse. Counting the declared size would refuse a pull of a
// large, mostly empty disk that fits. A disk recipe writes its chunks and
// leaves its runs of zeros as holes, except on Windows, where a file
// extended to its size is not sparse and takes all of it.
func assembledDiskNeed(r *recipe.Recipe) int64 {
	if r.IsDisk() {
		if runtime.GOOS == "windows" {
			return r.DiskSize
		}
		return r.AssembledBytes()
	}
	content := r.BlobBytes()
	margin := max(int64(assembledDiskMargin), content/8)
	if content > r.DiskSize-margin {
		return r.DiskSize
	}
	return content + margin
}

// checkSpace refuses a pull whose missing blobs and assembled disk do not
// fit in the free space of the filesystems they are written to: the store's
// and the one holding out. Where the free space cannot be told, it lets the
// pull go ahead.
func checkSpace(store *cas.Store, missingBytes int64, out string, diskSize int64) error {
	type need struct {
		dir        string
		free, want int64
	}
	byFS := map[uint64]*need{}
	var order []uint64
	for _, w := range []struct {
		dir  string
		want int64
	}{{store.Root(), missingBytes}, {filepath.Dir(out), diskSize}} {
		free, fs, ok := freeSpace(w.dir)
		if !ok {
			continue
		}
		n := byFS[fs]
		if n == nil {
			n = &need{dir: w.dir, free: free}
			byFS[fs] = n
			order = append(order, fs)
		}
		n.want += w.want
	}
	for _, fs := range order {
		if n := byFS[fs]; n.want > n.free {
			return fmt.Errorf("pull: needs %d bytes on the filesystem of %s and %d are free: free some space (jerboa system prune) and pull again", n.want, n.dir, n.free)
		}
	}
	return nil
}

// PullResult reports what a pull fetched.
type PullResult struct {
	Recipe string `json:"recipe"`
	// Index is the image index the recipe was chosen from, if the tag named one.
	Index        string         `json:"index,omitempty"`
	Parsed       *recipe.Recipe `json:"-"`
	Blobs        int            `json:"blobs"`
	BlobsFetched int            `json:"blobs_fetched"`
	Requests     int            `json:"requests"`
	BytesFetched int64          `json:"bytes_fetched"`
	// AlreadyCached says nothing was fetched or assembled, and nothing is
	// at PullOptions.Out: the caller holds the recipe's disk
	// (PullOptions.Have) and the store every blob.
	AlreadyCached bool `json:"-"`
	// Repaired counts blobs the store held damaged, fetched again by this pull.
	Repaired int `json:"repaired,omitempty"`
}

// maxRangeGap merges frames of a pack closer than this into one request.
const maxRangeGap = 64 << 10

// Pull fetches a recipe and the blobs the local store lacks, verifying each
// one, then assembles the disk at o.Out and verifies it against the recipe.
func Pull(ctx context.Context, o PullOptions) (PullResult, error) {
	var res PullResult
	d, err := o.Client.Discover(ctx)
	if err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}
	digest := o.Ref.Digest
	if o.Recipe != "" {
		if digest != "" && digest != o.Recipe {
			return res, fmt.Errorf("pull: %s does not name recipe %s", o.Ref, o.Recipe)
		}
		digest = o.Recipe
	}
	if digest == "" {
		tag, err := o.Client.Tag(ctx, d.CDN, o.Ref.Namespace, o.Ref.Repository, o.Ref.Tag)
		if err != nil {
			return res, fmt.Errorf("pull: %w", err)
		}
		digest = tag.Recipe
		if tag.Index != "" {
			if digest, err = chooseFromIndex(ctx, o, d.CDN, tag.Index); err != nil {
				return res, fmt.Errorf("pull: %s: %w", o.Ref, err)
			}
			res.Index = tag.Index
		}
	} else if err := o.Client.HasRecipe(ctx, d.CDN, o.Ref.Namespace, o.Ref.Repository, digest); err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}
	data, err := o.Client.Recipe(ctx, d.CDN, digest)
	if err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}
	r, err := recipe.Parse(data)
	if err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}
	if o.Platform != "" && r.Platform != o.Platform {
		return res, fmt.Errorf("pull: %s is an image for %s, not %s", o.Ref, r.Platform, o.Platform)
	}
	// Before anything else is downloaded: the registry decides how much the
	// recipe asks for.
	limits := o.Limits
	if limits == (recipe.Limits{}) {
		limits = recipe.DefaultLimits
	}
	if err := r.CheckLimits(limits); err != nil {
		return res, fmt.Errorf("pull: %s: %w", o.Ref, err)
	}
	res.Recipe, res.Parsed, res.Blobs = digest, r, len(r.Blobs)
	if _, err := o.Store.PutBytes(data); err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}

	sizes := map[string]int64{}
	var missing []string
	var missingBytes int64
	for _, b := range r.Blobs {
		sizes[b.Digest] = b.Size
		if !o.Store.Has(b.Digest) {
			missing = append(missing, b.Digest)
			missingBytes += b.Size
		}
	}
	// Nothing to fetch and the disk already assembled: the recipe, checked
	// against its digest, names that disk, so building it again would only
	// reproduce it. Not counted as a pull either: nothing was downloaded.
	if len(missing) == 0 && o.Have != nil && o.Have(r.DiskDigest) {
		res.AlreadyCached = true
		return res, nil
	}
	if err := checkSpace(o.Store, missingBytes, o.Out, assembledDiskNeed(r)); err != nil {
		return res, err
	}
	if len(missing) > 0 {
		if err := fetch(ctx, o, d.CDN, digest, missing, sizes, &res); err != nil {
			return res, err
		}
	}
	mkfs, err := mkfsOf(ctx, r, o.Mkfs)
	if err != nil {
		return res, fmt.Errorf("pull: %w", err)
	}
	if err := recipe.Assemble(ctx, r, o.Store, mkfs, o.Out); err != nil {
		// The blobs just downloaded were checked as they arrived; the ones
		// already in the store were only looked up by name. If one of those
		// went bad on disk, fetch it again and assemble once more, instead
		// of failing every pull of the image until the file is removed by
		// hand. Checking them costs a hash of each, so it is done only here.
		damaged, derr := discardDamaged(o.Store, r)
		if derr != nil {
			return res, fmt.Errorf("pull: %w (and checking the stored blobs failed: %w)", err, derr)
		}
		if len(damaged) == 0 {
			return res, fmt.Errorf("pull: %w", err)
		}
		if ferr := fetch(ctx, o, d.CDN, digest, damaged, sizes, &res); ferr != nil {
			return res, ferr
		}
		if err := recipe.Assemble(ctx, r, o.Store, mkfs, o.Out); err != nil {
			return res, fmt.Errorf("pull: %w", err)
		}
		res.Repaired = len(damaged)
	}
	// The hub's pull counter: best effort, bounded, never fails the pull.
	if !o.NoCount {
		countCtx, cancel := context.WithTimeout(ctx, countPullTimeout)
		_ = o.Client.CountPull(countCtx, o.Ref.Namespace, o.Ref.Repository)
		cancel()
	}
	return res, nil
}

// chooseFromIndex reads and checks an image index, and returns the recipe
// for the platform asked for, or the host's.
func chooseFromIndex(ctx context.Context, o PullOptions, cdn, digest string) (string, error) {
	data, err := o.Client.Index(ctx, cdn, digest)
	if err != nil {
		return "", err
	}
	ix, err := imageindex.Parse(data)
	if err != nil {
		return "", err
	}
	recipeDigest, _, err := ix.Choose(o.Platform)
	return recipeDigest, err
}

// IndexOptions describe composing an image index from images already pushed.
type IndexOptions struct {
	Client *client.Client
	// Token is a push token for Ref's repository.
	Token string
	// Ref is the tag the index is pushed as.
	Ref naming.ImageReference
	// Sources are the images it lists, by tag or digest, on Ref's registry:
	// one per platform.
	Sources []naming.ImageReference
}

// IndexResult reports a composed index.
type IndexResult struct {
	Index     string             `json:"index"`
	Manifests []imageindex.Entry `json:"manifests"`
}

// PushIndex composes an image index of the sources' recipes, each one's
// platform read from its recipe, uploads it to Ref's repository and tags it.
// The registry must support indexes (client.FeatureIndex).
func PushIndex(ctx context.Context, o IndexOptions) (IndexResult, error) {
	var res IndexResult
	d, err := o.Client.Discover(ctx)
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	if !d.Supports(client.FeatureIndex) {
		return res, fmt.Errorf("push: %s does not support image indexes", o.Ref.Registry)
	}
	seen := map[string]naming.ImageReference{}
	entries := make([]imageindex.Entry, 0, len(o.Sources))
	for _, src := range o.Sources {
		if src.Registry != o.Ref.Registry {
			return res, fmt.Errorf("push: %s is on another registry than %s", src, o.Ref)
		}
		digest := src.Digest
		if digest == "" {
			tag, err := o.Client.Tag(ctx, d.CDN, src.Namespace, src.Repository, src.Tag)
			if err != nil {
				return res, fmt.Errorf("push: %w", err)
			}
			if tag.Index != "" {
				return res, fmt.Errorf("push: %s is an image index; name each platform's image", src)
			}
			digest = tag.Recipe
		} else if err := o.Client.HasRecipe(ctx, d.CDN, src.Namespace, src.Repository, digest); err != nil {
			return res, fmt.Errorf("push: %w", err)
		}
		data, err := o.Client.Recipe(ctx, d.CDN, digest)
		if err != nil {
			return res, fmt.Errorf("push: %w", err)
		}
		r, err := recipe.Parse(data)
		if err != nil {
			return res, fmt.Errorf("push: %s: %w", src, err)
		}
		if prev, ok := seen[r.Platform]; ok {
			return res, fmt.Errorf("push: %s and %s are both images for %s", prev, src, r.Platform)
		}
		seen[r.Platform] = src
		entries = append(entries, imageindex.Entry{Digest: digest, Platform: r.Platform})
	}
	ix, err := imageindex.New(entries)
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	digest, data, err := ix.Digest()
	if err != nil {
		return res, fmt.Errorf("push: %w", err)
	}
	if err := o.Client.PutIndex(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, digest, data); err != nil {
		return res, fmt.Errorf("push: index: %w", err)
	}
	if err := o.Client.PutTagIndex(ctx, o.Token, o.Ref.Namespace, o.Ref.Repository, o.Ref.Tag, digest); err != nil {
		return res, fmt.Errorf("push: tag: %w", err)
	}
	return IndexResult{Index: digest, Manifests: ix.Manifests}, nil
}

// DoNotTrack reports whether the environment asks not to report pulls, by the
// DO_NOT_TRACK convention: any value but empty, "0" or "false".
func DoNotTrack() bool {
	v := strings.TrimSpace(os.Getenv("DO_NOT_TRACK"))
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

// countPullTimeout bounds how long a pull waits to report itself.
const countPullTimeout = 2 * time.Second

func fetch(ctx context.Context, o PullOptions, cdn, digest string, missing []string, sizes map[string]int64, res *PullResult) error {
	locs, err := o.Client.Locations(ctx, cdn, digest)
	if err != nil {
		return fmt.Errorf("pull: %w", err)
	}
	want := map[string]pack.Location{}
	for _, d := range missing {
		l, ok := locs[d]
		if !ok {
			return fmt.Errorf("pull: the registry does not say where blob %s is", d)
		}
		if err := l.Validate(); err != nil {
			return fmt.Errorf("pull: blob %s: %w", d, err)
		}
		want[d] = l
	}
	ranges := pack.PlanRanges(want, sizes, maxRangeGap)
	parallel := o.Parallel
	if parallel <= 0 {
		parallel = 4
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, parallel)
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	for _, rg := range ranges {
		wg.Add(1)
		sem <- struct{}{}
		go func(rg pack.Range) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					fail(fmt.Errorf("pull: pack %s: %v", rg.Pack, r))
				}
			}()
			data, err := o.Client.ReadRange(ctx, cdn, rg.Pack, rg.Offset, rg.Length)
			if err != nil {
				fail(fmt.Errorf("pull: %w", err))
				return
			}
			for _, e := range rg.Entries {
				start := e.Offset - rg.Offset
				if start < 0 || e.Length <= 0 || start > int64(len(data))-e.Length {
					fail(fmt.Errorf("pull: blob %s is outside the range read", e.Digest))
					return
				}
				// Decompress straight into the store: a blob's size comes
				// from the recipe, so it is never held in memory.
				frame := data[start : start+e.Length]
				got, err := o.Store.PutStream(e.Digest, func(w io.Writer) error { return pack.CopyBlob(w, frame, e) })
				if err != nil {
					fail(fmt.Errorf("pull: store blob %s: %w", e.Digest, err))
					return
				}
				if got != e.Digest {
					fail(fmt.Errorf("pull: stored blob %s as %s", e.Digest, got))
					return
				}
			}
			mu.Lock()
			res.Requests++
			res.BlobsFetched += len(rg.Entries)
			res.BytesFetched += rg.Length
			mu.Unlock()
		}(rg)
	}
	wg.Wait()
	return firstErr
}

// discardDamaged removes the recipe's blobs that no longer match their
// digests and returns them, for the caller to fetch again.
func discardDamaged(store *cas.Store, r *recipe.Recipe) ([]string, error) {
	var damaged []string
	for _, b := range r.Blobs {
		gone, err := store.DiscardDamaged(b.Digest)
		if err != nil {
			return damaged, fmt.Errorf("check blob: %w", err)
		}
		if gone {
			damaged = append(damaged, b.Digest)
		}
	}
	return damaged, nil
}
