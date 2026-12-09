//go:build linux || (darwin && arm64)

package vm

import (
	"context"
	"errors"
	"os"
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
// the saves failOn picks.
type recordingStore struct {
	Store
	mu     sync.Mutex
	saves  []savedState
	failOn func(savedState) bool
}

func (s *recordingStore) Save(v *VM) error {
	saved := savedState{v.GetState(), vmPID(v)}
	err := errors.New("injected disk failure")
	if s.failOn == nil || !s.failOn(saved) {
		err = s.Store.Save(v)
	}
	// Noted once the write is over, so a test that waits for a save does
	// not go on while it is still being written.
	s.mu.Lock()
	s.saves = append(s.saves, saved)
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

	var starting []savedState
	for _, s := range store.saved() {
		if s.state == StateStarting {
			starting = append(starting, s)
		}
	}
	require.Len(t, starting, 2, "the VM was not recorded as starting before and after its VMM was launched")
	// Recorded before the launch, so a daemon that dies before it records
	// the pid leaves a VM whose VMM the next one looks for:
	// TestRecover_EndsTheVMMOfAStartThatWasNotRecorded.
	assert.Zero(t, starting[0].pid, "a pid was recorded before the VMM was launched")
	// A starting record that names a live VMM is adopted on the next start:
	// TestFaults_SurvivingHypervisorIsAdoptedAndStaysControllable.
	assert.Equal(t, vmPID(v), starting[1].pid, "the starting record does not name the VMM")
}

// A start whose VMM cannot be recorded does not leave the VMM running.
func TestStart_UnrecordableStartEndsTheVMM(t *testing.T) {
	store := &recordingStore{Store: NewFileStore(filepath.Join(t.TempDir(), "vms")),
		failOn: func(s savedState) bool { return s.state == StateStarting && s.pid > 0 }}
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

// A start that cannot be recorded before its VMM is launched launches none.
func TestStart_UnrecordableStartLaunchesNoVMM(t *testing.T) {
	store := &recordingStore{Store: NewFileStore(filepath.Join(t.TempDir(), "vms")),
		failOn: func(s savedState) bool { return s.state == StateStarting }}
	spawns := always("block")
	m := newFakeSparkManager(t, spawns.cmd, WithFCStore(store))
	v, err := m.Create(context.Background(), faultCfg(t))
	require.NoError(t, err)

	err = m.Start(context.Background(), v.ID)
	require.ErrorContains(t, err, "record start: injected disk failure")
	assert.Equal(t, StateStopped, v.GetState())
	assert.Zero(t, spawns.n.Load(), "a VMM was launched for a start that was not recorded")
}

// dyingStore is the registry of a daemon that dies the moment its VMM is
// launched: the save that would record the VMM's pid never reaches the disk,
// and the start that asked for it goes no further until released.
type dyingStore struct {
	Store
	died    chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *dyingStore) Save(v *VM) error {
	if v.GetState() == StateStarting && vmPID(v) > 0 {
		s.once.Do(func() { close(s.died) })
		<-s.release
		return errors.New("the daemon is dead")
	}
	return s.Store.Save(v)
}

// A daemon killed after it launched a VMM and before it recorded the VMM's
// pid leaves the VMM running. The next daemon must end it: nothing else
// knows of it, and it would outlive its VM.
func TestRecover_EndsTheVMMOfAStartThatWasNotRecorded(t *testing.T) {
	for _, kind := range []string{"file", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			var first Store
			var reopen func() Store
			switch kind {
			case "file":
				dir := t.TempDir()
				first = restored(t, dir)
				reopen = func() Store { return restored(t, dir) }
			case "sqlite":
				path := filepath.Join(t.TempDir(), "vms.db")
				first = restoredSQLite(t, path)
				reopen = func() Store { return restoredSQLite(t, path) }
			}
			store := &dyingStore{Store: first, died: make(chan struct{}), release: make(chan struct{})}
			m := newFakeSparkManager(t, fakeVMM("block"), WithFCStore(store))
			v, err := m.Create(context.Background(), faultCfg(t))
			require.NoError(t, err)
			started := make(chan error, 1)
			go func() { started <- m.Start(context.Background(), v.ID) }()
			t.Cleanup(func() {
				close(store.release)
				<-started
				waitDone(t, v)
			})
			select {
			case <-store.died:
			case <-time.After(30 * time.Second):
				t.Fatal("the VMM was never launched")
			}
			pid := vmPID(v)
			require.True(t, processOwnsVM(pid, v.ID), "the launched process is not the VM's VMM")

			// The next daemon opens the same registry.
			got, err := reopen().Get(v.ID)
			require.NoError(t, err)
			assert.Equal(t, StateStopped, got.GetState())
			assert.True(t, got.DaemonRecovered)
			assert.False(t, processAlive(pid), "the VMM of a start the daemon did not record outlived it")
			assert.NoFileExists(t, nativeFCSocketPath(v.ID))
		})
	}
}

// A start that fails before any VMM is launched (here its boot disk cannot
// be copied) records the VM as stopped: the starting record written before
// the launch does not stay on disk, where the next daemon would take it for
// a VM it had to recover.
func TestStart_FailureBeforeLaunchRecordsStopped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vms")
	spawns := always("block")
	m := newFakeSparkManager(t, spawns.cmd, WithFCStore(NewFileStore(dir)))
	cfg := faultCfg(t)
	v, err := m.Create(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, os.Remove(cfg.ImagePath))

	err = m.Start(context.Background(), v.ID)
	require.ErrorContains(t, err, "copy rootfs")
	assert.Zero(t, spawns.n.Load())
	assert.Equal(t, StateStopped, v.GetState())

	reopened := NewFileStore(dir)
	require.NoError(t, reopened.Restore())
	got, err := reopened.Get(v.ID)
	require.NoError(t, err)
	assert.Equal(t, StateStopped, got.GetState(), "the store kept the record of a start that never launched")
	assert.False(t, got.DaemonRecovered)
}
