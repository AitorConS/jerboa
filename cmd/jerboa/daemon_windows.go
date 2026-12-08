//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/windows"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/durable"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/AitorConS/jerboa/internal/wslboot"
)

// windowsNativeDaemon reports whether the daemon runs natively on this
// Windows (jerboad.exe, VMs on Spark over the Windows Hypervisor Platform)
// rather than in the WSL2 distro. Native is the default.
func windowsNativeDaemon() bool { return !config.WindowsWSL() }

// nativeStartTimeout bounds how long `daemon start` waits for a new daemon
// to answer: it opens its stores and adopts the VMs that outlived the last
// one before it listens.
const nativeStartTimeout = 30 * time.Second

// nativeStopTimeout bounds how long `daemon stop` waits for a daemon asked
// to shut down before it ends the process.
const nativeStopTimeout = 15 * time.Second

// nativeDaemonCommand starts, stops or restarts the native Windows daemon: a
// process of this user, detached from the console, which needs no
// administrator. Its VMs are Spark processes that outlive it, and the next
// daemon adopts them, as launchd's does on macOS.
func nativeDaemonCommand(cmd *cobra.Command, action string, opts daemonOpts) error {
	endpoint, err := nativeEndpoint(cmd)
	if err != nil {
		return err
	}
	token, err := nativeToken()
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if action == "stop" || action == "restart" {
		stopped, err := stopNativeDaemon(cmd.Context(), endpoint, token)
		if err != nil {
			return err
		}
		if action == "stop" {
			if stopped {
				fmt.Fprintln(out, "daemon stopped")
			} else {
				fmt.Fprintln(out, "no running daemon")
			}
			return nil
		}
	}
	return startNativeDaemon(cmd.Context(), endpoint, token, opts, out)
}

// ensureNativeDaemon starts the native daemon for a command that needs one
// when nothing answers on the default endpoint, the way the WSL2 backend
// boots its distro. Progress goes to stderr, never into a command's output.
func ensureNativeDaemon(ctx context.Context, endpoint string) error {
	if endpoint != config.DefaultEndpoint() {
		return nil // a daemon someone else runs, or a test's
	}
	token, err := nativeToken()
	if err != nil {
		return err
	}
	if wslboot.Healthy(ctx, endpoint, token) {
		return nil
	}
	return startNativeDaemon(ctx, endpoint, token, daemonOpts{}, os.Stderr)
}

func nativeEndpoint(cmd *cobra.Command) (string, error) {
	override := ""
	for _, name := range []string{"host", "socket"} {
		if flag := cmd.Flag(name); flag != nil && flag.Changed && override == "" {
			override = flag.Value.String()
		}
	}
	endpoint := config.ResolveEndpoint(override)
	// A managed daemon always listens on this user's private socket.
	if endpoint != config.DefaultEndpoint() {
		return "", fmt.Errorf("the native daemon lifecycle requires the default local socket; unset JERBOA_HOST and daemon.endpoint")
	}
	return endpoint, nil
}

func nativeToken() (string, error) {
	if token := config.ResolveToken(); token != "" {
		return token, nil
	}
	token, err := wslboot.LoadOrCreateToken(daemonJSONPath())
	if err != nil {
		return "", fmt.Errorf("daemon token: %w", err)
	}
	config.SetSessionToken(token)
	return token, nil
}

