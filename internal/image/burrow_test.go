package image

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/stretchr/testify/require"
)

// fakeBurrow records the command line and what the staged tree holds when
// mkfs runs, and writes an image; fail makes the run fail instead.
type fakeBurrow struct {
	args  []string
	from  string
	tree  map[string]os.FileMode
	bytes map[string]string
	fail  bool
	// say is what the tool prints, as burrow prints its errors and warnings.
	say string
}

// TestBurrowHelper is the fake tool's process when the test binary runs as
// one: it prints JERBOA_TEST_BURROW_SAY and exits with
// JERBOA_TEST_BURROW_EXIT.
func TestBurrowHelper(t *testing.T) {
	say, ok := os.LookupEnv("JERBOA_TEST_BURROW_SAY")
	if !ok {
		return
	}
	// Both streams, as burrow writes them: its result to standard output
	// and its errors and warnings to standard error.
	for i := 0; i < 64; i++ {
		_, _ = os.Stdout.WriteString("img: 70 MiB, 2 files\n")
	}
	_, _ = os.Stderr.WriteString(say)
	if os.Getenv("JERBOA_TEST_BURROW_EXIT") != "0" {
		os.Exit(1)
	}
	os.Exit(0)
}

// saying is a command that prints say and succeeds or fails.
func saying(say string, fail bool) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestBurrowHelper$")
	exit := "0"
	if fail {
		exit = "1"
	}
	cmd.Env = append(os.Environ(), "JERBOA_TEST_BURROW_SAY="+say, "JERBOA_TEST_BURROW_EXIT="+exit)
	return cmd
}

func (f *fakeBurrow) run(t *testing.T) BurrowFunc {
	return func(_ context.Context, args ...string) *exec.Cmd {
		f.args = args
		f.tree = map[string]os.FileMode{}
		f.bytes = map[string]string{}
		for i, a := range args {
			if a == "--from" {
				f.from = args[i+1]
			}
		}
		require.NoError(t, filepath.Walk(f.from, func(p string, info os.FileInfo, err error) error {
			require.NoError(t, err)
			rel, _ := filepath.Rel(f.from, p)
			if rel == "." {
				return nil
			}
			f.tree[filepath.ToSlash(rel)] = info.Mode()
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(p)
				require.NoError(t, err)
				f.bytes[filepath.ToSlash(rel)] = string(data)
			}
			return nil
		}))
		if f.say != "" {
			if !f.fail {
				require.NoError(t, os.WriteFile(args[1], []byte("burrow image"), 0o644))
			}
			return saying(f.say, f.fail)
		}
		if f.fail {
			return failureCmd()
		}
		require.NoError(t, os.WriteFile(args[1], []byte("burrow image"), 0o644))
		return successCmd()
	}
}

func burrowConfig(t *testing.T, f *fakeBurrow) BuildConfig {
	dir := t.TempDir()
	lib := filepath.Join(dir, "libfoo.so")
	require.NoError(t, os.WriteFile(lib, []byte("lib"), 0o644))
	script := filepath.Join(dir, "app.js")
	require.NoError(t, os.WriteFile(script, []byte("js"), 0o644))
	return BuildConfig{
		Name:       "app",
		BinaryPath: writeELF(t, dir),
		Kernel:     KernelJerboa,
		BurrowRun:  f.run(t),
		PkgFiles: []pkg.File{
			{HostPath: lib, GuestPath: "lib/aarch64-linux-gnu/libfoo.so"},
			{HostPath: script, GuestPath: "app.js"},
			{GuestPath: "var/data", IsDir: true},
		},
		Entrypoint: "app.js",
		Args:       []string{"--port", "8080"},
		Env:        map[string]string{"ZED": "z", "ALPHA": "a=b"},
		Created:    time.Unix(1_700_000_000, 0),
	}
}

// An image for the Rust kernel is a Burrow file system made from the tree
// of what the build packages, with what to run in its manifest, and its
// manifest in the store says which kernel it is for.
func TestBuild_ForTheRustKernel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes")
	}
	f := &fakeBurrow{}
	cfg := burrowConfig(t, f)
	m, err := NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, SchemaKernel, m.SchemaVersion)
	require.Equal(t, KernelJerboa, m.Kernel)
	require.Equal(t, LayoutStandard, m.Layout)

	require.Equal(t, "mkfs", f.args[0])
	line := strings.Join(f.args, " ")
	require.Contains(t, line, "--program /program --time 1700000000 --uuid ")
	require.Contains(t, line, "--arg /app.js --arg --port --arg 8080")
	require.Contains(t, line, "--env ALPHA=a=b --env ZED=z")
	require.Equal(t, os.FileMode(0o755), f.tree["program"].Perm(), "the program can be run")
	require.Equal(t, os.FileMode(0o644), f.tree["lib/aarch64-linux-gnu/libfoo.so"].Perm())
	require.Equal(t, "lib", f.bytes["lib/aarch64-linux-gnu/libfoo.so"])
	require.True(t, f.tree["var/data"].IsDir())
	require.Contains(t, f.bytes["etc/resolv.conf"], "nameserver")

	_, err = os.Stat(f.from)
	require.True(t, os.IsNotExist(err), "the staged tree is removed")
}

