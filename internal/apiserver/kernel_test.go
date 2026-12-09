//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/vm"
)

// burrowWarning is what okBurrow warns of, as burrow does.
const burrowWarning = "/program makes system calls this kernel does not have (aarch64): mknodat (33)."

// okBurrow stands in for the burrow tool: it writes the image mkfs names
// and warns of a system call.
func okBurrow(ctx context.Context, args ...string) *exec.Cmd {
	if len(args) < 2 || args[0] != "mkfs" || os.WriteFile(args[1], []byte("burrow image"), 0o600) != nil {
		return exec.CommandContext(ctx, "false")
	}
	return exec.CommandContext(ctx, "sh", "-c", `echo "burrow: $0" >&2`, burrowWarning)
}

// buildFor sends one Image.Build of a small program for kernel and returns
// the answer.
func buildFor(t *testing.T, addr, kernel string) api.Response {
	t.Helper()
	return buildWith(t, addr, api.BuildParams{Name: "demo", Tag: "v1", Program: "app", Kernel: kernel})
}

// buildWith sends one Image.Build of a small program with params and
// returns the answer.
func buildWith(t *testing.T, addr string, params api.BuildParams) api.Response {
	t.Helper()
	conn := rawConn(t, addr)
	_, err := conn.Write(append(request(t, "Image.Build", params), framed(tarOf(t, tarFile{name: "app", data: arm64ELF()}), 256)...))
	require.NoError(t, err)
	var resp api.Response
	require.NoError(t, json.NewDecoder(conn).Decode(&resp))
	return resp
}

// A daemon with the burrow tool builds an image for the Rust kernel, and
// the image says so.
func TestKernel_BuildForTheRustKernel(t *testing.T) {
	e := newFaultEnv(t)
	addr := e.served(func(s *Server) {
		s.EnableBurrow(okBurrow)
	})
	resp := buildFor(t, addr, image.KernelJerboa)
	require.Nil(t, resp.Error)
	var res api.ImageManifestResult
	require.NoError(t, json.Unmarshal(resp.Result, &res))
	require.Equal(t, image.KernelJerboa, res.Kernel, "the client is told which kernel the image is for")
	require.Equal(t, []string{burrowWarning}, res.Warnings, "and what the build warns of")

	m, _, err := e.imgs.Get("demo:v1")
	require.NoError(t, err)
	require.Equal(t, image.KernelJerboa, m.Kernel)
	require.Equal(t, image.SchemaKernel, m.SchemaVersion)
}

// A CLI from before the Rust kernel names no kernel: its build is an image
// of the Rust kernel all the same.
func TestKernel_BuildWithoutAKernelIsForTheRustKernel(t *testing.T) {
	e := newFaultEnv(t)
	addr := e.served(func(s *Server) { s.EnableBurrow(okBurrow) })
	resp := buildFor(t, addr, "")
	require.Nil(t, resp.Error)
	m, _, err := e.imgs.Get("demo:v1")
	require.NoError(t, err)
	require.Equal(t, image.KernelJerboa, m.Kernel)
}

// Without the tool, for a kernel nobody knows, or for the C kernel's
// layout, the build is refused with a reason and nothing is stored.
func TestKernel_BuildRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kernel string
		layout string
		burrow bool
		code   int
		msg    string
	}{
		{"no burrow", image.KernelJerboa, "", false, -32601, "image build disabled"},
		{"unknown kernel", "linux", "", true, -32602, `unknown kernel "linux"`},
		{"compact layout", image.KernelJerboa, "compact", true, -32602, "build without --layout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFaultEnv(t)
			addr := e.served(func(s *Server) {
				if tc.burrow {
					s.EnableBurrow(okBurrow)
				}
			})
			resp := buildWith(t, addr, api.BuildParams{Name: "demo", Tag: "v1", Program: "app", Kernel: tc.kernel, Layout: tc.layout})
			requireRPCError(t, resp.Error, tc.code, tc.msg)
			list, err := e.imgs.List()
			require.NoError(t, err)
			require.Empty(t, list)
			requireServing(t, addr)
		})
	}
}

