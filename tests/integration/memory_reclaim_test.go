//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/tools"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/stretchr/testify/require"
)

// reclaimSize is what the guest allocates and frees, in bytes.
const reclaimSize = 256 << 20

// reclaimGuest touches reclaimSize bytes of anonymous memory, holds them long
// enough for the host to see them in the VMM's RSS, then unmaps them and
// stays up so the host can watch the RSS fall.
const reclaimGuest = `package main

import (
	"fmt"
	"syscall"
	"time"
)

func main() {
	const size = %d
	mem, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		panic(err)
	}
	for i := 0; i < size; i += 4096 {
		mem[i] = 1
	}
	fmt.Println("RECLAIM_ALLOCATED")
	time.Sleep(10 * time.Second)
	if err := syscall.Munmap(mem); err != nil {
		panic(err)
	}
	fmt.Println("RECLAIM_FREED")
	for {
		time.Sleep(time.Hour)
	}
}
`

// TestMemoryReclaim verifies that memory a guest frees goes back to the host:
// the hypervisor process's RSS, as jerboa stats reports it, falls by most of
// what the guest unmapped, through the guest kernel's virtio-balloon free page
// reporting. With --memory-reclaim=false it must stay up, which shows the
// drop comes from the balloon and not from the host reclaiming on its own.
func TestMemoryReclaim(t *testing.T) {
	storeDir := t.TempDir()
	imgStore, err := image.NewStore(filepath.Join(storeDir, "images"))
	require.NoError(t, err)
	src := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(src, []byte(fmt.Sprintf(reclaimGuest, reclaimSize)), 0o600))
	guestBin := filepath.Join(t.TempDir(), "reclaim-guest")
	require.NoError(t, buildLinuxBinary(src, guestBin), "build guest binary")
	mkfsRun, err := tools.ResolveMkfs(context.Background(), localToolsDir(t, storeDir), "")
	require.NoError(t, err, "resolve mkfs")
	_, err = image.NewBuilder(imgStore).Build(context.Background(), image.BuildConfig{
		Name:       "reclaim",
		Tag:        "latest",
		BinaryPath: guestBin,
		MkfsRun:    mkfsRun,
		Memory:     "512M",
		CPUs:       1,
	})
	require.NoError(t, err, "build guest image")
	_, diskPath, err := imgStore.Get("reclaim:latest")
	require.NoError(t, err)

	t.Run("firecracker", func(t *testing.T) {
		fcBin, kernel := requireFirecracker(t)
		newMgr := func() vm.Manager {
			return vm.NewFirecrackerManager(fcBin, kernel, vm.WithFCDiskDir(t.TempDir()))
		}
		runReclaim(t, newMgr, diskPath, true)
		t.Run("off", func(t *testing.T) { runReclaim(t, newMgr, diskPath, false) })
	})
	t.Run("qemu", func(t *testing.T) {
		requireQEMU(t)
		if !vm.QEMUSupportsMemoryReclaim(defaultQEMU) {
			t.Skip("this QEMU's balloon device lacks free page reporting or the vectors property")
		}
		runReclaim(t, func() vm.Manager { return vm.NewQEMUManager(defaultQEMU) }, diskPath, true)
	})
}

func runReclaim(t *testing.T, newMgr func() vm.Manager, diskPath string, reclaim bool) {
	prev := vm.MemoryReclaim()
	vm.SetMemoryReclaim(reclaim)
	t.Cleanup(func() { vm.SetMemoryReclaim(prev) })

	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	socket := filepath.Join(os.TempDir(), fmt.Sprintf("jerboad-reclaim-%d-%d.sock", os.Getpid(), time.Now().UnixNano()))
	srv, err := apiserver.NewServer(newMgr(), netStore, socket, nil, "", nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	client := dialWithRetry(t, socket)
	defer func() { _ = client.Close() }()

	info, err := client.Run(ctx, api.RunParams{ImagePath: diskPath, Memory: "512M", CPUs: 1})
	require.NoError(t, err)
	defer func() {
		_ = client.Stop(ctx, info.ID, true)
		require.Eventually(t, func() bool {
			g, err := client.Get(ctx, info.ID)
			return err == nil && g.State == "stopped"
		}, 60*time.Second, 100*time.Millisecond)
		_ = client.Remove(ctx, info.ID)
	}()

	waitLog := func(want string) {
		t.Helper()
		var logs string
		if !assertEventually(func() bool {
			l, err := client.Logs(ctx, info.ID)
			logs = l.Logs
			return err == nil && strings.Contains(logs, want)
		}, 90*time.Second) {
			t.Fatalf("guest never logged %q; console:\n%s", want, logs)
		}
	}
	rss := func() int64 {
		t.Helper()
		s, err := client.Stats(ctx, info.ID)
		require.NoError(t, err)
		require.Equal(t, "procfs", s.Source, "stats must come from the hypervisor process")
		return s.MemBytes
	}

	waitLog("RECLAIM_ALLOCATED")
	peak := rss()
	require.GreaterOrEqual(t, peak, int64(reclaimSize),
		"the hypervisor's RSS must include the memory the guest touched (huge page backing is not counted in RSS)")
	waitLog("RECLAIM_FREED")

	// The guest reports freed memory 2 seconds after it is freed; give it
	// several report cycles before deciding.
	const window = 20 * time.Second
	target := peak - reclaimSize*3/4
	var last int64
	dropped := assertEventually(func() bool {
		last = rss()
		return last <= target
	}, window)
	t.Logf("reclaim=%v: RSS %d MiB with the guest memory touched, %d MiB after it was freed",
		reclaim, peak>>20, last>>20)
	if reclaim {
		require.True(t, dropped, "RSS stayed at %d MiB, above %d MiB, %s after the guest freed %d MiB",
			last>>20, target>>20, window, reclaimSize>>20)
	} else {
		require.False(t, dropped, "RSS fell to %d MiB with memory reclaim off", last>>20)
	}
}
