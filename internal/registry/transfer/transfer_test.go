package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/diskclone"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/client"
	"github.com/AitorConS/jerboa/internal/registry/pack"
	"github.com/AitorConS/jerboa/internal/registry/recipe"
	"github.com/AitorConS/jerboa/internal/registry/registrytest"
	"github.com/stretchr/testify/require"
)

type env struct {
	dir string
	reg *registrytest.Server
	cl  *client.Client
}

func newEnv(t *testing.T) *env {
	t.Helper()
	reg := registrytest.New()
	t.Cleanup(reg.Close)
	return &env{dir: t.TempDir(), reg: reg, cl: client.New(reg.Host())}
}

// build builds an image whose lib file holds lib, recording its recipe in store.
func (e *env) build(t *testing.T, store *cas.Store, lib string) string {
	t.Helper()
	return e.buildFor(t, store, lib, "linux/amd64")
}

// buildFor records the disk of an image for a platform: three chunks every
// version shares, a run of zeros, and a last chunk that holds lib.
func (e *env) buildFor(t *testing.T, store *cas.Store, lib, platform string) string {
	t.Helper()
	data := slices.Concat(chunkOf(7), chunkOf(8), chunkOf(9), make([]byte, recipe.ChunkSize), []byte(lib))
	disk := filepath.Join(t.TempDir(), "disk.img")
	require.NoError(t, os.WriteFile(disk, data, 0o644))
	digest, err := diskclone.HashFile(disk)
	require.NoError(t, err)
	d, err := recipe.Recorder{Store: store}.Record(context.Background(), image.BuildRecord{
		Manifest: image.Manifest{
			SchemaVersion: image.SchemaKernel, Kernel: image.KernelJerboa,
			Platform: platform, Architecture: strings.TrimPrefix(platform, "linux/"),
			Config:     image.Config{Memory: "256M", CPUs: 1},
			DiskDigest: digest, DiskSize: int64(len(data)),
		},
		DiskPath: disk,
	})
	require.NoError(t, err)
	return d
}

func (e *env) ref(t *testing.T, tag string) naming.ImageReference {
	t.Helper()
	r, err := naming.ParseImageReference(e.reg.Host() + "/alice/web:" + tag)
	require.NoError(t, err)
	return r
}

func newStore(t *testing.T) *cas.Store {
	t.Helper()
	s, err := cas.New(t.TempDir())
	require.NoError(t, err)
	return s
}

func TestPushPullRoundTripAndDeduplication(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)

	v1 := e.build(t, local, "version 1")
	res, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)
	require.Equal(t, res.Blobs, res.BlobsUploaded)

	// A second app version only uploads the file that changed.
	v2 := e.build(t, local, "version 2")
	res, err = Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v2"), Store: local, Recipe: v2})
	require.NoError(t, err)
	require.Equal(t, 1, res.BlobsUploaded)

	// A machine with an empty store pulls v1, then v2 fetches one blob.
	remote := newStore(t)
	out := filepath.Join(t.TempDir(), "disk.img")
	pulled, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: out})
	require.NoError(t, err)
	require.Equal(t, v1, pulled.Recipe)
	require.Equal(t, pulled.Blobs, pulled.BlobsFetched)
	require.LessOrEqual(t, pulled.Requests, 2)
	pulled, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v2"), Store: remote, Out: out})
	require.NoError(t, err)
	require.Equal(t, 1, pulled.BlobsFetched)

	// Pulling by digest skips the tag.
	byDigest := e.ref(t, "v1")
	byDigest.Digest = v1
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: byDigest, Store: remote, Out: out})
	require.NoError(t, err)

	// Every successful pull reports itself to the hub's counter.
	require.Equal(t, 3, e.reg.Pulls(byDigest.Namespace, byDigest.Repository))
}

func TestPullRejectsCorruptPack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)
	for _, key := range e.reg.Packs() {
		e.reg.Corrupt(key, 40)
	}
	remote := newStore(t)
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: filepath.Join(t.TempDir(), "d")})
	require.Error(t, err)
	r, err := recipe.Load(remote, v1)
	require.NoError(t, err)
	stored := 0
	for _, b := range r.Blobs {
		if remote.Has(b.Digest) {
			stored++
		}
	}
	require.Less(t, stored, len(r.Blobs), "corrupt blobs must not be stored")
	require.Zero(t, e.reg.Pulls("alice", "web"), "a failed pull is not counted")
}