// mkfsBurrow stands in for `burrow mkfs IMG --size N --label L --uuid U`: it
// writes the magic and the label it was given, or fails with what burrow
// says. The UUID must be given: burrow's default reads /dev/urandom, which
// Windows does not have.
func mkfsBurrow(fail bool) func(ctx context.Context, args ...string) *exec.Cmd {
	return func(ctx context.Context, args ...string) *exec.Cmd {
		if fail {
			return exec.CommandContext(ctx, "sh", "-c", `echo "burrow: no space left" >&2; exit 1`)
		}
		if len(args) != 8 || args[0] != "mkfs" || args[2] != "--size" || args[4] != "--label" || args[6] != "--uuid" || !isHex32(args[7]) {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "sh", "-c", `printf 'BURROWFS%s' "$1" > "$0"`, args[1], args[5])
	}
}

func isHex32(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 16
}

func volumeDisk(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "data", "disk.img")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// A VM gets its new volumes formatted with Burrow, keeps the Burrow ones as
// they are, and is refused, with what to do, a volume it could not mount:
// one of the C kernel's file system among them.
func TestKernel_BurrowVolumes(t *testing.T) {
	tfs := append([]byte("NVMTFS"), make([]byte, 4096)...)
	burrowFS := append([]byte("BURROWFS"), make([]byte, 4096)...)
	for _, tc := range []struct {
		name     string
		data     []byte
		readOnly bool
		noTool   bool
		fail     bool
		want     []byte // the disk after; nil: as before
		msg      string
	}{
		{name: "new", data: make([]byte, 8192), want: []byte("BURROWFSdata")},
		{name: "burrow", data: burrowFS},
		{name: "burrow read-only", data: burrowFS, readOnly: true},
		{name: "tfs", data: tfs, msg: "Jerboa no longer mounts"},
		{name: "unknown", data: append(make([]byte, 8), 'x'), msg: "is not formatted over"},
		{name: "new read-only", data: make([]byte, 8192), readOnly: true, msg: "mount it writable once first"},
		{name: "no burrow tool", data: make([]byte, 8192), noTool: true, msg: "--burrow"},
		{name: "mkfs fails", data: make([]byte, 8192), fail: true, msg: "no space left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{mgr: vm.NewMockManager()}
			if !tc.noTool {
				s.burrow = mkfsBurrow(tc.fail)
			}
			p := volumeDisk(t, tc.data)
			rpcErr := s.ensureBurrowVolumes(context.Background(), []api.VolumeMountSpec{
				{DiskPath: p, GuestPath: "/data", ReadOnly: tc.readOnly, Label: "data"},
			})
			if tc.msg != "" {
				require.NotNil(t, rpcErr)
				require.Contains(t, rpcErr.Message, tc.msg)
			} else {
				require.Nil(t, rpcErr)
			}
			after, err := os.ReadFile(p)
			require.NoError(t, err)
			want := tc.want
			if want == nil {
				want = tc.data
			}
			require.Equal(t, want, after)
			entries, err := os.ReadDir(filepath.Dir(p))
			require.NoError(t, err)
			require.Len(t, entries, 1, "nothing is left beside the disk")
		})
	}
}

// A volume a running VM has attached is not formatted under it.
func TestKernel_BurrowVolumeInUseIsNotFormatted(t *testing.T) {
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr, burrow: mkfsBurrow(false)}
	p := volumeDisk(t, make([]byte, 8192))
	_, err := mgr.Create(context.Background(), vm.Config{ImagePath: "/images/app.img", Volumes: []vm.VolumeMount{{DiskPath: p, GuestPath: "/data"}}})
	require.NoError(t, err)
	rpcErr := s.ensureBurrowVolumes(context.Background(), []api.VolumeMountSpec{{DiskPath: p, GuestPath: "/data", Label: "data"}})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "referenced by VM")
	after, rerr := os.ReadFile(p)
	require.NoError(t, rerr)
	require.Equal(t, make([]byte, 8192), after)
}
