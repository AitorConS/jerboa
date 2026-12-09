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
	conn := rawConn(t, addr)
	params := api.BuildParams{Name: "demo", Tag: "v1", Program: "app", Kernel: kernel}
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
		s.EnableImageBuild(okMkfs)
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

// Without the tool, or for a kernel nobody knows, the build is refused
// with a reason and nothing is stored.
func TestKernel_BuildRefused(t *testing.T) {
	for _, tc := range []struct {
		kernel string
		burrow bool
		code   int
		msg    string
	}{
		{image.KernelJerboa, false, -32000, "--burrow"},
		{"linux", true, -32602, `unknown kernel "linux"`},
	} {
		t.Run(tc.kernel, func(t *testing.T) {
			e := newFaultEnv(t)
			addr := e.served(func(s *Server) {
				s.EnableImageBuild(okMkfs)
				if tc.burrow {
					s.EnableBurrow(okBurrow)
				}
			})
			resp := buildFor(t, addr, tc.kernel)
			requireRPCError(t, resp.Error, tc.code, tc.msg)
			list, err := e.imgs.List()
			require.NoError(t, err)
			require.Empty(t, list)
			requireServing(t, addr)
		})
	}
}

// An image for the Rust kernel does not start on a manager that cannot
// boot it, and no VM is left behind.
func TestKernel_RunRefusedWhereItCannotBoot(t *testing.T) {
	e := newFaultEnv(t)
	addr := e.served(func(s *Server) {
		s.EnableImageBuild(okMkfs)
		s.EnableBurrow(okBurrow)
	})
	require.Nil(t, buildFor(t, addr, image.KernelJerboa).Error)
	_, rpcErr := e.run(api.RunParams{Image: "demo:v1", Name: "web"})
	requireRPCError(t, rpcErr, -32000, "for the jerboa kernel, which this daemon cannot boot")
	require.Empty(t, e.mgr.List())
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

// A VM of the Rust kernel gets its new volumes formatted with Burrow, keeps
// the Burrow ones as they are, and is refused, with what to do, a volume it
// could not mount.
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
		{name: "tfs", data: tfs, msg: "jerboa volume convert"},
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

// convertBurrow stands in for `burrow convert SRC DST --size N`.
func convertBurrow(ctx context.Context, args ...string) *exec.Cmd {
	if len(args) != 5 || args[0] != "convert" || args[3] != "--size" {
		return exec.CommandContext(ctx, "false")
	}
	return exec.CommandContext(ctx, "sh", "-c", `{ printf BURROWFS; cat "$0"; } > "$1"`, args[1], args[2])
}

// Volume.Convert moves a TFS volume to Burrow and keeps the TFS disk; a
// second call finds nothing to do; a volume a VM has attached is refused.
func TestKernel_VolumeConvert(t *testing.T) {
	e := newFaultEnv(t)
	e.served(func(s *Server) { s.EnableBurrow(convertBurrow) })
	v, err := e.vols.Create("data", 1<<20)
	require.NoError(t, err)
	tfs := append([]byte("NVMTFS"), []byte("records")...)
	require.NoError(t, os.WriteFile(v.DiskPath, tfs, 0o600))

	convert := func() (api.VolumeConvertResult, *api.RPCError) {
		res, rpcErr := e.s.handleVolumeConvert(context.Background(), rawParams(t, api.VolumeConvertParams{Name: "data"}))
		if rpcErr != nil {
			return api.VolumeConvertResult{}, rpcErr
		}
		return res.(api.VolumeConvertResult), nil
	}

	_, err = e.mgr.Create(context.Background(), vm.Config{ImagePath: "/images/app.img", Volumes: []vm.VolumeMount{{DiskPath: v.DiskPath, GuestPath: "/data"}}})
	require.NoError(t, err)
	_, rpcErr := convert()
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "referenced by VM")
	got, err := os.ReadFile(v.DiskPath)
	require.NoError(t, err)
	require.Equal(t, tfs, got, "an attached volume is not touched")
	for _, info := range e.mgr.List() {
		require.NoError(t, e.mgr.Remove(context.Background(), info.ID))
	}

	res, rpcErr := convert()
	require.Nil(t, rpcErr)
	require.True(t, res.Converted)
	require.Equal(t, filepath.Join(filepath.Dir(v.DiskPath), "disk-tfs.img"), res.Kept)
	got, err = os.ReadFile(v.DiskPath)
	require.NoError(t, err)
	require.Equal(t, append([]byte("BURROWFS"), tfs...), got)

	res, rpcErr = convert()
	require.Nil(t, rpcErr)
	require.False(t, res.Converted, "a Burrow volume is left as it is")

	_, rpcErr = e.s.handleVolumeConvert(context.Background(), rawParams(t, api.VolumeConvertParams{Name: "missing"}))
	require.NotNil(t, rpcErr)
	require.Equal(t, api.CodeNotFound, rpcErr.Code)
}
