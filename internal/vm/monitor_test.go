//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestManager_Start_AttachMode(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), attachCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.Equal(t, StateRunning, v.GetState())
	v.mu.RLock()
	reader := v.logPipeReader
	writer := v.logPipeWriter
	v.mu.RUnlock()
	require.NotNil(t, reader)
	require.NotNil(t, writer)
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	<-v.Done()
}

// With no private runtime dir to put the API socket in, Start refuses the VM
// instead of using a directory someone else controls.
func TestManager_Start_NoPrivateRuntimeDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores the read-only temp dir this test relies on")
	}
	runtimeDir.mu.Lock()
	saved := runtimeDir.path
	runtimeDir.path = ""
	runtimeDir.mu.Unlock()
	t.Cleanup(func() {
		runtimeDir.mu.Lock()
		runtimeDir.path = saved
		runtimeDir.mu.Unlock()
	})
	// A short base: the API socket in it must fit macOS's 104-byte limit.
	base, err := os.MkdirTemp("/tmp", "jrt")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	require.NoError(t, os.Symlink(t.TempDir(), expectedRuntimeDir(base, os.Getuid())))
	require.NoError(t, os.Chmod(base, 0o500))
	t.Cleanup(func() { _ = os.Chmod(base, 0o700) })
	t.Setenv("TMPDIR", base)

	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	err = mgr.Start(context.Background(), v.ID)
	require.ErrorContains(t, err, "runtime dir")
	require.Equal(t, StateCreated, v.GetState())

	// Nothing was cached: once the temp dir is usable again, Start works.
	require.NoError(t, os.Chmod(base, 0o700))
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	<-v.Done()
}

// An attach-mode VM whose console nobody reads is still reaped when the VMM
// exits: the guest's output must not block the monitor.
func TestManager_AttachWithoutReader_StillStops(t *testing.T) {
	// Far more output than any pipe buffer, then a clean exit.
	mgr := newFakeSparkManager(t, fakeVMM("flood"))
	v, err := mgr.Create(context.Background(), attachCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	select {
	case <-v.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("attach-mode VM never reached stopped with no console reader")
	}
	require.Equal(t, StateStopped, v.GetState())

	// A client attaching late still gets the newest output and the end.
	got, err := io.ReadAll(v.AttachSession().Reader)
	require.NoError(t, err)
	require.LessOrEqual(t, len(got), attachPipeMaxBytes)
	require.True(t, strings.HasSuffix(string(got), "last-line\n"))
}

func TestManager_Start_StoreSave(t *testing.T) {
	store := NewMemoryStore()
	mgr := newFakeSparkManager(t, fakeVMM("block"), WithFCStore(store))
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.Equal(t, StateRunning, v.GetState())
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	<-v.Done()
}

func TestManager_Kill_ProcessKillFails(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	swapProc(t, v, &mockProcess{killErr: os.ErrProcessDone})
	require.NoError(t, mgr.Kill(context.Background(), v.ID))
}

func TestManager_Kill_ProcessKillRealError(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	swapProc(t, v, &mockProcess{killErr: syscall.ENOENT})
	err = mgr.Kill(context.Background(), v.ID)
	require.Error(t, err)
}

func TestMonitor_ExplicitStop_NoRestart(t *testing.T) {
	// Use a blocking fake process so the VM stays running until we explicitly
	// stop it. A non-blocking fake exits on its own, which the monitor treats as
	// a crash and — under RestartAlways with no retry cap — restarts forever,
	// leaking a perpetual chain of backoff-sleeping restart goroutines into
	// later tests (which -shuffle=on then attributes to an unrelated test's
	// goleak check).
	mgr := fakeManager(t, true)
	ctx := context.Background()
	cfg := faultCfg(t)
	cfg.Restart = RestartConfig{Policy: RestartAlways}
	v, err := mgr.Create(ctx, cfg)
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx, v.ID))
	// Safety net: if the explicit Stop below errors or the Done wait times out,
	// the test aborts while this blocking VM is still under RestartAlways (no
	// retry cap), which would leak restart goroutines into later shuffled tests.
	// Stop it on the way out unless it already stopped.
	t.Cleanup(func() {
		select {
		case <-v.Done():
			return
		default:
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mgr.Stop(cleanupCtx, v.ID)
	})

	// An explicit Stop sets the explicit-stop flag the monitor checks, so the
	// RestartAlways policy is overridden and no replacement is spawned.
	require.NoError(t, mgr.Stop(ctx, v.ID))
	select {
	case <-v.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("VM did not stop")
	}
	require.Equal(t, StateStopped, v.GetState())
	require.Equal(t, 0, v.GetRestartCount(), "explicitly stopped VM must not restart")
}

func TestManager_Stop_ContextCancel(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = mgr.Stop(ctx, v.ID)
	select {
	case <-v.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("VM did not stop")
	}
}

func TestManager_Start_LogCapture(t *testing.T) {
	mgr := fakeManager(t, false)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	<-v.Done()
}

func TestHealthChecker_Run_DoneStops(t *testing.T) {
	// Scope the leak check to the run goroutine this test starts below, so a
	// goroutine leaked by an unrelated test under -shuffle=on is not
	// misattributed here.
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	hc := NewHealthChecker()
	done := make(chan struct{})
	p := &healthProbe{
		vm: &VM{
			ID:    "done-stop",
			Cfg:   Config{PortMaps: []PortMap{{HostPort: 1, GuestPort: 80, Protocol: ProtocolTCP}}},
			State: StateRunning,
			done:  make(chan struct{}),
		},
		cfg:  HealthCheckConfig{Type: "tcp", Port: 1, Interval: 10 * time.Millisecond, Timeout: 10 * time.Millisecond, Retries: 1},
		done: done,
	}
	hc.mu.Lock()
	hc.probes["done-stop"] = p
	hc.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		hc.run(context.Background(), p)
	}()

	// Closing the probe's done channel must stop the run goroutine. The explicit
	// timeout turns a stuck goroutine into a clear failure instead of a hang.
	close(done)
	waitOrTimeout(t, &wg, 2*time.Second)
}

func attachCfg(t *testing.T) Config {
	t.Helper()
	cfg := faultCfg(t)
	cfg.Attach = true
	return cfg
}

// swapProc stands p in for v's process and kills the real one when the test
// ends, so the fake VMM it replaced does not outlive the test.
func swapProc(t *testing.T, v *VM, p process) {
	t.Helper()
	v.mu.Lock()
	real := v.proc
	v.proc = p
	v.mu.Unlock()
	t.Cleanup(func() {
		if real != nil {
			_ = real.kill()
		}
	})
}
