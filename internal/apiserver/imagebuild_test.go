//go:build linux

package apiserver_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/vm/vmfake"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/volume"
)

// fakeMkfs returns a MkfsFunc that writes a dummy disk image at imgPath and
// returns a trivially succeeding command, so Image.Build can be exercised
// without a real mkfs/kernel toolchain.
func fakeMkfs(t *testing.T) image.MkfsFunc {
	t.Helper()
	return func(ctx context.Context, imgPath, _ string, manifest string) *exec.Cmd {
		require.NoError(t, os.WriteFile(imgPath, []byte("fake-disk:"+manifest), 0o600))
		return exec.CommandContext(ctx, "true")
	}
}

// buildContextTar packs the given guest-path→content map into a tar archive.
func buildContextTar(t *testing.T, files map[string][]byte) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &buf
}

// buildStoreDir is a temporary image store directory removed after the test.
// Serve returns before the connections it accepted are done, so a build the
// server is still finishing may write to the store while the test ends;
// removal is retried until it is quiet.
func buildStoreDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "jerboa-build-store-*")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return os.RemoveAll(dir) == nil }, 10*time.Second, 50*time.Millisecond,
			"the image store directory could not be removed")
	})
	return dir
}

func startBuildServer(t *testing.T, store *image.Store) *api.Client {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vmfake.Manager(t, "exit:0")
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "")
	require.NoError(t, err)
	srv.SetImageStore(store)
	srv.EnableImageBuild(fakeMkfs(t))
	srv.EnableBurrow(fakeBurrow)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := srv.Serve(ctx); err != nil {
			t.Logf("server stopped: %v", err)
		}
	}()

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(socketPath, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond, "server did not start")

	t.Cleanup(func() {
		_ = client.Close()
		cancel()
	})
	return client
}

func fakeVolumeSeeder(t *testing.T) volume.Seeder {
	t.Helper()
	return func(_ context.Context, diskPath, label string, sizeBytes int64, manifest string) error {
		payload := []byte("label=" + label + "\nmanifest=" + manifest)
		if sizeBytes > int64(len(payload)) {
			padding := make([]byte, sizeBytes-int64(len(payload)))
			payload = append(payload, padding...)
		}
		return os.WriteFile(diskPath, payload, 0o600)
	}
}

func startSeedServer(t *testing.T, volStore *volume.Store) *api.Client {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vmfake.Manager(t, "exit:0")
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "")
	require.NoError(t, err)
	srv.SetVolumeStore(volStore)
	srv.EnableVolumeSeedResolver(func(context.Context) (volume.Seeder, error) {
		return fakeVolumeSeeder(t), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := srv.Serve(ctx); err != nil {
			t.Logf("server stopped: %v", err)
		}
	}()

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(socketPath, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond, "server did not start")

	t.Cleanup(func() {
		_ = client.Close()
		cancel()
	})
	return client
}

func TestImageBuild_RoundTrip(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	elf := validBuildELF()
	ctxTar := buildContextTar(t, map[string][]byte{
		"app":          elf,
		"lib/extra.so": []byte("library-bytes"),
	})

	res, err := client.ImageBuild(context.Background(), api.BuildParams{
		Name:    "demo",
		Tag:     "v1",
		Program: "app",
		Memory:  "256M",
		CPUs:    2,
		Port:    8080,
	}, ctxTar)
	require.NoError(t, err)

	require.Equal(t, "demo", res.Name)
	require.Equal(t, "v1", res.Tag)
	require.NotEmpty(t, res.DiskDigest)
	require.Positive(t, res.DiskSize)

	// The image must be retrievable from the daemon's store.
	m, diskPath, err := store.Get("demo:v1")
	require.NoError(t, err)
	require.Equal(t, res.DiskDigest, m.DiskDigest)
	require.FileExists(t, diskPath)
	require.Equal(t, 2, m.Config.CPUs)
}

