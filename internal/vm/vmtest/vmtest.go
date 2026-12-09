// Package vmtest stands in for Spark in tests of code that drives the VM
// manager: a real process (rather than a mock), so the manager's launch,
// wait, stop and kill paths run for real.
//
// The fake is the program that imports this package, run again with
// JERBOA_FAKE_SPARK set: init turns it into the fake before anything else
// runs, so a test binary needs no TestMain or helper test for it.
package vmtest

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// modeEnv selects the fake's behavior; see Command.
const modeEnv = "JERBOA_FAKE_SPARK"

// Capabilities is what the fake answers to --capabilities: a Spark that
// boots the Rust kernel's v1 profile.
const Capabilities = `{"max_vcpus":8,"memory_mib":[64,8192],"max_drives":8,"profiles":["v1"],"peer_control":true}`

func init() {
	mode := os.Getenv(modeEnv)
	if mode == "" {
		return
	}
	var args []string
	if i := slices.Index(os.Args, "--"); i >= 0 {
		args = os.Args[i+1:]
	}
	os.Exit(run(mode, args))
}

// Command returns a function with the signature of vm.CommandFunc whose
// processes stand in for Spark. The arguments the manager gives Spark follow
// "--" on the fake's command line, so that it names the VM's API socket as
// Spark's does. Asked for its capabilities or to check a config, the fake
// answers as a current Spark does. Started as a supervisor, it serves the
// API on --api-sock and runs a guest that behaves as mode says:
//
//	block          runs until it is shut down, then exits 0
//	ignore-term    ignores the shutdown request and SIGTERM, runs until killed
//	exit:N         exits at once with status N
//	flood          writes far more console output than a pipe holds, ending
//	               with "last-line", then exits 0
//	stderr:N:TEXT  prints TEXT on stderr, then the supervisor exits with
//	               status N before its API is up
//
// Every supervisor prints "ready" on stdout once its API answers.
func Command(mode string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		self, err := os.Executable()
		if err != nil {
			self = os.Args[0]
		}
		cmd := exec.CommandContext(ctx, self, append([]string{"--"}, args...)...) //nolint:gosec // the running test binary
		cmd.Env = append(os.Environ(), modeEnv+"="+mode)
		return cmd
	}
}

// WriteKernel writes, in dir, the smallest ELF file debug/elf reads as a
// kernel for this host's architecture: a header with no sections. It returns
// its path.
func WriteKernel(dir string) (string, error) {
	h := make([]byte, 64)
	copy(h, "\x7fELF")
	h[4], h[5], h[6] = 2, 1, 1 // 64-bit, little-endian, version 1
	machine := uint16(62)      // EM_X86_64
	if runtime.GOARCH == "arm64" {
		machine = 183 // EM_AARCH64
	}
	binary.LittleEndian.PutUint16(h[16:], 2) // ET_EXEC
	binary.LittleEndian.PutUint16(h[18:], machine)
	binary.LittleEndian.PutUint32(h[20:], 1)
	binary.LittleEndian.PutUint16(h[52:], 64) // header size
	path := filepath.Join(dir, "jkernel")
	if err := os.WriteFile(path, h, 0o600); err != nil {
		return "", fmt.Errorf("write fake kernel: %w", err)
	}
	return path, nil
}

func run(mode string, args []string) int {
	if slices.Contains(args, "--capabilities") {
		fmt.Println(Capabilities)
		return 0
	}
	if slices.Contains(args, "--check-config") {
		return 0
	}
	kind, rest, _ := strings.Cut(mode, ":")
	if kind == "stderr" {
		status, text, _ := strings.Cut(rest, ":")
		code, _ := strconv.Atoi(status)
		fmt.Fprintln(os.Stderr, text)
		return code
	}
	if kind == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	}
	i := slices.Index(args, "--api-sock")
	if i < 0 || i+1 >= len(args) {
		fmt.Fprintln(os.Stderr, "fake spark: no --api-sock")
		return 2
	}
	return serve(args[i+1], kind, rest)
}

// guestState is Spark's answer to GET /.
type guestState struct {
	State    string `json:"state"`
	ExitCode *int   `json:"exit_code"`
}

// serve is the supervisor: the guest's state on GET /, the power button and
// Quit on PUT /actions. It returns the supervisor's status once it is asked
// to quit.
func serve(socket, kind, rest string) int {
	_ = os.Remove(socket)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake spark:", err)
		return 2
	}
	var (
		mu    sync.Mutex
		state = guestState{State: "Running"}
	)
	exit := func(n int) {
		mu.Lock()
		defer mu.Unlock()
		if state.State == "Running" {
			state = guestState{State: "Exited", ExitCode: &n}
		}
	}
	if kind == "exit" {
		n, _ := strconv.Atoi(rest)
		exit(n)
	}
	quit := make(chan struct{})
	var quitOnce sync.Once
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			mu.Lock()
			body, _ := json.Marshal(state)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case r.Method == http.MethodPut && r.URL.Path == "/actions":
			var action struct {
				Type string `json:"action_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&action)
			switch action.Type {
			case "Shutdown":
				if kind != "ignore-term" {
					exit(0)
				}
			case "Quit":
				quitOnce.Do(func() { close(quit) })
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(ln) }()
	// A test that ends with its VMs running leaves nobody to stop them: the
	// fake leaves with the test process instead of running on as an orphan.
	go func(parent int) {
		for range time.Tick(200 * time.Millisecond) {
			if os.Getppid() != parent {
				_ = os.Remove(socket)
				os.Exit(0)
			}
		}
	}(os.Getppid())
	fmt.Println("ready")
	if kind == "flood" {
		_, _ = os.Stdout.Write(make([]byte, 4_000_000))
		fmt.Println("last-line")
		exit(0)
	}
	<-quit
	_ = server.Close()
	_ = os.Remove(socket)
	return 0
}
