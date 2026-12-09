//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm"
)

func TestAutoRemoveWaitsForAttachResult(t *testing.T) {
	ctx := context.Background()
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr}
	v, err := mgr.Create(ctx, vm.Config{Attach: true})
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx, v.ID))
	session := v.AttachSession()
	finished := make(chan struct{})
	go func() {
		s.autoRemoveSession(ctx, v, session)
		close(finished)
	}()
	require.NoError(t, mgr.Stop(ctx, v.ID))
	_, err = mgr.Get(v.ID)
	require.NoError(t, err, "a fast guest must survive until Attach receives its result")
	select {
	case <-finished:
		t.Fatal("auto-remove raced the attached result")
	default:
	}
	session.Finish()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("auto-remove did not finish after Attach")
	}
	_, err = mgr.Get(v.ID)
	require.Error(t, err)
}

func TestRemoveVMLease(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "manual"
		if automatic {
			name = "automatic"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, err := network.NewStore(t.TempDir())
			require.NoError(t, err)
			_, err = store.Create("bench", "10.100.0.0/29", "bridge")
			require.NoError(t, err)
			mgr := vm.NewMockManager()
			s := &Server{mgr: mgr, netStore: store}
			for range 10 {
				ip, err := store.AllocateIP("bench")
				require.NoError(t, err)
				v, err := mgr.Create(ctx, vm.Config{NetworkName: "bench", IPAddress: ip.String()})
				require.NoError(t, err)
				require.NoError(t, mgr.Start(ctx, v.ID))
				require.Error(t, s.removeVM(ctx, v.ID))
				require.ErrorIs(t, store.ReserveIP("bench", ip.String()), network.ErrIPAlreadyAllocated)
				require.NoError(t, mgr.Stop(ctx, v.ID))
				if automatic {
					s.autoRemove(ctx, v)
				} else {
					require.NoError(t, s.removeVM(ctx, v.ID))
				}
				require.NoError(t, store.ReserveIP("bench", ip.String()))
				require.NoError(t, store.ReleaseIP("bench", ip.String()))
			}
		})
	}
}

func TestRemoveVMFailureRetainsLease(t *testing.T) {
	store, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	_, err = store.Create("bench", "10.100.0.0/24", "bridge")
	require.NoError(t, err)
	ip, err := store.AllocateIP("bench")
	require.NoError(t, err)
	mgr := vm.NewMockManager()
	v, err := mgr.Create(context.Background(), vm.Config{NetworkName: "bench", IPAddress: ip.String()})
	require.NoError(t, err)
	mgr.RemoveFn = func(context.Context, string) error { return errors.New("disk failure") }
	s := &Server{mgr: mgr, netStore: store}
	require.ErrorContains(t, s.removeVM(context.Background(), v.ID), "disk failure")
	require.ErrorIs(t, store.ReserveIP("bench", ip.String()), network.ErrIPAlreadyAllocated)
}

func TestRemoveVMReleasesStaticIP(t *testing.T) {
	ctx := context.Background()
	store, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	_, err = store.Create("bench", "10.100.0.0/24", "bridge")
	require.NoError(t, err)
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr, netStore: store}
	const ip = "10.100.0.200"
	for range 3 {
		require.NoError(t, store.ReserveIP("bench", ip))
		v, err := mgr.Create(ctx, vm.Config{NetworkName: "bench", IPAddress: ip})
		require.NoError(t, err)
		require.NoError(t, mgr.Start(ctx, v.ID))
		require.NoError(t, mgr.Stop(ctx, v.ID))
		require.NoError(t, s.removeVM(ctx, v.ID))
	}
	require.NoError(t, store.ReserveIP("bench", ip))
}

// shortAutoRemoveRetries makes busy-VM retries of an automatic removal fast,
// giving up after retryFor.
func shortAutoRemoveRetries(t *testing.T, retryFor time.Duration) {
	t.Helper()
	oldMin, oldMax, oldFor := autoRemoveRetryMin, autoRemoveRetryMax, autoRemoveRetryFor
	autoRemoveRetryMin, autoRemoveRetryMax, autoRemoveRetryFor = time.Millisecond, 5*time.Millisecond, retryFor
	t.Cleanup(func() { autoRemoveRetryMin, autoRemoveRetryMax, autoRemoveRetryFor = oldMin, oldMax, oldFor })
}