func startNativeDaemon(ctx context.Context, endpoint, token string, opts daemonOpts, out io.Writer) error {
	if wslboot.Healthy(ctx, endpoint, token) {
		fmt.Fprintf(out, "daemon already running at %s\n", endpoint)
		return nil
	}
	// The one thing that needs an administrator is the Windows feature;
	// say so before starting a daemon that could run nothing.
	if problem := hypervisorpkg.HostProblem(); problem != "" {
		return fmt.Errorf("this Windows cannot run VMs: %s (jerboa doctor checks it again)", problem)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home directory: %w", err)
	}
	dir := filepath.Join(home, ".jerboa")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	// The token in daemon.json, the images and the VMs' disks are the
	// user's alone, wherever the profile is: a directory outside
	// C:\Users would otherwise let every local user read them.
	if err := api.RestrictToOwner(dir, true); err != nil {
		return err
	}
	// Two commands may find no daemon at once (two `jerboa run` in a
	// script): one starts it, the other waits and then finds it running.
	unlock, err := lockDaemonLifecycle(ctx, dir, lifecycleLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	healthy := func() bool { return wslboot.Healthy(ctx, endpoint, token) }
	if healthy() {
		fmt.Fprintf(out, "daemon already running at %s\n", endpoint)
		return nil
	}
	// A daemon an earlier start gave up on may still be coming up (adopting
	// its VMs). A second one beside it would take the pid file, and stop
	// would leave the first running untracked: give it the same time to
	// answer, then end it.
	if up, err := settleRecordedDaemon(ctx, healthy); err != nil {
		return err
	} else if up {
		fmt.Fprintf(out, "daemon already running at %s\n", endpoint)
		return nil
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}
	args, dirty := observabilityArgs(cfg, opts)
	if ensureObservabilityToken(cfg) {
		dirty = true
	}
	if dirty {
		if err := config.Save(config.DefaultPath(), cfg); err != nil {
			return err
		}
	}
	bin := cfg.Daemon.JerboadPath
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locate jerboa.exe: %w", err)
		}
		bin = filepath.Join(filepath.Dir(self), "jerboad.exe")
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return fmt.Errorf("jerboad path: %w", err)
	}
	if info, err := os.Stat(bin); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("native jerboad missing at %s: reinstall jerboa, or set daemon.jerboad_path", bin)
	}
	hypervisor := opts.hypervisor
	if hypervisor == "" {
		hypervisor = cfg.Hypervisor
	}
	if hypervisor, err = hypervisorpkg.Parse(hypervisor); err != nil {
		return err
	}
	if hypervisor == hypervisorpkg.QEMU {
		return fmt.Errorf("QEMU does not run on native Windows; unset the hypervisor (jerboa config unset hypervisor), or use the WSL2 backend (jerboa config set daemon.backend wsl)")
	}
	args = append([]string{"--host", endpoint, "--hypervisor", hypervisorpkg.MicroVM}, args...)
	if spark := sparkEnv("BIN"); spark != "" {
		args = append(args, "--spark-bin", spark)
	}
	if policy := sparkEnv("SECURITY"); policy != "" {
		args = append(args, "--spark-security", policy)
	}

	logPath := filepath.Join(dir, "jerboad.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // the user's own log
	if err != nil {
		return fmt.Errorf("daemon log: %w", err)
	}
	defer func() { _ = logFile.Close() }()
	env := append(os.Environ(), "JERBOA_AUTH_TOKEN="+token)
	if cfg.Daemon.ObservabilityToken != "" {
		env = append(env, "JERBOA_OBSERVABILITY_TOKEN="+cfg.Daemon.ObservabilityToken)
	}
	// Its own process group and no console: closing this terminal, or
	// Ctrl+C in it, does not reach the daemon. Out of this terminal's job
	// too: an SSH session or an IDE terminal puts its processes in a job
	// that ends them all when it closes. A job that forbids breaking away
	// refuses the flag, and then the daemon starts inside it.
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS)
	start := func(flags uint32) (*exec.Cmd, error) {
		daemon := exec.Command(bin, args...) //nolint:gosec,noctx // the daemon outlives this command
		daemon.Dir = dir
		daemon.Stdout = logFile
		daemon.Stderr = logFile
		daemon.Env = env
		daemon.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		return daemon, daemon.Start()
	}
	daemon, err := start(flags | windows.CREATE_BREAKAWAY_FROM_JOB)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		daemon, err = start(flags)
	}
	if err != nil {
		return fmt.Errorf("start native daemon: %w", err)
	}
	pid := daemon.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- daemon.Wait() }()
	// stop finds the daemon by this file: a daemon it does not name would
	// run on untracked, so it does not outlive a failed write.
	if err := durable.WriteFile(nativePIDPath(), []byte(strconv.Itoa(pid)), 0o600); err != nil {
		_ = daemon.Process.Kill()
		<-exited
		return fmt.Errorf("record daemon pid: %w", err)
	}
	var exitErr error
	gone := func() bool {
		select {
		case exitErr = <-exited:
			return true
		default:
			return false
		}
	}
	outcome, err := waitForAnswer(ctx, healthy, gone, nativeStartTimeout)
	switch {
	case outcome == processExited:
		_ = os.Remove(nativePIDPath())
		return fmt.Errorf("native daemon exited at start; see %s: %w", logPath, exitErr)
	case outcome == timedOut:
		// A daemon this start gives up on is ended, not left to come up
		// untracked beside the next one; its VMs are Spark processes and the
		// next daemon adopts them.
		_ = daemon.Process.Kill()
		<-exited
		_ = os.Remove(nativePIDPath())
		if err != nil {
			return err
		}
		return fmt.Errorf("native daemon did not answer within %s and was ended; see %s", nativeStartTimeout, logPath)
	}
	if err := wslboot.SaveDaemonFile(daemonJSONPath(), token, endpoint); err != nil {
		return err
	}
	fmt.Fprintf(out, "native daemon running at %s (log: %s)\n", endpoint, logPath)
	return nil
}

