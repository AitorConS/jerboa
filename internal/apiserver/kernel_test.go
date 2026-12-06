//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/stretchr/testify/require"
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
