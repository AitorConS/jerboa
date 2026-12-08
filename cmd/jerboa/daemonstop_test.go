package main

import (
	"context"
	"errors"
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
