package main

import (
	"context"
	"fmt"
	"time"
)

// daemonStop is the order in which a native daemon is stopped: ask it over
// its API, wait for its recorded process to end (and end it if it does not),
// then wait for the API to stop answering. Each step is a function so the
// decisions between them can be tested without a daemon.
type daemonStop struct {
	// pid is the recorded daemon process, or 0 when none is recorded.
	pid int
	// ask asks the daemon to shut down. reached reports whether its API
	// answered at all; err whether the request then failed.
	ask func(ctx context.Context) (reached bool, err error)
	// awaitExit waits for process pid to end and ends it after a while.
	// found reports whether pid was a live daemon process.
	awaitExit func(ctx context.Context, pid int) (found bool, err error)
	// healthy reports whether the daemon's API still answers.
	healthy func(ctx context.Context) bool
	// settle bounds how long the API may keep answering once the process is
	// gone, and poll how often it is checked.
	settle, poll time.Duration
}

// run stops the daemon and reports whether one was running. A failed
// request is not the end: a hung daemon times out, and on Windows a daemon
// that closes its connection while it answers resets it. The recorded
// process is still ended, and the request's error is returned only when the
// daemon still answers afterwards.
func (s daemonStop) run(ctx context.Context) (bool, error) {
	reached, askErr := s.ask(ctx)
	found := false
	if s.pid != 0 {
		var err error
		found, err = s.awaitExit(ctx, s.pid)
		if err != nil {
			return true, err
		}
	}
	running := reached || found
	deadline := time.Now().Add(s.settle)
	for s.healthy(ctx) {
		if err := ctx.Err(); err != nil {
			return true, fmt.Errorf("waiting for the daemon to stop: %w", err)
		}
		if time.Now().After(deadline) {
			if askErr != nil {
				return true, fmt.Errorf("stop native daemon: %w", askErr)
			}
			return true, fmt.Errorf("the daemon is still answering after %s", s.settle)
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.poll):
		}
	}
	return running, nil
}

// answer is how a wait for a daemon's API to answer ended.
type answer int

const (
	answered answer = iota
	processExited
	timedOut
)

// answerPoll is how often waitForAnswer checks the daemon.
const answerPoll = 250 * time.Millisecond

// waitForAnswer waits until healthy reports the daemon's API answers, the
// daemon's process is gone, timeout passes or ctx ends. gone reports whether
// the process has exited.
func waitForAnswer(ctx context.Context, healthy, gone func() bool, timeout time.Duration) (answer, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(answerPoll)
	defer tick.Stop()
	for !healthy() {
		if gone() {
			return processExited, nil
		}
		select {
		case <-deadline.C:
			return timedOut, nil
		case <-ctx.Done():
			return timedOut, fmt.Errorf("waiting for the native daemon: %w", ctx.Err())
		case <-tick.C:
		}
	}
	return answered, nil
}
