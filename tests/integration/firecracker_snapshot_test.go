//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/network"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/snapshot"
	"github.com/AitorConS/jerboa/internal/tools"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/stretchr/testify/require"
)

// snapshotGuest keeps a counter in memory and mirrors it to a file on its
// root disk, so a restore shows whether memory and disk came back from the
// same instant.
const snapshotGuest = `package main

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
)

func main() {
	var mu sync.Mutex
	n := 0
	http.HandleFunc("/incr", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		n++
		if err := os.WriteFile("/data/counter", []byte(strconv.Itoa(n)), 0o600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, n)
	})
	http.HandleFunc("/count", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		disk, _ := os.ReadFile("/data/counter")
		fmt.Fprintf(w, "memory=%d disk=%s", n, disk)
	})
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	if err := http.ListenAndServe(":8080", nil); err != nil {
		panic(err)
	}
}
`

// TestFirecrackerSnapshotRestoresInPlace takes a snapshot of a running Linux
// Firecracker VM, changes its state, stops it and restores it: the guest
// resumes without rebooting, with the memory and root disk of the capture,
// behind the same published port.
func TestFirecrackerSnapshotRestoresInPlace(t *testing.T) {
	fcBin, kernel := requireFirecracker(t)
	requireTAPNetworking(t)
	require.NoError(t, network.InstallGuard(netconst.DNSAnycastIP, network.GuardOptions{}), "install nftables")

	storeDir := t.TempDir()
	imgStore, err := image.NewStore(filepath.Join(storeDir, "images"))
	require.NoError(t, err)
	src := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(src, []byte(snapshotGuest), 0o600))
	guestBin := filepath.Join(t.TempDir(), "snapshot-guest")
	require.NoError(t, buildLinuxBinary(src, guestBin), "build guest binary")
	mkfsRun, err := tools.ResolveMkfs(context.Background(), localToolsDir(t, storeDir), "")
	require.NoError(t, err, "resolve mkfs")
	_, err = image.NewBuilder(imgStore).Build(context.Background(), image.BuildConfig{
		Name:       "fc-snapshot",
		Tag:        "latest",
		BinaryPath: guestBin,
		PkgFiles:   []pkg.File{{GuestPath: "data", IsDir: true}},
		MkfsRun:    mkfsRun,
		Memory:     "256M",
		CPUs:       1,
	})
	require.NoError(t, err, "build guest image")
	_, diskPath, err := imgStore.Get("fc-snapshot:latest")
	require.NoError(t, err)

	snaps, err := snapshot.Open(filepath.Join(storeDir, "snapshots"), snapshot.Limits{MaxCount: 4, MaxBytes: 4 << 30})
	require.NoError(t, err)
	mgr := vm.NewFirecrackerManager(fcBin, kernel, vm.WithFCDiskDir(t.TempDir()), vm.WithFCSnapshotStore(snaps))
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	socket := filepath.Join(os.TempDir(), fmt.Sprintf("jerboad-fc-snapshot-%d.sock", os.Getpid()))
	srv, err := apiserver.NewServer(mgr, netStore, socket, nil, "", nil)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()
	client := dialWithRetry(t, socket)
	defer func() { _ = client.Close() }()

	_, err = client.NetworkCreate(ctx, "fcsnap0", "10.124.0.0/24", "bridge")
	require.NoError(t, err)
	defer func() { _ = client.NetworkRemove(ctx, "fcsnap0") }()

	const hostPort = 18093
	base := fmt.Sprintf("http://127.0.0.1:%d", hostPort)
	info, err := client.Run(ctx, api.RunParams{
		ImagePath: diskPath,
		// An odd size: the runner may reserve huge pages, and Firecracker
		// restores huge-page guests only through a page-fault handler, so
		// such VMs are refused (covered by the unit tests).
		Memory:      "255M",
		CPUs:        1,
		NetworkName: "fcsnap0",
		IPAddress:   "10.124.0.2",
		PortMaps:    []api.PortMapSpec{{HostPort: hostPort, GuestPort: 8080, Protocol: "tcp"}},
	})
	require.NoError(t, err)
	id := info.ID
	defer func() {
		_ = client.Stop(context.Background(), id, true)
		_ = client.Remove(context.Background(), id)
	}()
	if !waitForHTTP(t, ctx, client, id, base+"/", 90*time.Second) {
		dumpVMLogs(t, client, id, "first boot")
		t.Fatal("guest HTTP server never became ready")
	}
	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(base + path) //nolint:noctx // test helper
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		return string(body)
	}
	for range 3 {
		get("/incr")
	}
	require.Equal(t, "memory=3 disk=3", get("/count"))

	start := time.Now()
	snap, err := client.SnapshotCreate(ctx, id, "warm")
	require.NoError(t, err, "snapshot create")
	t.Logf("snapshot create took %s (%d bytes)", time.Since(start).Round(time.Millisecond), snap.SizeBytes)
	require.Equal(t, "firecracker", snap.Backend)
	require.Equal(t, 3, snap.Components)

	// The VM was resumed and goes on from where it was.
	require.Equal(t, "4", get("/incr"))
	require.NoError(t, client.Stop(ctx, id, false))
	require.Eventually(t, func() bool {
		g, err := client.Get(ctx, id)
		return err == nil && g.State == "stopped"
	}, 60*time.Second, 100*time.Millisecond)

	start = time.Now()
	restored, err := client.SnapshotRestore(ctx, id, "warm")
	if err != nil {
		dumpVMLogs(t, client, id, "restore")
	}
	require.NoError(t, err, "snapshot restore")
	t.Logf("snapshot restore took %s", time.Since(start).Round(time.Millisecond))
	require.Equal(t, id, restored.ID, "restore is in place")
	require.Equal(t, "running", restored.State)
	if !waitForHTTP(t, ctx, client, id, base+"/", 30*time.Second) {
		dumpVMLogs(t, client, id, "after restore")
		t.Fatal("restored guest does not answer on its published port")
	}
	require.Equal(t, "memory=3 disk=3", get("/count"), "memory and disk are those of the capture")
	require.Equal(t, "4", get("/incr"))

	require.NoError(t, client.Stop(ctx, id, false))
	require.Eventually(t, func() bool {
		g, err := client.Get(ctx, id)
		return err == nil && g.State == "stopped"
	}, 60*time.Second, 100*time.Millisecond)
	require.NoError(t, client.SnapshotRemove(ctx, "warm"))
	list, err := client.SnapshotList(ctx)
	require.NoError(t, err)
	require.Empty(t, list)
}