// observabilityArgs records the observability flags given to start in the
// config and returns the daemon arguments of what the config holds.
func observabilityArgs(cfg *config.Config, opts daemonOpts) ([]string, bool) {
	var args []string
	dirty := false
	for _, f := range []struct {
		name, value string
		dst         *string
	}{
		{"--metrics-addr", opts.metricsAddr, &cfg.Daemon.MetricsAddr},
		{"--ui-addr", opts.uiAddr, &cfg.Daemon.UIAddr},
		{"--trace-addr", opts.traceAddr, &cfg.Daemon.TraceAddr},
		{"--log-format", opts.logFormat, &cfg.Daemon.LogFormat},
	} {
		if f.value != "" && f.value != *f.dst {
			*f.dst = f.value
			dirty = true
		}
		if *f.dst != "" {
			args = append(args, f.name, *f.dst)
		}
	}
	return args, dirty
}

// stopNativeDaemon asks the daemon to shut down over its API and waits for
// its process to end; a daemon that does not is ended. It reports whether a
// daemon was running: a pid file left by a daemon long gone does not count.
func stopNativeDaemon(ctx context.Context, endpoint, token string) (bool, error) {
	unlock, err := lockDaemonLifecycle(ctx, filepath.Dir(nativePIDPath()), lifecycleLockWait)
	if err != nil {
		return false, err
	}
	defer unlock()
	stop := daemonStop{
		pid: recordedDaemonPID(),
		ask: func(ctx context.Context) (bool, error) {
			client, err := api.DialWithToken(endpoint, token)
			if err != nil {
				return false, nil
			}
			defer client.Close() //nolint:errcheck // the request's outcome is what matters
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return true, client.Shutdown(sctx)
		},
		awaitExit: func(ctx context.Context, pid int) (bool, error) {
			return awaitDaemonExit(ctx, pid, nativeStopTimeout)
		},
		healthy: func(ctx context.Context) bool { return wslboot.Healthy(ctx, endpoint, token) },
		// The API answers until the listener closes, which follows the process.
		settle: nativeStopTimeout,
		poll:   100 * time.Millisecond,
	}
	running, err := stop.run(ctx)
	if err != nil {
		return running, err
	}
	_ = os.Remove(nativePIDPath())
	return running, nil
}

