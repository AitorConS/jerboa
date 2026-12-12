//go:build linux

package apiserver_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/metrics"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/registry/registrytest"
	"github.com/AitorConS/jerboa/internal/vm/vmfake"
)

// An image is pushed and pulled as its disk, in chunks, and the pulled image
// is of the Rust kernel as the built one was.
func TestImagePushAndPullThroughTheDaemon(t *testing.T) {
	dir := t.TempDir()
	store, err := image.NewStore(filepath.Join(dir, "images"))
	require.NoError(t, err)
	blobs, err := cas.New(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	socket := filepath.Join(dir, "jerboad.sock")
	mgr := vmfake.Manager(t, "exit:0")
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socket, nil, "")
	require.NoError(t, err)
	srv.SetImageStore(store)
	srv.EnableBurrow(fakeBurrow)
	srv.EnableRecipes(blobs)
	srv.EnableRegistry()
	collectors := metrics.NewCollectors("test")
	srv.SetCollectors(collectors)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()
	var c *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		c, dialErr = api.DialWithToken(socket, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond)
	defer func() { _ = c.Close() }()

	reg := registrytest.New()
	defer reg.Close()
	ref := reg.Host() + "/alice/web:v1"

	built, err := c.ImageBuild(ctx, api.BuildParams{Name: "web", Tag: "latest", Program: "app"},
		buildContextTar(t, map[string][]byte{"app": validBuildELF(), "lib/extra.so": []byte("library")}))
	require.NoError(t, err)
	require.Equal(t, image.KernelJerboa, built.Kernel)
	tagged, err := c.ImageTag(ctx, api.ImageTagParams{Source: "web:latest", Name: reg.Host() + "/alice/web", Tag: "v1"})
	require.NoError(t, err)
	require.NotEmpty(t, tagged.Recipe)

	pushed, err := c.ImagePush(ctx, api.ImagePushParams{Reference: ref, Token: "push-token"})
	require.NoError(t, err)
	require.Equal(t, pushed.Blobs, pushed.BlobsUploaded)

	// Forget the image and its blobs, as on another machine, then pull it.
	require.NoError(t, c.ImageRemove(ctx, "web:latest"))
	require.NoError(t, c.ImageRemove(ctx, reg.Host()+"/alice/web:v1"))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "blobs")))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs"), 0o755))

	pulled, err := c.ImagePull(ctx, api.ImagePullParams{Reference: ref})
	require.NoError(t, err)
	require.Equal(t, built.DiskDigest, pulled.Image.DiskDigest)
	require.Equal(t, pulled.Blobs, pulled.BlobsFetched)
	require.Equal(t, image.KernelJerboa, pulled.Image.Kernel)
	m, disk, err := store.Get(reg.Host() + "/alice/web:v1")
	require.NoError(t, err)
	require.Equal(t, built.DiskDigest, m.DiskDigest)
	require.Equal(t, image.SchemaKernel, m.SchemaVersion)
	require.Equal(t, image.KernelJerboa, m.Kernel)
	require.FileExists(t, disk)

	// A caller that resolved the tag itself names the recipe: it is pulled
	// under the tag, and one the repository does not hold is refused.
	// The disk is already stored, so this pull fetches and assembles nothing.
	again, err := c.ImagePull(ctx, api.ImagePullParams{Reference: ref, Recipe: pulled.Recipe})
	require.NoError(t, err)
	require.Equal(t, pulled.Recipe, again.Recipe)
	require.Equal(t, "v1", again.Image.Tag)
	require.Equal(t, built.DiskDigest, again.Image.DiskDigest)
	require.Zero(t, again.BlobsFetched)
	require.Zero(t, again.Requests)
	// Under another tag too: the same disk, a second ref.
	other, err := c.ImagePull(ctx, api.ImagePullParams{Reference: reg.Host() + "/alice/web@" + pulled.Recipe})
	require.NoError(t, err)
	require.Equal(t, built.DiskDigest, other.Image.DiskDigest)
	_, _, err = store.Get(reg.Host() + "/alice/web:" + other.Image.Tag)
	require.NoError(t, err)
	_, err = c.ImagePull(ctx, api.ImagePullParams{Reference: ref, Recipe: "sha256:" + strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "is not in alice/web")

	_, err = c.ImagePush(ctx, api.ImagePushParams{Reference: reg.Host() + "/alice/missing:v1", Token: "t"})
	require.ErrorContains(t, err, "jerboa tag")

	// Two pushes, one refused; four pulls, one refused.
	require.InDelta(t, 2, testutil.ToFloat64(collectors.PushTotal), 0)
	require.InDelta(t, 1, testutil.ToFloat64(collectors.PushErrorsTotal), 0)
	require.InDelta(t, 4, testutil.ToFloat64(collectors.PullTotal), 0)
	require.InDelta(t, 1, testutil.ToFloat64(collectors.PullErrorsTotal), 0)
}

// Registry names contain a slash; run must resolve them in the store rather
// than treat them as a disk path.
func TestRunResolvesRegistryNamedImage(t *testing.T) {
	store, err := image.NewStore(t.TempDir())
	require.NoError(t, err)
	client := startBuildServer(t, store)
	buildImage(t, client, "web", "latest")
	_, err = client.ImageTag(context.Background(), api.ImageTagParams{Source: "web:latest", Name: "alice/web", Tag: "v1"})
	require.NoError(t, err)
	info, err := client.Run(context.Background(), api.RunParams{Image: "alice/web:v1", Memory: "256M", CPUs: 1})
	require.NoError(t, err)
	require.NotEmpty(t, info.ID)
}
