//go:build windows && amd64

package vm

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// A VM re-adopted after a daemon restart holds its VMM through
// os.FindProcess. When the guest ends by itself before the VM is stopped,
// stopping it must find the process done, not fail: TerminateProcess
// refuses a process that has exited with "Access is denied".
func TestKillOfAnAdoptedProcessThatExitedIsDone(t *testing.T) {
	cmd := exec.Command("ping", "-n", "2", "127.0.0.1")
	require.NoError(t, cmd.Start())
	adopted, err := os.FindProcess(cmd.Process.Pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adopted.Release() })
	require.NoError(t, cmd.Wait())

	proc := &osProcess{p: adopted}
	require.ErrorIs(t, proc.kill(), os.ErrProcessDone)
	require.ErrorIs(t, proc.signal(syscall.SIGTERM), os.ErrProcessDone)
}

// A process that is still running is ended, as before.
func TestKillOfAnAdoptedProcessThatRunsEndsIt(t *testing.T) {
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	adopted, err := os.FindProcess(cmd.Process.Pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adopted.Release() })

	require.NoError(t, (&osProcess{p: adopted}).kill())
	err = cmd.Wait()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode(), "TerminateProcess(1) ended it")
}
