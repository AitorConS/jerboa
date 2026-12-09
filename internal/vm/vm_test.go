//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// --- state machine tests ---

func TestVM_transition_valid(t *testing.T) {
	cases := []struct {
		name string
		from State
		to   State
	}{
		{"created→starting", StateCreated, StateStarting},
		{"starting→running", StateStarting, StateRunning},
		{"starting→stopped", StateStarting, StateStopped},
		{"running→stopping", StateRunning, StateStopping},
		{"running→stopped", StateRunning, StateStopped},
		{"stopping→stopped", StateStopping, StateStopped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := &VM{ID: "test", State: tc.from, done: make(chan struct{})}
			require.NoError(t, v.transition(tc.to))
			require.Equal(t, tc.to, v.GetState())
		})
	}
}

func TestVM_transition_invalid(t *testing.T) {
	cases := []struct {
		from State
		to   State
	}{
		{StateCreated, StateRunning},
		{StateCreated, StateStopped},
		{StateRunning, StateCreated},
		{StateStopped, StateRunning},
		{StateStopped, StateStarting},
	}
	for _, tc := range cases {
		v := &VM{ID: "test", State: tc.from, done: make(chan struct{})}
		err := v.transition(tc.to)
		require.ErrorIs(t, err, ErrInvalidTransition,
			"transition %s → %s must be rejected as invalid", tc.from, tc.to)
		require.Equal(t, tc.from, v.GetState(), "a rejected transition must not change state")
	}
}

func TestVM_done_closed_on_stopped(t *testing.T) {
	v := &VM{ID: "test", State: StateRunning, done: make(chan struct{})}
	require.NoError(t, v.transition(StateStopped))
	select {
	case <-v.Done():
	default:
		t.Fatal("done channel not closed after StateStopped")
	}
}

// --- Store tests ---

func TestStore_Create(t *testing.T) {
	s := NewStore()
	v, err := s.Create(faultCfg(t))
	require.NoError(t, err)
	require.NotEmpty(t, v.ID)
	require.Equal(t, StateCreated, v.GetState())
}

func TestStore_Get(t *testing.T) {
	s := NewStore()
	v, err := s.Create(faultCfg(t))
	require.NoError(t, err)
	got, err := s.Get(v.ID)
	require.NoError(t, err)
	require.Equal(t, v.ID, got.ID)
}

func TestStore_GetNotFound(t *testing.T) {
	s := NewStore()
	_, err := s.Get("nonexistent")
	require.Error(t, err)
}

func TestStore_List(t *testing.T) {
	s := NewStore()
	_, err := s.Create(faultCfg(t))
	require.NoError(t, err)
	_, err = s.Create(faultCfg(t))
	require.NoError(t, err)
	require.Len(t, s.List(), 2)
}

func TestStore_Remove(t *testing.T) {
	s := NewStore()
	v, err := s.Create(faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, s.Remove(v.ID))
	require.Empty(t, s.List())
}

func TestStore_RemoveNotFound(t *testing.T) {
	s := NewStore()
	require.Error(t, s.Remove("nonexistent"))
}

// --- Manager tests (with injected fake command) ---

func TestManager_Create(t *testing.T) {
	mgr := fakeManager(t, false)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NotEmpty(t, v.ID)
	require.Equal(t, StateCreated, v.GetState())
}

func TestManager_Remove_not_stopped(t *testing.T) {
	mgr := fakeManager(t, false)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, v.transition(StateStarting))
	require.Error(t, mgr.Remove(context.Background(), v.ID))
}

func TestManager_Start_transitions_to_running(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.Equal(t, StateRunning, v.GetState())

	require.NoError(t, mgr.Stop(context.Background(), v.ID))
	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("VM did not stop")
	}
}

func TestManager_Stop_transitions_to_stopped(t *testing.T) {
	mgr := fakeManager(t, true)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	require.NoError(t, mgr.Start(context.Background(), v.ID))
	require.NoError(t, mgr.Stop(context.Background(), v.ID))

	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("VM did not stop after kill")
	}
	require.Equal(t, StateStopped, v.GetState())
}

func TestManager_process_exit_stops_vm(t *testing.T) {
	mgr := fakeManager(t, false) // exits immediately
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	require.NoError(t, mgr.Start(context.Background(), v.ID))

	select {
	case <-v.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("VM did not reach StateStopped after process exit")
	}
	require.Equal(t, StateStopped, v.GetState())
}

func TestManager_Remove_after_stop(t *testing.T) {
	mgr := fakeManager(t, false)
	v, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	require.NoError(t, mgr.Start(context.Background(), v.ID))
	<-v.Done()

	require.NoError(t, mgr.Remove(context.Background(), v.ID))
	require.Empty(t, mgr.List())
}

func TestManager_List(t *testing.T) {
	mgr := fakeManager(t, true)
	_, err := mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	_, err = mgr.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.Len(t, mgr.List(), 2)
}