// The VM's done channel closes while a Firecracker Stop still owns the VM:
// the auto-removal that wakes on it finds the VM busy and must try again
// once the stop has let go, not leave a --rm VM registered for good.
func TestAutoRemoveRetriesWhileVMBusy(t *testing.T) {
	shortAutoRemoveRetries(t, time.Minute)
	ctx := context.Background()
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr}
	v, err := mgr.Create(ctx, vm.Config{})
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx, v.ID))
	require.NoError(t, mgr.Stop(ctx, v.ID))
	calls := 0
	mgr.RemoveFn = func(context.Context, string) error {
		calls++
		if calls <= 3 {
			return fmt.Errorf("remove %s: %w: stop", v.ID, vm.ErrVMBusy)
		}
		return nil
	}
	s.autoRemove(ctx, v)
	require.Equal(t, 4, calls, "a busy VM must be removed once the other operation lets go")
}

// Another error is not retried, and a VM that stays busy is given up on
// after the bound: neither loops for ever.
func TestAutoRemoveGivesUp(t *testing.T) {
	for name, busy := range map[string]bool{"other error": false, "busy for ever": true} {
		t.Run(name, func(t *testing.T) {
			shortAutoRemoveRetries(t, 50*time.Millisecond)
			ctx := context.Background()
			mgr := vm.NewMockManager()
			s := &Server{mgr: mgr}
			v, err := mgr.Create(ctx, vm.Config{})
			require.NoError(t, err)
			require.NoError(t, mgr.Start(ctx, v.ID))
			require.NoError(t, mgr.Stop(ctx, v.ID))
			calls := 0
			mgr.RemoveFn = func(context.Context, string) error {
				calls++
				if busy {
					return fmt.Errorf("remove: %w: stop", vm.ErrVMBusy)
				}
				return errors.New("disk failure")
			}
			done := make(chan struct{})
			go func() { s.autoRemove(ctx, v); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("auto-remove did not give up")
			}
			if busy {
				require.Greater(t, calls, 1)
			} else {
				require.Equal(t, 1, calls)
			}
			require.Len(t, mgr.List(), 1)
		})
	}
}

// A daemon that is stopping does not wait for a busy VM.
func TestAutoRemoveStopsWithDaemon(t *testing.T) {
	shortAutoRemoveRetries(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr}
	v, err := mgr.Create(ctx, vm.Config{})
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx, v.ID))
	require.NoError(t, mgr.Stop(ctx, v.ID))
	mgr.RemoveFn = func(context.Context, string) error {
		cancel()
		return fmt.Errorf("remove: %w: stop", vm.ErrVMBusy)
	}
	done := make(chan struct{})
	go func() { s.autoRemove(ctx, v); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("auto-remove kept retrying after the daemon stopped")
	}
}

// A retry removes the registration that asked for it, never another VM its
// ID resolves to once that registration is gone (a VM named after it).
func TestAutoRemoveRetryLeavesOtherVMAlone(t *testing.T) {
	shortAutoRemoveRetries(t, time.Minute)
	ctx := context.Background()
	mgr := vm.NewMockManager()
	s := &Server{mgr: mgr}
	v, err := mgr.Create(ctx, vm.Config{})
	require.NoError(t, err)
	require.NoError(t, mgr.Start(ctx, v.ID))
	require.NoError(t, mgr.Stop(ctx, v.ID))
	other, err := mgr.Create(ctx, vm.Config{Name: v.ID})
	require.NoError(t, err)
	replaced := false
	mgr.GetFn = func(string) (*vm.VM, error) {
		if replaced {
			return other, nil
		}
		return v, nil
	}
	calls := 0
	mgr.RemoveFn = func(context.Context, string) error {
		calls++
		replaced = true
		return fmt.Errorf("remove: %w: stop", vm.ErrVMBusy)
	}
	s.autoRemove(ctx, v)
	require.Equal(t, 1, calls, "the VM that now answers to the old ID must not be removed")
}
