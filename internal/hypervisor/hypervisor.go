// Package hypervisor picks the hypervisor a daemon runs when none was chosen.
package hypervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

const (
	QEMU        = "qemu"
	Firecracker = "firecracker"
	// Auto is the configured value that leaves the choice to the daemon. It
	// is also what an unset hypervisor means.
	Auto = "auto"
)

// Choice is the hypervisor to run and why.
type Choice struct {
	Name string
	// FCBin is the microVM executable found, when Name is Firecracker.
	FCBin string
	// Reason says what decided it, for the daemon's log and for errors.
	Reason string
}

// Default picks the microVM backend (Firecracker on Linux, Spark on macOS
// and Windows)
// whenever this host can run it, and QEMU otherwise. fcBin is the microVM
// executable to look for, by name or path;
// binDir, when not empty, is also searched (the directory of the daemon in a
// bundle).
func Default(fcBin, binDir string) Choice {
	return choose(fcBin, binDir, hostProbe())
}

// probe is what the choice depends on, so tests can state a host.
type probe struct {
	// unsupported is why this host cannot run the microVM backend at all, or "".
	unsupported  string
	lookPath     func(string) (string, error)
	isExecutable func(string) bool
}

func choose(fcBin, binDir string, p probe) Choice {
	if p.unsupported != "" {
		return Choice{Name: QEMU, Reason: p.unsupported}
	}
	bin := ""
	if path, err := p.lookPath(fcBin); err == nil {
		bin = path
	} else if beside := filepath.Join(binDir, exeName(filepath.Base(fcBin))); binDir != "" && p.isExecutable(beside) {
		bin = beside
	}
	if bin == "" {
		return Choice{Name: QEMU, Reason: "no " + fcBin + " binary was found"}
	}
	return Choice{Name: Firecracker, FCBin: bin, Reason: "this host can run " + Label}
}

func hostProbe() probe {
	return probe{
		unsupported: unsupported(),
		lookPath:    exec.LookPath,
		isExecutable: func(path string) bool {
			info, err := os.Stat(path)
			// Windows keeps no execute bit: an .exe is executable.
			return err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode()&0o111 != 0)
		},
	}
}

// exeName is the file name of executable name on this host: name.exe on
// Windows unless it already has an extension.
func exeName(name string) string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		return name + ".exe"
	}
	return name
}

// SparkHost reports whether this host's microVM backend is Spark: macOS on
// the Hypervisor framework and Windows on the Windows Hypervisor Platform.
const SparkHost = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// HostProblem is why this host cannot run its microVM backend, or "" when it
// can: what `jerboa doctor` reports and the daemon logs.
func HostProblem() string { return unsupported() }
