// Package hypervisor says whether this host can run Spark, the one hypervisor
// Jerboa runs VMs on (KVM on Linux, the Hypervisor framework on macOS, the
// Windows Hypervisor Platform on Windows), and where its executable is.
package hypervisor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Name is the hypervisor's name in commands, logs and the daemon API.
const Name = "spark"

// Label is its name in sentences.
const Label = "Spark"

// DefaultBin is the Spark executable looked up when none is named.
const DefaultBin = "spark"

// HostProblem is why this host cannot run Spark, or "" when it can: what
// `jerboa doctor` reports and the daemon refuses to start with.
func HostProblem() string { return unsupported() }

// Find returns the Spark executable: bin when it is a path, else bin on the
// PATH, else bin beside the daemon in binDir (where a bundle keeps it).
func Find(bin, binDir string) (string, error) {
	return find(bin, binDir, exec.LookPath, isExecutable)
}

func find(bin, binDir string, lookPath func(string) (string, error), executable func(string) bool) (string, error) {
	if path, err := lookPath(bin); err == nil {
		return path, nil
	}
	if binDir != "" {
		if beside := filepath.Join(binDir, exeName(filepath.Base(bin))); executable(beside) {
			return beside, nil
		}
	}
	return "", fmt.Errorf("no %s executable was found on the PATH or beside jerboad; install Spark or pass --spark-bin", bin)
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	// Windows keeps no execute bit: an .exe is executable.
	return err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode()&0o111 != 0)
}

// exeName is the file name of executable name on this host: name.exe on
// Windows unless it already has an extension.
func exeName(name string) string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		return name + ".exe"
	}
	return name
}