// The image has room for what the program writes, and at least the disk
// size the build asked for.
func TestBuild_ForTheRustKernelSize(t *testing.T) {
	f := &fakeBurrow{}
	cfg := burrowConfig(t, f)
	_, err := NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "--size", f.args[4])
	require.Equal(t, "68157440", f.args[5], "64 MiB beyond what it holds, in whole MiB")

	f = &fakeBurrow{}
	cfg = burrowConfig(t, f)
	cfg.DiskSize = "1G"
	_, err = NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "1073741824", f.args[5])
}

// A burrow that fails leaves no image and no staged tree.
func TestBuild_ForTheRustKernelFails(t *testing.T) {
	f := &fakeBurrow{fail: true}
	cfg := burrowConfig(t, f)
	s := makeStore(t)
	_, err := NewBuilder(s).Build(context.Background(), cfg)
	require.ErrorContains(t, err, "burrow mkfs")
	_, _, err = s.Get("app:latest")
	require.Error(t, err)
	_, err = os.Stat(f.from)
	require.True(t, os.IsNotExist(err))
}

// What burrow warns of reaches whoever asked for the build, and what it
// says when it fails is the error.
func TestBuild_ForTheRustKernelTellsWhatBurrowSaid(t *testing.T) {
	f := &fakeBurrow{say: "img: 70 MiB\nburrow: /program makes system calls this kernel does not have (aarch64): mknodat (33). Where ...\n"}
	cfg := burrowConfig(t, f)
	var warned []string
	cfg.Warn = func(w string) { warned = append(warned, w) }
	cfg.Output = io.Discard
	_, err := NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, []string{"/program makes system calls this kernel does not have (aarch64): mknodat (33). Where ..."}, warned)

	f = &fakeBurrow{say: "burrow: /program: the program may not be executed (mode 644)\n", fail: true}
	cfg = burrowConfig(t, f)
	cfg.Output = io.Discard
	_, err = NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.ErrorContains(t, err, "burrow mkfs: /program: the program may not be executed (mode 644)")
}

func TestBoundedBufferKeepsTheStart(t *testing.T) {
	b := &boundedBuffer{max: 4}
	n, err := b.Write([]byte("abc"))
	require.NoError(t, err)
	require.Equal(t, 3, n)
	n, err = b.Write([]byte("defg"))
	require.NoError(t, err)
	require.Equal(t, 4, n, "what is dropped is still taken, so the tool is not stopped")
	require.Equal(t, "abcd", b.String())
}

func TestBuild_ForTheRustKernelRefused(t *testing.T) {
	f := &fakeBurrow{}
	cfg := burrowConfig(t, f)
	cfg.BurrowRun = nil
	_, err := NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.ErrorContains(t, err, "needs the burrow tool")

	cfg = burrowConfig(t, f)
	cfg.Layout = LayoutCompact
	_, err = NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.ErrorContains(t, err, "has no layout")

	cfg = burrowConfig(t, f)
	cfg.Kernel = "linux"
	_, err = NewBuilder(makeStore(t)).Build(context.Background(), cfg)
	require.ErrorContains(t, err, `unknown kernel "linux"`)
}

// With the real tool, when it is on the PATH: the manifest it writes says
// what the build asked for.
func TestBuild_ForTheRustKernelWithBurrow(t *testing.T) {
	tool, err := exec.LookPath("burrow")
	if err != nil {
		t.Skip("burrow is not on the PATH")
	}
	cfg := burrowConfig(t, &fakeBurrow{})
	cfg.BurrowRun = func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, tool, args...)
	}
	s := makeStore(t)
	m, err := NewBuilder(s).Build(context.Background(), cfg)
	require.NoError(t, err)
	disk, err := s.DiskPath(m.Ref())
	require.NoError(t, err)
	out, err := exec.Command(tool, "manifest", disk, "--json").Output()
	require.NoError(t, err)
	var got struct {
		Program string   `json:"program"`
		Args    []string `json:"args"`
		Env     []string `json:"env"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Equal(t, "/program", got.Program)
	require.Equal(t, []string{"/app.js", "--port", "8080"}, got.Args)
	require.Equal(t, []string{"ALPHA=a=b", "ZED=z"}, got.Env)
}

// recordedBuild is a Recorder that keeps what it was told.
type recordedBuild struct {
	rec  BuildRecord
	disk []byte
}

func (r *recordedBuild) Record(_ context.Context, b BuildRecord) (string, error) {
	r.rec = b
	disk, err := os.ReadFile(b.DiskPath)
	if err != nil {
		return "", err
	}
	r.disk = disk
	return "sha256:" + strings.Repeat("e", 64), nil
}

// A build for the Rust kernel is recorded, without a kernel toolset, with the
// stored disk for the recorder to read, so the image can be pushed.
func TestBuild_RecordsAnImageOfTheRustKernel(t *testing.T) {
	store := makeStore(t)
	rec := &recordedBuild{}
	cfg := burrowConfig(t, &fakeBurrow{})
	require.Nil(t, cfg.Toolset)
	m, err := NewBuilder(store).WithRecorder(rec).Build(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "sha256:"+strings.Repeat("e", 64), m.Recipe)
	require.Equal(t, KernelJerboa, rec.rec.Manifest.Kernel)
	require.Equal(t, m.DiskDigest, rec.rec.Manifest.DiskDigest)
	_, disk, err := store.Get(m.Ref())
	require.NoError(t, err)
	require.Equal(t, disk, rec.rec.DiskPath)
	require.Equal(t, "burrow image", string(rec.disk))
	stored, _, err := store.Get(m.Ref())
	require.NoError(t, err)
	require.Equal(t, m.Recipe, stored.Recipe, "the recipe is remembered with the tag")
}