// buildImage builds an image this host can run (see runnableBuild).
func buildImage(t *testing.T, client *api.Client, name, tag string) {
	t.Helper()
	ctxTar := buildContextTar(t, map[string][]byte{"app": hostBuildELF()})
	_, err := client.ImageBuild(context.Background(), runnableBuild(api.BuildParams{Name: name, Tag: tag, Program: "app"}), ctxTar)
	require.NoError(t, err)
}

// runnableBuild makes p a build of an image Spark boots on this host, for
// the jerboa kernel. Its program must be hostBuildELF.
func runnableBuild(p api.BuildParams) api.BuildParams {
	p.Kernel = image.KernelJerboa
	return p
}

// hostBuildELF is validBuildELF for this host's architecture.
func hostBuildELF() []byte {
	b := validBuildELF()
	if runtime.GOARCH == "amd64" {
		b[18] = 62 // EM_X86_64
	}
	return b
}

// fakeBurrow stands in for the burrow tool: `burrow mkfs IMG --from DIR ...`
// writes IMG from its arguments and the files of DIR, so two builds of
// different contents differ, and every other command succeeds.
func fakeBurrow(ctx context.Context, args ...string) *exec.Cmd {
	if len(args) >= 2 && args[0] == "mkfs" {
		script := `img=$1; shift; printf '%s\n' "$@" > "$img"; ` +
			`while [ $# -gt 0 ]; do if [ "$1" = --from ]; then find "$2" -type f -exec cat {} + >> "$img"; fi; shift; done`
		return exec.CommandContext(ctx, "sh", append([]string{"-c", script, "burrow"}, args[1:]...)...)
	}
	return exec.CommandContext(ctx, "true")
}

func TestImage_ListAndRemove(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	buildImage(t, client, "alpha", "v1")
	buildImage(t, client, "beta", "v2")

	list, err := client.ImageList(context.Background())
	require.NoError(t, err)
	names := map[string]bool{}
	for _, m := range list {
		names[m.Name+":"+m.Tag] = true
	}
	require.True(t, names["alpha:v1"])
	require.True(t, names["beta:v2"])

	require.NoError(t, client.ImageRemove(context.Background(), "alpha:v1"))

	list, err = client.ImageList(context.Background())
	require.NoError(t, err)
	for _, m := range list {
		require.NotEqual(t, "alpha", m.Name)
	}
}

func TestVMRun_ByRef(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	buildImage(t, client, "web", "latest")

	info, err := client.Run(context.Background(), api.RunParams{
		Image:  "web:latest",
		Memory: "256M",
		CPUs:   1,
	})
	require.NoError(t, err)
	require.NotEmpty(t, info.ID)
}

// Removing an image that a VM still references must be refused, like
// `docker rmi`. Regression for the E2E finding where `jerboa rmi <img>`
// succeeded while a VM was running on that image.
func TestImageRemove_InUse(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	buildImage(t, client, "web", "latest")

	info, err := client.Run(context.Background(), api.RunParams{
		Image:  "web:latest",
		Memory: "256M",
		CPUs:   1,
	})
	require.NoError(t, err)
	require.NotEmpty(t, info.ID)

	err = client.ImageRemove(context.Background(), "web:latest")
	require.Error(t, err)
	require.Contains(t, err.Error(), "in use")
}

func TestVMRun_ByRef_NotFound(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	_, err = client.Run(context.Background(), api.RunParams{Image: "ghost:latest", Memory: "256M", CPUs: 1})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestImageBuild_MissingProgram(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)

	ctxTar := buildContextTar(t, map[string][]byte{"data.txt": []byte("hello")})

	_, err = client.ImageBuild(context.Background(), api.BuildParams{
		Name:    "demo",
		Program: "missing-binary",
	}, ctxTar)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found in build context")
}

func TestImageBuild_Disabled(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "jerboad.sock")
	mgr := vmfake.Manager(t, "block")
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	srv, err := apiserver.NewServer(mgr, netStore, socketPath, nil, "")
	require.NoError(t, err)
	// EnableImageBuild intentionally not called.

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	var client *api.Client
	require.Eventually(t, func() bool {
		var dialErr error
		client, dialErr = api.DialWithToken(socketPath, "")
		return dialErr == nil
	}, 2*time.Second, 10*time.Millisecond)
	defer func() { _ = client.Close() }()

	ctxTar := buildContextTar(t, map[string][]byte{"app": {0x7f, 'E', 'L', 'F'}})
	_, err = client.ImageBuild(context.Background(), api.BuildParams{Name: "x", Program: "app"}, ctxTar)
	require.Error(t, err)
	require.Contains(t, err.Error(), "image build disabled")
}

