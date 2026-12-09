package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/daemonfile"
)

// nativeLifecycle reports whether `jerboa daemon` manages the jerboad of this
// machine: launchd's on macOS, a process of the user's on Windows. On Linux
// jerboad is a service the installer set up, and the group is not offered.
func nativeLifecycle() bool { return runtime.GOOS == "darwin" || runtime.GOOS == "windows" }

// newDaemonCmd builds the `jerboa daemon` command group, which manages the
// native daemon on macOS and Windows.
func newDaemonCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "daemon", Short: "Manage the native macOS ARM64 daemon"}
	if runtime.GOOS == "windows" {
		cmd.Short = "Manage the native Windows daemon"
		cmd.Long = "Manage the jerboad daemon.\n\n" +
			"It runs natively: jerboad.exe as a process of yours, with VMs on Spark\n" +
			"over the Windows Hypervisor Platform. start/stop/restart/status/logs\n" +
			"manage it; no administrator is needed once the Windows feature is on."
	}
	cmd.AddCommand(newDaemonStartCmd(), newDaemonStopCmd(), newDaemonRestartCmd(), newDaemonStatusCmd(), newDaemonLogsCmd(),
		newDaemonDialStdioCmd())
	return cmd
}

// daemonOpts are the launch flags shared by start and restart.
type daemonOpts struct {
	metricsAddr string
	uiAddr      string
	traceAddr   string
	logFormat   string
}

func (o *daemonOpts) bind(c *cobra.Command) {
	// Observability passthrough: these enable the managed daemon's
	// metrics/UI/tracing/log-format. A provided value is persisted so later
	// starts enable the same endpoints.
	c.Flags().StringVar(&o.metricsAddr, "metrics-addr", "",
		"serve Prometheus metrics on this address (e.g. :9090); persisted")
	c.Flags().StringVar(&o.uiAddr, "ui-addr", "",
		"serve the dashboard on this address (e.g. :8080); persisted")
	c.Flags().StringVar(&o.traceAddr, "trace-addr", "",
		"export OTLP traces to this address; persisted")
	c.Flags().StringVar(&o.logFormat, "log-format", "",
		"daemon log format: text or json; persisted")
}

func newDaemonStartCmd() *cobra.Command {
	var o daemonOpts
	c := &cobra.Command{
		Use:   "start",
		Short: "Start the managed jerboad daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return nativeDaemonCommand(cmd, "start", o)
		},
	}
	o.bind(c)
	return c
}

func newDaemonRestartCmd() *cobra.Command {
	var o daemonOpts
	c := &cobra.Command{
		Use:   "restart",
		Short: "Restart the managed jerboad daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return nativeDaemonCommand(cmd, "restart", o)
		},
	}
	o.bind(c)
	return c
}

func newDaemonStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the managed jerboad daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return nativeDaemonCommand(cmd, "stop", daemonOpts{})
		},
	}
}

func newDaemonStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the jerboad daemon is reachable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			endpoint := config.ResolveEndpoint("")
			token := config.ResolveToken()
			if token == "" {
				if t, _, err := daemonfile.Load(daemonJSONPath()); err == nil {
					token = t
				}
			}
			client, err := api.DialWithToken(endpoint, token)
			if err != nil {
				fmt.Fprintf(out, "daemon: not running (%s)\n", endpoint)
				return nil
			}
			defer func() { _ = client.Close() }()
			info, err := client.DaemonInfo(cmd.Context())
			if err != nil {
				fmt.Fprintf(out, "daemon: unreachable (%s): %v\n", endpoint, err)
				return nil
			}
			fmt.Fprintf(out, "daemon:   running\nendpoint: %s\nversion:  %s\n", endpoint, info.Version)
			return nil
		},
	}
}

func newDaemonLogsCmd() *cobra.Command {
	var follow bool
	c := &cobra.Command{
		Use:   "logs",
		Short: "Show the daemon launch log",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS == "linux" {
				return errLogsOnLinux()
			}
			path := daemonLogPath()
			f, err := os.Open(path) //nolint:gosec // fixed, client-owned log path
			if err != nil {
				if os.IsNotExist(err) {
					return fmt.Errorf("daemon logs: no log yet at %s (start it: jerboa daemon start)", path)
				}
				return fmt.Errorf("daemon logs: %w", err)
			}
			defer func() { _ = f.Close() }()

			if _, err := io.Copy(cmd.OutOrStdout(), f); err != nil {
				return fmt.Errorf("daemon logs: %w", err)
			}
			if !follow {
				return nil
			}
			for {
				select {
				case <-cmd.Context().Done():
					return nil
				case <-time.After(500 * time.Millisecond):
				}
				if _, err := io.Copy(cmd.OutOrStdout(), f); err != nil {
					return fmt.Errorf("daemon logs: %w", err)
				}
			}
		},
	}
	c.Flags().BoolVarP(&follow, "follow", "f", false, "stream new log lines until interrupted")
	return c
}

// errLogsOnLinux says where the log is on Linux, where the daemon is a
// service this command never started and there is no launch log to read.
func errLogsOnLinux() error {
	return errors.New("daemon logs reads the launch log of the macOS or Windows daemon; " +
		"on Linux the daemon is a systemd service: journalctl -u jerboad")
}

// daemonLogPath is where the managed daemon writes its log
// (~/.jerboa/jerboad.log).
func daemonLogPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "jerboad.log")
	}
	return filepath.Join(home, ".jerboa", "jerboad.log")
}
