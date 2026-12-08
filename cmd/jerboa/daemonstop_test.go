package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// stoppableDaemon stands in for a native daemon: whether its API answers and
// whether its recorded process is alive, and what happens to each.
type stoppableDaemon struct {
	answers, alive bool
	askErr         error
	// quitsOnAsk makes the daemon go when asked, even when the request
	// itself fails (a reset while it answers).
	quitsOnAsk bool
	ended      bool // awaitExit had to be called on a live process
}

func (d *stoppableDaemon) stop(pid int) daemonStop {
	return daemonStop{
		pid: pid,
		ask: func(context.Context) (bool, error) {
			if !d.answers {
				return false, nil
			}
			if d.quitsOnAsk {
				d.answers, d.alive = false, false
			}
			return true, d.askErr
		},
		awaitExit: func(context.Context, int) (bool, error) {
			if !d.alive {
				return false, nil
			}
			// A process that outlives the wait is ended, and its API with it.
			d.ended = true
			d.alive, d.answers = false, false
			return true, nil
		},
		healthy: func(context.Context) bool { return d.answers },
		settle:  50 * time.Millisecond,
		poll:    time.Millisecond,
	}
}

func TestDaemonStop(t *testing.T) {
	errHung := errors.New("context deadline exceeded")
	tests := []struct {
		name        string
		daemon      stoppableDaemon
		pid         int
		wantRunning bool
		wantErr     bool
		wantEnded   bool
	}{
		{
			name:        "a daemon that answers and quits",
			daemon:      stoppableDaemon{answers: true, alive: true, quitsOnAsk: true},
			pid:         42,
			wantRunning: true,
		},
		{
			name:        "a hung daemon is ended through its pid",
			daemon:      stoppableDaemon{answers: true, alive: true, askErr: errHung},
			pid:         42,
			wantRunning: true,
			wantEnded:   true,
		},
		{
			name:        "a reset while the daemon quits is not a failure",
			daemon:      stoppableDaemon{answers: true, alive: true, askErr: errors.New("connection reset"), quitsOnAsk: true},
			pid:         42,
			wantRunning: true,
		},
		{
			name:        "a hung daemon with no pid is reported",
			daemon:      stoppableDaemon{answers: true, askErr: errHung},
			wantRunning: true,
			wantErr:     true,
		},
		{
			name:   "a stale pid file is not a running daemon",
			daemon: stoppableDaemon{},
			pid:    42,
		},
		{
			name:   "nothing at all",
			daemon: stoppableDaemon{},
		},
		{
			name:        "a daemon whose API is down is ended through its pid",
			daemon:      stoppableDaemon{alive: true},
			pid:         42,
			wantRunning: true,
			wantEnded:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := tt.daemon
			running, err := d.stop(tt.pid).run(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, errHung) {
				t.Fatalf("err = %v, want it to carry the request's error", err)
			}
			if running != tt.wantRunning {
				t.Fatalf("running = %v, want %v", running, tt.wantRunning)
			}
			if d.ended != tt.wantEnded {
				t.Fatalf("process ended = %v, want %v", d.ended, tt.wantEnded)
			}
			if !tt.wantErr && d.answers {
				t.Fatal("the daemon still answers after a stop that succeeded")
			}
		})
	}
}

// A canceled stop returns as soon as it is canceled, not after the settle
// period, and says why.
func TestDaemonStopReturnsWhenCanceled(t *testing.T) {
	d := stoppableDaemon{answers: true, askErr: errors.New("hung")}
	stop := d.stop(0)
	stop.settle, stop.poll = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	// Canceled while the loop waits between checks: with an hour-long poll,
	// only a wait that watches ctx returns.
	var once sync.Once
	stop.healthy = func(context.Context) bool {
		once.Do(func() { time.AfterFunc(10*time.Millisecond, cancel) })
		return true
	}
	running, err := stop.run(ctx)
	if !running || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v; want running and context.Canceled", running, err)
	}
}

func TestWaitForAnswer(t *testing.T) {
	never := func() bool { return false }
	t.Run("a daemon that comes up answers", func(t *testing.T) {
		checks := 0
		healthy := func() bool { checks++; return checks > 3 }
		got, err := waitForAnswer(context.Background(), healthy, never, time.Minute)
		if err != nil || got != answered {
			t.Fatalf("got %v, %v; want answered", got, err)
		}
	})
	t.Run("a daemon that exits is reported as gone", func(t *testing.T) {
		got, err := waitForAnswer(context.Background(), never, func() bool { return true }, time.Minute)
		if err != nil || got != processExited {
			t.Fatalf("got %v, %v; want processExited", got, err)
		}
	})
	// The start that hits this ends the daemon it started, and a later
	// start ends the recorded one, so no daemon is left running untracked.
	t.Run("a daemon still coming up when time runs out", func(t *testing.T) {
		got, err := waitForAnswer(context.Background(), never, never, 20*time.Millisecond)
		if err != nil || got != timedOut {
			t.Fatalf("got %v, %v; want timedOut", got, err)
		}
	})
	t.Run("a canceled wait says why", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := waitForAnswer(ctx, never, never, time.Minute)
		if got != timedOut || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, %v; want timedOut with context.Canceled", got, err)
		}
	})
}