func TestVolumeSeed_RoundTrip(t *testing.T) {
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := volStore.Create("pgdata", 128)
	require.NoError(t, err)
	client := startSeedServer(t, volStore)

	ctxTar := buildContextTar(t, map[string][]byte{"db/PG_VERSION": []byte("16")})
	res, err := client.VolumeSeed(context.Background(), api.VolumeSeedParams{
		VolumeName: "pgdata",
		DiskPath:   vol.DiskPath,
		Label:      vol.Label,
		SizeBytes:  vol.SizeBytes,
	}, ctxTar)
	require.NoError(t, err)
	require.Equal(t, vol.DiskPath, res.DiskPath)
	st, err := os.Stat(vol.DiskPath)
	require.NoError(t, err)
	require.Equal(t, st.Size(), res.SizeBytes)
	require.GreaterOrEqual(t, res.SizeBytes, vol.SizeBytes)

	data, err := os.ReadFile(vol.DiskPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "PG_VERSION")
}

func TestVolumeSeed_RejectsMismatchedDiskPath(t *testing.T) {
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	vol, err := volStore.Create("pgdata", 128)
	require.NoError(t, err)
	client := startSeedServer(t, volStore)

	ctxTar := buildContextTar(t, map[string][]byte{"db/PG_VERSION": []byte("16")})
	_, err = client.VolumeSeed(context.Background(), api.VolumeSeedParams{
		VolumeName: "pgdata",
		DiskPath:   filepath.Join(t.TempDir(), "escape.img"),
		Label:      vol.Label,
		SizeBytes:  vol.SizeBytes,
	}, ctxTar)
	require.Error(t, err)
	require.Contains(t, err.Error(), "disk_path does not match the requested volume")
}

// TestVolumeSeed_RejectsVolumeOutsideStore checks a seed never writes a
// client-supplied disk path: seeding truncates the file, so only a volume the
// daemon owns can be seeded.
func TestVolumeSeed_RejectsVolumeOutsideStore(t *testing.T) {
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	client := startSeedServer(t, volStore)

	diskPath := filepath.Join(t.TempDir(), "disk.img")
	sentinel := []byte("keep me")
	require.NoError(t, os.WriteFile(diskPath, sentinel, 0o600))

	ctxTar := buildContextTar(t, map[string][]byte{"db/PG_VERSION": []byte("16")})
	_, err = client.VolumeSeed(context.Background(), api.VolumeSeedParams{
		VolumeName: "pgdata",
		DiskPath:   diskPath,
		Label:      "pgdata",
		SizeBytes:  128,
	}, ctxTar)
	require.ErrorContains(t, err, "not found")

	data, err := os.ReadFile(diskPath)
	require.NoError(t, err)
	require.Equal(t, sentinel, data)
}

// TestVolumeSeed_MissingDiskErrors confirms seeding a disk that does not exist
// yet fails with an actionable message (seeding writes into a disk created by
// `volume create`; it never creates the backing file itself).
func TestVolumeSeed_MissingDiskErrors(t *testing.T) {
	volStore, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	client := startSeedServer(t, volStore)

	ctxTar := buildContextTar(t, map[string][]byte{"db/PG_VERSION": []byte("16")})
	_, err = client.VolumeSeed(context.Background(), api.VolumeSeedParams{
		VolumeName: "ghost",
		DiskPath:   filepath.Join(t.TempDir(), "nonexistent.img"),
		Label:      "ghost",
		SizeBytes:  128,
	}, ctxTar)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func validBuildELF() []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	b[16] = 2
	b[18] = 183
	b[20] = 1
	b[52] = 64
	return b
}