func TestPushRefusesRecipeThatDoesNotRebuild(t *testing.T) {
	e := newEnv(t)
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	r, err := recipe.Load(local, v1)
	require.NoError(t, err)
	p, _ := local.Path(r.Blobs[0].Digest)
	require.NoError(t, os.Chmod(p, 0o644))
	require.NoError(t, os.WriteFile(p, []byte("not the chunk"), 0o644))
	_, err = Push(context.Background(), PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.ErrorContains(t, err, "does not rebuild")
	require.Empty(t, e.reg.Packs())
}

func TestPullRejectsHostileLocations(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)
	key := "locations/" + strings.TrimPrefix(v1, "sha256:") + ".json"
	data, ok := e.reg.Object(key)
	require.True(t, ok)
	var locs struct {
		Blobs map[string]pack.Location `json:"blobs"`
	}
	require.NoError(t, json.Unmarshal(data, &locs))

	for name, mutate := range map[string]func(l *pack.Location){
		"negative length": func(l *pack.Location) { l.Length = -1000 },
		"negative offset": func(l *pack.Location) { l.Offset = -1 },
		"huge length":     func(l *pack.Location) { l.Length = 1 << 40 },
		"bad pack":        func(l *pack.Location) { l.Pack = "../x" },
	} {
		t.Run(name, func(t *testing.T) {
			hostile := map[string]pack.Location{}
			for d, l := range locs.Blobs {
				mutate(&l)
				hostile[d] = l
			}
			b, err := json.Marshal(map[string]any{"blobs": hostile})
			require.NoError(t, err)
			e.reg.SetObject(key, b)
			_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: newStore(t), Out: filepath.Join(t.TempDir(), "d")})
			require.ErrorContains(t, err, "pack: ")
		})
	}
}

func TestPushUploadsOnlyTheRecipesBlobs(t *testing.T) {
	e := newEnv(t)
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	other, err := local.PutBytes([]byte("a blob of another image"))
	require.NoError(t, err)

	uploaded := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/blobs/missing"):
			_ = json.NewEncoder(w).Encode(map[string][]string{"missing": {other}})
		case strings.Contains(r.URL.Path, "/packs/"):
			uploaded = true
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()
	ref, err := naming.ParseImageReference(strings.TrimPrefix(srv.URL, "http://") + "/alice/web:v1")
	require.NoError(t, err)
	_, err = Push(context.Background(), PushOptions{Client: client.New(ref.Registry), Token: "t", Ref: ref, Store: local, Recipe: v1})
	require.ErrorContains(t, err, "does not use")
	require.False(t, uploaded)
}

func TestPullByDigestNeedsTheRepositorysRecipe(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)

	other, err := naming.ParseImageReference(e.reg.Host() + "/bob/official@" + v1)
	require.NoError(t, err)
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: other, Store: newStore(t), Out: filepath.Join(t.TempDir(), "d")})
	require.ErrorContains(t, err, "is not in bob/official")
}

func TestPullOfAResolvedRecipeIgnoresWhereTheTagMoved(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	v2 := e.build(t, local, "version 2")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "latest"), Store: local, Recipe: v1})
	require.NoError(t, err)
	// The tag moves after the caller resolved (and verified) v1.
	_, err = Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "latest"), Store: local, Recipe: v2})
	require.NoError(t, err)

	res, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "latest"), Recipe: v1, Store: newStore(t), Out: filepath.Join(t.TempDir(), "d")})
	require.NoError(t, err)
	require.Equal(t, v1, res.Recipe)

	// A recipe the repository does not hold is refused, as a pull by digest is.
	other, err := naming.ParseImageReference(e.reg.Host() + "/bob/official:latest")
	require.NoError(t, err)
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: other, Recipe: v1, Store: newStore(t), Out: filepath.Join(t.TempDir(), "d")})
	require.ErrorContains(t, err, "is not in bob/official")

	// A digest reference and a different recipe contradict each other.
	byDigest, err := naming.ParseImageReference(e.reg.Host() + "/alice/web@" + v2)
	require.NoError(t, err)
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: byDigest, Recipe: v1, Store: newStore(t), Out: filepath.Join(t.TempDir(), "d")})
	require.ErrorContains(t, err, "does not name recipe")
}

func TestPullOfADiskAlreadyHeldAssemblesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)

	remote := newStore(t)
	out := filepath.Join(t.TempDir(), "d")
	first, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: out, Have: func(string) bool { return false }})
	require.NoError(t, err)
	require.False(t, first.AlreadyCached)
	require.Equal(t, 1, e.reg.Pulls("alice", "web"))

	// The caller holds the disk and the store every blob: no assembly, no
	// count.
	var asked string
	again, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: filepath.Join(t.TempDir(), "d"),
		Have: func(d string) bool { asked = d; return true }})
	require.NoError(t, err)
	require.True(t, again.AlreadyCached)
	require.Equal(t, first.Parsed.DiskDigest, asked)
	require.Equal(t, v1, again.Recipe)
	require.Equal(t, 1, e.reg.Pulls("alice", "web"))

	// A store that lacks a blob fetches it and assembles, whatever the caller holds.
	fresh, err := Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: newStore(t), Out: filepath.Join(t.TempDir(), "d"),
		Have: func(string) bool { return true }})
	require.NoError(t, err)
	require.False(t, fresh.AlreadyCached)
	require.NotZero(t, fresh.BlobsFetched)
}

