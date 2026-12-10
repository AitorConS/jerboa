package vm

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/AitorConS/jerboa/internal/childproc"
)

// processOwnsVM reports whether the live process pid is the Spark supervisor
// of vmID, started with the VM's own API socket.
func processOwnsVM(pid int, vmID string) bool { return processIsNativeFCSupervisor(pid, vmID) }

func processIsNativeFCSupervisor(pid int, vmID string) bool {
	data, err := darwinProcessCommand(pid)
	return err == nil && nativeFCSupervisorCommand(data, vmID)
}

// nativeFCSupervisorCommand matches a booting supervisor (with a config file)
// and a snapshot-restore supervisor, which is launched with only its
// VM-specific API socket and must end there.
func nativeFCSupervisorCommand(data []byte, vmID string) bool {
	flag := "--api-sock " + nativeFCSocketPath(vmID)
	line := bytes.TrimSpace(data)
	return bytes.Contains(line, []byte(flag+" --config-file ")) || bytes.HasSuffix(line, []byte(" "+flag))
}

// findNativeFCSupervisor returns the pid of a live Spark supervisor of vmID,
// or 0 when there is none. It is for a VMM whose pid was never recorded: the
// API socket on its command line names the VM, as processOwnsVM checks.
func findNativeFCSupervisor(vmID string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-axww", "-o", "pid=,command=")
	cmd.Env = childproc.Minimal()
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		pidField, command, ok := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(string(pidField))
		if err != nil || pid == os.Getpid() {
			continue
		}
		if nativeFCSupervisorCommand(command, vmID) {
			return pid
		}
	}
	return 0
}

func darwinProcessCommand(pid int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "command=")
	cmd.Env = childproc.Minimal()
	return cmd.Output()
}
