//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// BUG-008: --health-check dialed the host-published port, not the guest service.
// ---------------------------------------------------------------------------

func TestProbeTarget_UsesGuestServiceWhenIPPresent(t *testing.T) {
	// -p 18080:8080 with --health-check tcp:8080: the probe must reach the GUEST
	// service (guestIP:8080), not 127.0.0.1:8080 (the host side, where nothing of
	// this VM listens — the old behavior marked healthy VMs unhealthy).
	v := &VM{Cfg: Config{
		IPAddress: "10.100.0.5",
		PortMaps:  []PortMap{{HostPort: 18080, GuestPort: 8080, Protocol: ProtocolTCP}},
	}}
	require.Equal(t, "10.100.0.5:8080", probeTarget(v, &HealthCheckConfig{Type: "tcp", Port: 8080}))
	require.Equal(t, "http://10.100.0.5:8080/health",
		probeTarget(v, &HealthCheckConfig{Type: "http", Port: 8080, Path: "/health"}))
}

func TestProbeTarget_DefaultsToGuestPortOfFirstMap(t *testing.T) {
	v := &VM{Cfg: Config{IPAddress: "10.0.0.2", PortMaps: []PortMap{{HostPort: 9000, GuestPort: 80}}}}
	require.Equal(t, "10.0.0.2:80", probeTarget(v, &HealthCheckConfig{Type: "tcp"}))
}

func TestProbeTarget_CrossVMCollisionProbesOwnGuest(t *testing.T) {
	// Two VMs collide on the same host port but each serves on its own guest IP.
	// Each probe must target its OWN guest, so a host-port collision cannot make
	// one VM's health reflect the other's.
	a := &VM{Cfg: Config{IPAddress: "10.0.0.2", PortMaps: []PortMap{{HostPort: 19090, GuestPort: 8080}}}}
	b := &VM{Cfg: Config{IPAddress: "10.0.0.3", PortMaps: []PortMap{{HostPort: 19090, GuestPort: 8080}}}}
	cfg := &HealthCheckConfig{Type: "tcp", Port: 8080}
	require.Equal(t, "10.0.0.2:8080", probeTarget(a, cfg))
	require.Equal(t, "10.0.0.3:8080", probeTarget(b, cfg))
}

// ---------------------------------------------------------------------------
// BUG-009: --memory-max / --cpu-shares were silently ignored on cgroup failure.
// ---------------------------------------------------------------------------

func TestStart_ResourceLimitFailure_FailsRun(t *testing.T) {
	mgr := fakeManager(t, true)
	mgr.applyLimits = func(_ *VM, _ int) error { return fmt.Errorf("permission denied") }
	cfg := faultCfg(t)
	cfg.MemoryMax = 128 << 20
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	err = mgr.Start(context.Background(), v.ID)
	require.Error(t, err, "an unappliable resource limit must fail the run, not be silently ignored")
	require.Contains(t, err.Error(), "permission denied")
	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("aborted VM did not reach stopped")
	}
	require.Equal(t, StateStopped, v.GetState())
}

func TestStart_ResourceLimitApplied_Runs(t *testing.T) {
	mgr := fakeManager(t, true)
	var appliedPid int
	mgr.applyLimits = func(_ *VM, pid int) error { appliedPid = pid; return nil }
	cfg := faultCfg(t)
	cfg.CPUShares = 512
	v, err := mgr.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.Positive(t, appliedPid, "limits must be applied to the running hypervisor pid")
	require.Equal(t, StateRunning, v.GetState())
	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	<-v.Done()
}

// ---------------------------------------------------------------------------
// BUG-002: volumes that fail to mount lost data silently.
// ---------------------------------------------------------------------------

func TestDetectMountFailure(t *testing.T) {
	cases := []struct {
		log      string
		wantMP   string
		wantFail bool
	}{
		{"[0.019557] storage: mount point /data not found\n", "/data", true},
		{"storage: invalid mount point /var/lib/pg\n", "/var/lib/pg", true},
		{"[0.02] mounting volume at /data\nboot ok\n", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		mp, failed := detectMountFailure([]byte(tc.log))
		require.Equal(t, tc.wantFail, failed, "log=%q", tc.log)
		require.Equal(t, tc.wantMP, mp, "log=%q", tc.log)
	}
}

func TestWatchVolumeMounts_SurfacesFailureAsWarning(t *testing.T) {
	old := mountCheckInterval
	mountCheckInterval = 10 * time.Millisecond
	defer func() { mountCheckInterval = old }()

	v := &VM{ID: "mnt", done: make(chan struct{})}
	_, _ = v.logBuf.Write([]byte("[0.02] storage: mount point /data not found\n"))

	done := make(chan struct{})
	go func() { watchVolumeMounts(context.Background(), v); close(done) }()

	select {
	case <-done: // watcher returns after recording the warning
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not detect the mount failure")
	}
	warnings := v.Warnings()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "/data")
}

func TestWatchVolumeMounts_NoFailure_NoWarning(t *testing.T) {
	old := mountCheckInterval
	mountCheckInterval = 5 * time.Millisecond
	defer func() { mountCheckInterval = old }()

	v := &VM{ID: "ok", done: make(chan struct{})}
	_, _ = v.logBuf.Write([]byte("[0.02] mounting volume at /data\nvoltest boot\n"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { watchVolumeMounts(ctx, v); close(done) }()
	// Let it poll a few times, then stop it and confirm no warning was recorded.
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	require.Empty(t, v.Warnings(), "a VM whose volumes mounted must not be warned")
}