func TestPullNoCountSkipsTheCounter(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: newStore(t), Out: filepath.Join(t.TempDir(), "d"), NoCount: true})
	require.NoError(t, err)
	require.Zero(t, e.reg.Pulls("alice", "web"))
}

func TestDoNotTrack(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "false": false, "1": true, "true": true} {
		t.Setenv("DO_NOT_TRACK", v)
		require.Equal(t, want, DoNotTrack(), v)
	}
}

func TestIndexPullsEachPlatform(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	amd := e.buildFor(t, local, "lib", "linux/amd64")
	arm := e.buildFor(t, local, "lib", "linux/arm64")
	for tag, r := range map[string]string{"v1-amd64": amd, "v1-arm64": arm} {
		_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, tag), Store: local, Recipe: r, WorkDir: e.dir})
		require.NoError(t, err)
	}
	armDigest, err := naming.ParseImageReference(e.reg.Host() + "/alice/web@" + arm)
	require.NoError(t, err)
	res, err := PushIndex(ctx, IndexOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Sources: []naming.ImageReference{armDigest, e.ref(t, "v1-amd64")}})
	require.NoError(t, err)
	require.Equal(t, []string{amd, arm}, []string{res.Manifests[0].Digest, res.Manifests[1].Digest})
	tag, ok := e.reg.Object("tags/alice/web/v1")
	require.True(t, ok)
	require.JSONEq(t, `{"recipe":"`+amd+`","index":"`+res.Index+`"}`, string(tag))

	pull := func(platform string) (PullResult, error) {
		return Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: newStore(t), Out: filepath.Join(t.TempDir(), "disk"), NoCount: true, Platform: platform})
	}
	for platform, want := range map[string]string{"linux/amd64": amd, "linux/arm64": arm} {
		got, err := pull(platform)
		require.NoError(t, err)
		require.Equal(t, want, got.Recipe)
		require.Equal(t, res.Index, got.Index)
		require.Equal(t, platform, got.Parsed.Platform)
	}
	// Without --platform, the host's.
	got, err := pull("")
	require.NoError(t, err)
	require.Equal(t, "linux/"+runtime.GOARCH, got.Parsed.Platform)

	// A tag of one recipe pulls only for its platform.
	_, err = Pull(ctx, PullOptions{Client: e.cl, Ref: e.ref(t, "v1-amd64"), Store: newStore(t), Out: filepath.Join(t.TempDir(), "disk"), NoCount: true, Platform: "linux/arm64"})
	require.ErrorContains(t, err, "is an image for linux/amd64, not linux/arm64")
}

func TestPushIndexRefusesWhatCannotBeIndexed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	local := newStore(t)
	amd := e.buildFor(t, local, "lib", "linux/amd64")
	other := e.buildFor(t, local, "other", "linux/amd64")
	for tag, r := range map[string]string{"a": amd, "b": other} {
		_, err := Push(ctx, PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, tag), Store: local, Recipe: r, WorkDir: e.dir})
		require.NoError(t, err)
	}
	index := func(sources ...naming.ImageReference) error {
		_, err := PushIndex(ctx, IndexOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "multi"), Sources: sources})
		return err
	}
	require.ErrorContains(t, index(e.ref(t, "a"), e.ref(t, "b")), "are both images for linux/amd64")
	require.NoError(t, index(e.ref(t, "a")))
	require.ErrorContains(t, index(e.ref(t, "multi")), "is an image index")
	elsewhere, err := naming.ParseImageReference("registry.example/alice/web:a")
	require.NoError(t, err)
	require.ErrorContains(t, index(elsewhere), "another registry")

	// A registry that does not advertise indexes.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"api": 1, "cdn": "https://cdn.invalid"})
	}))
	defer old.Close()
	ref, err := naming.ParseImageReference(strings.TrimPrefix(old.URL, "http://") + "/alice/web:multi")
	require.NoError(t, err)
	_, err = PushIndex(ctx, IndexOptions{Client: client.New(ref.Registry), Token: "t", Ref: ref, Sources: []naming.ImageReference{ref}})
	require.ErrorContains(t, err, "does not support image indexes")
}

