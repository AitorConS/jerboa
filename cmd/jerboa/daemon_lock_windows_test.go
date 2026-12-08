//go:build windows

package main

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Commands that start or stop the daemon at once take turns: never two
// inside at the same time, and every one of them gets its turn.
func TestDaemonLifecycleLockAdmitsOneAtATime(t *testing.T) {
	dir := t.TempDir()
	var inside, most, done atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := lockDaemonLifecycle(context.Background(), dir, 30*time.Second)
			if !assertNoError(t, err) {
				return
			}
			n := inside.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond) // hold it while the others try
			inside.Add(-1)
			unlock()
			done.Add(1)
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), most.Load(), "two commands held the lock together")
	require.Equal(t, int32(8), done.Load())
}

// A command that waits too long is told why, and the lock is free for the
// next one once its holder lets go.
func TestDaemonLifecycleLockTellsAWaiterWhoHoldsIt(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDaemonLifecycle(context.Background(), dir, time.Second)
	require.NoError(t, err)

	_, err = lockDaemonLifecycle(context.Background(), dir, 300*time.Millisecond)
	require.ErrorContains(t, err, "another jerboa command has been starting or stopping the daemon")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = lockDaemonLifecycle(ctx, dir, time.Minute)
	require.ErrorIs(t, err, context.Canceled)

	unlock()
	again, err := lockDaemonLifecycle(context.Background(), dir, time.Second)
	require.NoError(t, err)
	again()
}

// stop before any start has no data directory to lock, and must not make one.
func TestDaemonLifecycleLockWithoutADataDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	unlock, err := lockDaemonLifecycle(context.Background(), dir, time.Second)
	require.NoError(t, err)
	unlock()
	require.NoDirExists(t, dir)
}

func assertNoError(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Error(err)
		return false
	}
	return true
}
