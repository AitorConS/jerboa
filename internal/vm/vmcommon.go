//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/network"
)

// CommandFunc builds an exec.Cmd. Defaults to exec.CommandContext; replaceable in tests.
type CommandFunc func(ctx context.Context, name string, args ...string) *exec.Cmd

// defaultCommandFunc starts VMMs with a minimal environment; on Linux it drops
// the daemon's ambient capabilities first (see childproc.ReexecArg).
var defaultCommandFunc CommandFunc = childproc.Command

// maxRestartBackoff caps the delay between restart attempts.
const maxRestartBackoff = 30 * time.Second

// restartBackoff returns the delay before restart attempt restartCount+1:
// 2^restartCount seconds, capped at maxRestartBackoff. The exponent is clamped
// before shifting, since the restart count is unbounded (MaxRetries 0) and an
// unclamped shift overflows int64 nanoseconds from 34 on, wrapping to a
// negative or zero delay that would restart a crash-looping guest at once.
func restartBackoff(restartCount int) time.Duration {
	if restartCount < 0 {
		restartCount = 0
	}
	// 2^5 s already exceeds the cap; never shift further than that.
	if restartCount >= 5 {
		return maxRestartBackoff
	}
	return time.Duration(1<<uint(restartCount)) * time.Second
}

func toNetworkPortForwards(pms []PortMap) []network.PortForward {
	out := make([]network.PortForward, len(pms))
	for i, pm := range pms {
		out[i] = network.PortForward{
			HostPort:  pm.HostPort,
			GuestPort: pm.GuestPort,
			Protocol:  string(pm.Protocol),
			BindAddr:  pm.BindAddr,
		}
	}
	return out
}

// osProcess wraps *os.Process to implement the package-private process interface.
type osProcess struct{ p *os.Process }

func (o *osProcess) kill() error {
	if err := o.p.Kill(); err != nil {
		return fmt.Errorf("kill process %d: %w", o.p.Pid, ended(o.p, err))
	}
	return nil
}