// pushV1 pushes a one-version image and returns its recipe.
func pushV1(t *testing.T, e *env) *recipe.Recipe {
	t.Helper()
	local := newStore(t)
	v1 := e.build(t, local, "version 1")
	_, err := Push(context.Background(), PushOptions{Client: e.cl, Token: "t", Ref: e.ref(t, "v1"), Store: local, Recipe: v1})
	require.NoError(t, err)
	r, err := recipe.Load(local, v1)
	require.NoError(t, err)
	return r
}

// requireNothingFetched checks a refused pull stored none of r's blobs and
// assembled no disk.
func requireNothingFetched(t *testing.T, store *cas.Store, r *recipe.Recipe, out string) {
	t.Helper()
	for _, b := range r.Blobs {
		require.False(t, store.Has(b.Digest), "blob %s was fetched", b.Digest)
	}
	require.NoFileExists(t, out)
}

func TestPullRefusesARecipeBeyondItsLimits(t *testing.T) {
	e := newEnv(t)
	r := pushV1(t, e)
	cases := map[string]struct {
		limits recipe.Limits
		want   string
	}{
		"files":     {recipe.Limits{MaxBlobs: len(r.Blobs) - 1}, EnvPullMaxBlobs},
		"bytes":     {recipe.Limits{MaxBytes: r.BlobBytes() - 1}, EnvPullMaxBytes},
		"disk size": {recipe.Limits{MaxDiskSize: r.DiskSize - 1}, EnvPullMaxDiskSize},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			remote := newStore(t)
			out := filepath.Join(t.TempDir(), "disk.img")
			_, err := Pull(context.Background(), PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: out, Limits: c.limits})
			require.Error(t, err)
			require.Contains(t, err.Error(), c.want)
			requireNothingFetched(t, remote, r, out)
		})
	}
	// Within the limits it pulls.
	remote := newStore(t)
	_, err := Pull(context.Background(), PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote,
		Out: filepath.Join(t.TempDir(), "disk.img"), Limits: recipe.Limits{MaxBlobs: len(r.Blobs), MaxBytes: r.BlobBytes(), MaxDiskSize: r.DiskSize}})
	require.NoError(t, err)
}

func TestPullRefusesWhatDoesNotFitOnDisk(t *testing.T) {
	e := newEnv(t)
	r := pushV1(t, e)
	remote := newStore(t)
	out := filepath.Join(t.TempDir(), "disk.img")

	var need int64
	for _, b := range r.Blobs {
		need += b.Size
	}
	need += assembledDiskNeed(r)
	free := need - 1
	orig := freeSpace
	t.Cleanup(func() { freeSpace = orig })
	// Store and disk on one filesystem: what both need counts together.
	freeSpace = func(string) (int64, uint64, bool) { return free, 1, true }
	_, err := Pull(context.Background(), PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: out})
	require.ErrorContains(t, err, "free some space")
	requireNothingFetched(t, remote, r, out)

	free = need
	_, err = Pull(context.Background(), PullOptions{Client: e.cl, Ref: e.ref(t, "v1"), Store: remote, Out: out})
	require.NoError(t, err)
}

func TestLimitsFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	l, err := LimitsFromEnv(env(nil))
	require.NoError(t, err)
	require.Equal(t, recipe.DefaultLimits, l)

	l, err = LimitsFromEnv(env(map[string]string{EnvPullMaxBlobs: "10", EnvPullMaxBytes: "2G", EnvPullMaxDiskSize: "512m"}))
	require.NoError(t, err)
	require.Equal(t, recipe.Limits{MaxBlobs: 10, MaxBytes: 2 << 30, MaxDiskSize: 512 << 20}, l)

	for _, bad := range []map[string]string{
		{EnvPullMaxBlobs: "0"}, {EnvPullMaxBlobs: "many"}, {EnvPullMaxBytes: "-1"}, {EnvPullMaxDiskSize: "1T"},
	} {
		_, err := LimitsFromEnv(env(bad))
		require.Error(t, err, bad)
	}
}

// The store and the disk count together only when they share a filesystem.
func TestCheckSpaceCountsEachFilesystem(t *testing.T) {
	store := newStore(t)
	out := filepath.Join(t.TempDir(), "disk.img")
	orig := freeSpace
	t.Cleanup(func() { freeSpace = orig })
	freeSpace = func(dir string) (int64, uint64, bool) {
		if dir == store.Root() {
			return 100, 1, true
		}
		return 100, 2, true
	}
	require.NoError(t, checkSpace(store, 100, out, 100))
	require.ErrorContains(t, checkSpace(store, 100, out, 101), "free some space")
	freeSpace = func(string) (int64, uint64, bool) { return 150, 1, true }
	require.ErrorContains(t, checkSpace(store, 100, out, 100), "free some space")
}