func TestImageBuildRejectsPlatformBeforeMkfs(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)
	_, err = client.ImageBuild(context.Background(), api.BuildParams{Name: "bad", Program: "app", Platform: "linux/amd64"}, buildContextTar(t, map[string][]byte{"app": validBuildELF()}))
	require.ErrorContains(t, err, "conflicts")
	list, err := store.List()
	require.NoError(t, err)
	require.Empty(t, list)
}

func TestImageBuildPackageMetadataRoundTrip(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)
	refs := []pkg.Reference{{Source: "jerboa", Name: "service", Version: "1.2.3", Platform: "linux/arm64", SHA256: strings.Repeat("a", 64), Provenance: &pkg.Provenance{Kind: "local"}}}
	res, err := client.ImageBuild(context.Background(), api.BuildParams{Name: "metadata", Program: "app", Platform: "linux/arm64", Packages: refs}, buildContextTar(t, map[string][]byte{"app": validBuildELF()}))
	require.NoError(t, err)
	require.Equal(t, "arm64", res.Architecture)
	require.Equal(t, "linux/arm64", res.Platform)
	require.Equal(t, refs, res.Packages)
	got, err := client.ImageGet(context.Background(), "metadata:latest")
	require.NoError(t, err)
	require.Equal(t, res, got)
}

// Rebuilding a tag must not leave the image it replaced in the store, unless a
// VM still boots from it.
func TestImageBuild_RebuildPrunesReplacedImage(t *testing.T) {
	root := t.TempDir()
	store, err := image.NewStore(root)
	require.NoError(t, err)
	client := startBuildServer(t, store)

	build := func(marker string) {
		ctxTar := buildContextTar(t, map[string][]byte{"app": hostBuildELF()})
		_, err := client.ImageBuild(context.Background(), runnableBuild(api.BuildParams{
			Name: "web", Tag: "latest", Program: "app", Env: map[string]string{"BUILD": marker},
		}), ctxTar)
		require.NoError(t, err)
	}
	dirs := func() int {
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		n := 0
		for _, e := range entries {
			if e.IsDir() {
				n++
			}
		}
		return n
	}

	// Pruning runs after the build replies, so wait for it to settle.
	settles := func(want int, msg string) {
		require.Eventually(t, func() bool { return dirs() == want }, 5*time.Second, 10*time.Millisecond, msg)
		require.Never(t, func() bool { return dirs() < want }, 100*time.Millisecond, 10*time.Millisecond, msg)
	}
	build("one")
	_, err = client.Run(context.Background(), api.RunParams{Image: "web:latest", Memory: "256M", CPUs: 1})
	require.NoError(t, err)
	build("two")
	settles(2, "the VM's image is kept after the rebuild")
	build("three")
	settles(2, "the unused image from build two is removed")
}

// The SBOM a build sends is stored with the image and returned by Image.SBOM.
func TestImageBuild_SBOM(t *testing.T) {
	store, err := image.NewStore(buildStoreDir(t))
	require.NoError(t, err)
	client := startBuildServer(t, store)
	ctx := context.Background()

	_, err = client.ImageBuild(ctx, api.BuildParams{Name: "demo", Tag: "v1", Program: "app", SBOM: json.RawMessage(`{"bomFormat":"SPDX"}`)},
		buildContextTar(t, map[string][]byte{"app": validBuildELF()}))
	require.ErrorContains(t, err, "not a CycloneDX document")

	buildImage(t, client, "plain", "v1")
	_, err = client.ImageSBOM(ctx, "plain:v1")
	require.ErrorContains(t, err, "has no SBOM")

	bom := `{"bomFormat":"CycloneDX","specVersion":"1.6","components":[]}`
	_, err = client.ImageBuild(ctx, api.BuildParams{Name: "demo", Tag: "v1", Program: "app", SBOM: json.RawMessage(bom)},
		buildContextTar(t, map[string][]byte{"app": validBuildELF()}))
	require.NoError(t, err)
	raw, err := client.ImageSBOM(ctx, "demo:v1")
	require.NoError(t, err)
	require.JSONEq(t, bom, string(raw))
}
