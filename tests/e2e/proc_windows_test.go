//go:build e2e && windows

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/AitorConS/jerboa/internal/api"
)

// exeSuffix ends the name of an executable on this platform.
const exeSuffix = ".exe"

// tempRoot is where a test's daemon gets its directory: the temporary
// directory, which the job sets to a short path of its own.
func tempRoot() string { return "" }

// killPID ends a process the way a crash does.
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}
	if err := p.Kill(); err != nil {
		return fmt.Errorf("kill process %d: %w", pid, err)
	}
	return nil
}

var ntSuspendProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtSuspendProcess")

// freezePID stops every thread of a process without ending it, which is
// what SIGSTOP does elsewhere.
func freezePID(pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, uint32(pid)) //nolint:gosec // a PID fits
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // nothing to do about it
	if status, _, _ := ntSuspendProcess.Call(uintptr(h)); status != 0 {
		return fmt.Errorf("suspend process %d: NTSTATUS %#x", pid, status)
	}
	return nil
}

// askDaemonToStop asks the daemon to shut down over its API, which is how
// `jerboa daemon stop` and Jerboa Desktop stop it: Windows has no SIGTERM.
func (e *env) askDaemonToStop() {
	c, err := api.DialWithToken("unix://"+e.sock, "")
	if err != nil {
		return
	}
	defer c.Close() //nolint:errcheck // the request's outcome is what matters
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = c.Shutdown(ctx)
}

// processTable lists every process as "PID COMMAND LINE", one per line.
// Spark on Windows runs each VM in a broker and a confined child that is the
// same executable; the child, whose parent is a spark.exe, is left out, so
// that one VM is one process here as it is elsewhere.
func processTable() ([]byte, error) {
	const script = `$all = Get-CimInstance Win32_Process; ` +
		`$spark = @($all | Where-Object Name -eq 'spark.exe' | ForEach-Object ProcessId); ` +
		`$all | Where-Object { $spark -notcontains $_.ParentProcessId } | ForEach-Object { '{0} {1}' -f $_.ProcessId, $_.CommandLine }`
	return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output() //nolint:wrapcheck // the caller treats any error as no process
}

// platformEnv keeps the user profile and the application data directories,
// where Windows programs keep their files (Spark its grant records), in the
// test's home.
func platformEnv(home string) []string {
	return []string{
		"USERPROFILE=" + home,
		"LOCALAPPDATA=" + filepath.Join(home, "AppData", "Local"),
		"APPDATA=" + filepath.Join(home, "AppData", "Roaming"),
	}
}
