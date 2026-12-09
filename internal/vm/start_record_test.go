//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savedState is what one Save persisted.
type savedState struct {
	state State
	pid   int
}

// recordingStore remembers every state it was asked to persist and can fail
// the save of one state.
type recordingStore struct {
	Store
	mu     sync.Mutex
	saves  []savedState
	failOn State
}

func (s *recordingStore) Save(v *VM) error {
	st := v.GetState()
	err := errors.New("injected disk failure")
	if st != s.failOn {
		err = s.Store.Save(v)
	}
	// Noted once the write is over, so a test that waits for a save does
	// not go on while it is still being written.
	s.mu.Lock()
	s.saves = append(s.saves, savedState{st, vmPID(v)})
	s.mu.Unlock()
	return err
}

// stopRecorded waits for the monitor, which records the stop on its own
// goroutine after done closes, so its write does not land in a directory
// the test is removing.
func (s *recordingStore) stopRecorded(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		saves := s.saved()
		return len(saves) > 0 && saves[len(saves)-1].state == StateStopped
	}, 10*time.Second, 5*time.Millisecond, "the stop was never recorded")
}

func (s *recordingStore) saved() []savedState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]savedState(nil), s.saves...)
}

// A daemon killed while a VM boots leaves its VMM running. The VMM's pid must
// be on disk by then, or the next daemon has no way to adopt or end it and
// the process outlives the VM.
func TestStart_RecordsTheVMMBeforeItIsReady(t *testing.T) {
	store := &recordingStore{Store: NewFileStore(filepath.Join(t.TempDir(), "vms"))}
	m := newFakeSparkManager(t, fakeVMM("block"), WithFCStore(store))
	v, err := m.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)
	require.NoError(t, m.Start(context.Background(), v.ID))
	t.Cleanup(func() {
		_ = m.Kill(context.Background(), v.ID)
		waitDone(t, v)
		store.stopRecorded(t)
	})

	var starting *savedState
	for _, s := range store.saved() {
		if s.state == StateStarting {
			starting = &s
			break
		}
	}
	require.NotNil(t, starting, "the VM was never recorded while it was starting")
	// A starting record that names a live VMM is adopted on the next start:
	// TestFaults_SurvivingHypervisorIsAdoptedAndStaysControllable.
	assert.Equal(t, vmPID(v), starting.pid, "the starting record does not name the VMM")
}

// A start whose VMM cannot be recorded does not leave the VMM running.
func TestStart_UnrecordableStartEndsTheVMM(t *testing.T) {
	store := &recordingStore{Store: NewFileStore(filepath.Join(t.TempDir(), "vms")), failOn: StateStarting}
	m := newFakeSparkManager(t, fakeVMM("block"), WithFCStore(store))
	v, err := m.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	err = m.Start(context.Background(), v.ID)
	require.ErrorContains(t, err, "record starting state: injected disk failure")
	waitDone(t, v)
	store.stopRecorded(t)
	assert.Equal(t, StateStopped, v.GetState())
	var pid int
	for _, s := range store.saved() {
		if s.state == StateStarting {
			pid = s.pid
		}
	}
	require.Positive(t, pid)
	assert.Eventually(t, func() bool { return !processAlive(pid) }, 10*time.Second, 20*time.Millisecond,
		"the VMM of a start that failed is still running")
}
