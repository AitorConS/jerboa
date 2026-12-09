//go:build windows && amd64

package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestSupervisorArgsMatchesOnlyTheVMsSocket(t *testing.T) {
	sock := `C:\Users\a b\AppData\Local\Temp\jerboa-run\fc-vm1.sock`
	require.True(t, supervisorArgs([]string{`C:\jerboa\spark.exe`, "--api-sock", sock, "--config-file", "x"}, sock))
	require.False(t, supervisorArgs([]string{"spark.exe", "--api-sock", sock + "x"}, sock))
	require.False(t, supervisorArgs([]string{"spark.exe", sock}, sock))
	require.False(t, supervisorArgs([]string{"spark.exe", "--api-sock"}, sock))
}

func TestProcessIdentityOfThisProcess(t *testing.T) {
	require.True(t, processAlive(os.Getpid()))
	require.False(t, processAlive(0))
	line, err := processCommandLine(os.Getpid())
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	require.Contains(t, strings.ToLower(line), strings.ToLower(strings.TrimSuffix(filepath.Base(exe), ".exe")))
	// This process was not started with a VM's API socket.
	require.False(t, processIsNativeFCSupervisor(os.Getpid(), "no-such-vm"))
}

func TestHostUsageOfThisProcess(t *testing.T) {
	u, err := readHostUsage(os.Getpid())
	require.NoError(t, err)
	require.Equal(t, os.Getpid(), u.pid)
	require.Equal(t, os.Getppid(), u.ppid)
	require.Positive(t, u.rss)
	started := time.UnixMicro(int64(u.start)) //nolint:gosec // a creation time in microseconds
	require.WithinDuration(t, time.Now(), started, time.Hour)
	children, err := listHostChildren(os.Getppid())
	require.NoError(t, err)
	require.Contains(t, children, os.Getpid())
}

func TestFiletimeMicros(t *testing.T) {
	want := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ft := windows.NsecToFiletime(want.UnixNano())
	require.Equal(t, uint64(want.UnixMicro()), filetimeMicros(ft)) //nolint:gosec // positive
	require.Zero(t, filetimeMicros(windows.Filetime{}))
}

func TestWindowsRefusesWhatSparkOnWHPCannotRun(t *testing.T) {
	m := &FirecrackerManager{}
	err := m.ValidateImageKernel("")
	require.ErrorContains(t, err, "--kernel jerboa")
	require.ErrorContains(t, validateHostConfig(Config{Architecture: "arm64"}, ""), "rebuild it with --platform linux/amd64")
	require.ErrorContains(t, validateHostConfig(Config{EmulateX86: true}, ""), "x86 emulation is not available")
	require.ErrorContains(t, validateHostConfig(Config{Architecture: "amd64"}, filepath.Join(t.TempDir(), "jkernel")), "--jerboa-kernel")
}

func TestOSProcessSignalEndsOnlyOnTermination(t *testing.T) {
	p := &osProcess{p: &os.Process{Pid: 1}}
	require.ErrorContains(t, p.signal(windows.Signal(10)), "not supported on Windows")
}