// awaitDaemonExit waits for the daemon process pid to end, and ends it after
// timeout. It reports whether pid was a live daemon. Only a process whose
// image is jerboad.exe is touched: a pid file left by a daemon long gone may
// name another program now.
func awaitDaemonExit(ctx context.Context, pid int, timeout time.Duration) (bool, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, nil // gone already
	}
	defer windows.CloseHandle(h) //nolint:errcheck // our own handle
	if !isJerboad(h) {
		return false, nil
	}
	wait := uint32(timeout / time.Millisecond)
	if ev, _ := windows.WaitForSingleObject(h, wait); ev == windows.WAIT_OBJECT_0 {
		return true, nil
	}
	if ctx.Err() != nil {
		return true, fmt.Errorf("waiting for the daemon to exit: %w", ctx.Err())
	}
	// Access denied also comes back for a process that is already exiting,
	// so the error alone does not say whether it ends: only its handle being
	// signaled does. One that does not end keeps its pid file, so the next
	// stop or start still finds it.
	termErr := windows.TerminateProcess(h, 1)
	if ev, _ := windows.WaitForSingleObject(h, 5000); ev == windows.WAIT_OBJECT_0 {
		return true, nil
	}
	if termErr != nil {
		return true, fmt.Errorf("end daemon process %d: %w; it is still running", pid, termErr)
	}
	return true, fmt.Errorf("daemon process %d is still running after it was ended", pid)
}

// settleRecordedDaemon deals with a live jerboad named by the pid file that
// does not answer yet: it waits up to the start timeout for it to answer,
// and ends it if it does not. It reports whether that daemon now answers.
func settleRecordedDaemon(ctx context.Context, healthy func() bool) (bool, error) {
	pid := recordedDaemonPID()
	if pid == 0 {
		return false, nil
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, nil // gone already
	}
	defer windows.CloseHandle(h) //nolint:errcheck // our own handle
	if !isJerboad(h) {
		return false, nil
	}
	gone := func() bool {
		ev, _ := windows.WaitForSingleObject(h, 0)
		return ev == windows.WAIT_OBJECT_0
	}
	outcome, err := waitForAnswer(ctx, healthy, gone, nativeStartTimeout)
	if err != nil {
		return false, err
	}
	switch outcome {
	case answered:
		return true, nil
	case timedOut:
		if _, err := awaitDaemonExit(ctx, pid, 0); err != nil {
			return false, err
		}
	}
	return false, nil
}

func isJerboad(h windows.Handle) bool {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return false
	}
	return strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), "jerboad.exe")
}

// lifecycleLockWait bounds how long a start or a stop waits for another
// jerboa command that is starting or stopping the daemon. A stop holds the
// lock for up to about 40s (5s to ask, the stop timeout to wait for the
// process, 5s after ending it, the stop timeout for the API to go quiet) and
// a start for up to twice its timeout (a recorded daemon still coming up,
// then its own); the wait covers one of each ahead of it.
const lifecycleLockWait = 2*nativeStartTimeout + 3*nativeStopTimeout

// lockDaemonLifecycle makes starting and stopping the native daemon one at a
// time across jerboa processes, with an exclusive lock on dir\daemon.lock.
// Windows releases the lock when its holder exits, so a killed command
// leaves nothing to clean up. Without dir there is no daemon to race for,
// and nothing is locked.
func lockDaemonLifecycle(ctx context.Context, dir string, wait time.Duration) (func(), error) {
	path := filepath.Join(dir, "daemon.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the user's own data directory
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("daemon lock: %w", err)
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	deadline := time.Now().Add(wait)
	for {
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			return func() {
				_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = f.Close()
			return nil, fmt.Errorf("daemon lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("another jerboa command has been starting or stopping the daemon for %s; try again when it is done", wait)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("waiting for another jerboa command to start or stop the daemon: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func nativePIDPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "jerboad.pid")
	}
	return filepath.Join(home, ".jerboa", "jerboad.pid")
}

func recordedDaemonPID() int {
	data, err := os.ReadFile(nativePIDPath())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// sparkEnv reads JERBOA_SPARK_<name>.
func sparkEnv(name string) string { return os.Getenv("JERBOA_SPARK_" + name) }
