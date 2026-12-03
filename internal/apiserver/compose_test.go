//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
	"github.com/stretchr/testify/require"
)

func startComposeServer(t *testing.T, enable bool) (*api.Client, *vm.MockManager, string) {
	t.Helper()
	mgr := vm.NewMockManager()
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	s, err := NewServer(mgr, netStore, "tcp://127.0.0.1:0", nil, "test", nil)
	require.NoError(t, err)
	vols, err := volume.NewStore(t.TempDir())
	require.NoError(t, err)
	s.SetVolumeStore(vols)
	s.EnableVolumeFormatResolver(func(context.Context) (volume.Formatter, error) {
		return func(context.Context, string, string, int64) error { return nil }, nil
	})
	storeDir := t.TempDir()
	if enable {
		store, err := compose.OpenStore(storeDir)
		require.NoError(t, err)
		s.SetComposeStore(store)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = s.Serve(ctx) }()
	c, err := api.DialWithToken("tcp://"+s.listener.Addr().String(), "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, mgr, storeDir
}

func TestComposeRPCs(t *testing.T) {
	c, mgr, storeDir := startComposeServer(t, true)
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app.img"), []byte("disk"), 0o600))
	file := "services:\n  db:\n    image: ./app.img\n    volumes: [\"data:/data\"]\n  web:\n    image: ./app.img\n    depends_on: [db]\nvolumes:\n  data:\n    size: 1M\n"
	const project = "/home/me/app/.jerboa-compose-01.json"

	res, err := c.ComposeUp(ctx, api.ComposeUpParams{Project: project, Name: "/home/me/app/compose.yaml", Dir: dir, File: file})
	require.NoError(t, err)
	require.NotEmpty(t, res.Events)
	require.Len(t, mgr.List(), 2)
	for _, v := range mgr.List() {
		require.Equal(t, filepath.Join(dir, "app.img"), v.Cfg.ImagePath, "relative images resolve against the compose file's directory")
	}

	p, err := c.ComposeGet(ctx, project)
	require.NoError(t, err)
	require.Equal(t, "/home/me/app/compose.yaml", p.Name)
	require.Len(t, p.Services, 2)
	require.Equal(t, []string{compose.ScopePrefix(project) + "data"}, p.Volumes)
	all, err := c.ComposeList(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)

	_, err = c.ComposeUp(ctx, api.ComposeUpParams{Project: project, Dir: dir, File: file})
	require.ErrorContains(t, err, "already has state")

	_, err = c.ComposeDown(ctx, api.ComposeDownParams{Project: project, Volumes: true})
	require.NoError(t, err)
	require.Empty(t, mgr.List())
	_, err = c.VolumeGet(ctx, compose.ScopePrefix(project)+"data")
	require.True(t, api.IsNotFound(err), "down --volumes removes the project's volume")
	entries, err := os.ReadDir(storeDir)
	require.NoError(t, err)
	require.Empty(t, entries)

	_, err = c.ComposeDown(ctx, api.ComposeDownParams{Project: project})
	require.True(t, api.IsNotFound(err))
	_, err = c.ComposeGet(ctx, project)
	require.True(t, api.IsNotFound(err))
}

func TestComposeRPCsRefuseBadInput(t *testing.T) {
	c, mgr, _ := startComposeServer(t, true)
	ctx := context.Background()
	cases := map[string]api.ComposeUpParams{
		"no project":      {File: "services:\n  a:\n    image: x:1\n"},
		"bad yaml":        {Project: "p", File: "services: ["},
		"invalid compose": {Project: "p", File: "services:\n  a: {}\n"},
		"huge file":       {Project: "p", File: strings.Repeat("#", compose.MaxFileSize+1)},
		"control chars":   {Project: "p\n", File: "services:\n  a:\n    image: x:1\n"},
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := c.ComposeUp(ctx, p)
			var rpc *api.RPCError
			require.ErrorAs(t, err, &rpc)
			require.Equal(t, -32602, rpc.Code)
			require.Empty(t, mgr.List())
		})
	}
	_, err := c.ComposeImport(ctx, api.ComposeState{Project: "p", Services: map[string]string{}, CreatedVolumes: []string{"pgdata"}})
	require.ErrorContains(t, err, "not one of this project's")
}

func TestComposeRPCsDisabledWithoutStore(t *testing.T) {
	c, _, _ := startComposeServer(t, false)
	_, err := c.ComposeList(context.Background())
	var rpc *api.RPCError
	require.ErrorAs(t, err, &rpc)
	require.Equal(t, -32000, rpc.Code, "the method exists; its store does not")
	require.Contains(t, rpc.Message, "compose store is unavailable")
}

// An up that fails part-way answers with the steps it took and the error,
// and the half it started is recorded for down.
func TestComposeUpFailsPartWay(t *testing.T) {
	c, mgr, _ := startComposeServer(t, true)
	ctx := context.Background()
	disk := filepath.Join(t.TempDir(), "app.img")
	require.NoError(t, os.WriteFile(disk, []byte("disk"), 0o600))
	file := "services:\n  db:\n    image: " + disk + "\n  web:\n    image: missing:latest\n    depends_on: [db]\n"
	res, err := c.ComposeUp(ctx, api.ComposeUpParams{Project: "p", File: file})
	require.NoError(t, err)
	require.Contains(t, res.Error, `service "web"`)
	last := res.Events[len(res.Events)-1]
	require.Equal(t, api.ComposeEvent{Kind: "service-started", Name: "db", ID: last.ID}, last)

	p, err := c.ComposeGet(ctx, "p")
	require.NoError(t, err)
	require.Len(t, p.Services, 1)
	require.Equal(t, last.ID, p.Services[0].ID)

	res, err = c.ComposeDown(ctx, api.ComposeDownParams{Project: "p"})
	require.NoError(t, err)
	require.Empty(t, res.Error)
	require.Empty(t, mgr.List(), "down removes the service that was started")
}

// The daemon refuses an image path that is an ELF binary for every client:
// compose up as well as run.
func TestRunRefusesELFImages(t *testing.T) {
	c, mgr, _ := startComposeServer(t, true)
	ctx := context.Background()
	dir := t.TempDir()
	elf := filepath.Join(dir, "server")
	require.NoError(t, os.WriteFile(elf, []byte("\x7fELF\x02\x01\x01\x00rest"), 0o600))

	_, err := c.Run(ctx, api.RunParams{ImagePath: elf})
	require.ErrorContains(t, err, "is an ELF binary, not a bootable disk image")

	res, err := c.ComposeUp(ctx, api.ComposeUpParams{Project: "/home/me/elf/.jerboa-compose-03.json", Dir: dir, File: "services:\n  api:\n    image: ./server\n"})
	if err == nil {
		err = errors.New(res.Error)
	}
	require.ErrorContains(t, err, "is an ELF binary, not a bootable disk image")
	require.Empty(t, mgr.List())
}
