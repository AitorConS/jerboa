package main

import (
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/config"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/spf13/cobra"
)

// configKey is one setting of ~/.jerboa/config.toml that `jerboa config`
// reads and writes.
type configKey struct {
	// name is the key as the TOML file spells it, with its table.
	name string
	help string
	// field locates the setting in a loaded config.
	field func(*config.Config) *string
	// parse validates a value given on the command line and returns what to
	// store; nil stores the value as it was given.
	parse func(string) (string, error)
	// secret values are read from standard input, never printed in full.
	secret bool
	// launch settings reach the daemon only when jerboa starts it.
	launch bool
}

// configKeys are the settings `jerboa config` manages. [daemon] distro is
// left out: nothing reads it, the daemon always runs in the jerboa distro.
var configKeys = []configKey{
	{
		name:  "hypervisor",
		help:  "VM backend: auto (default: " + hypervisorpkg.Label + " where this host can run it, else QEMU), qemu or " + hypervisorpkg.MicroVM,
		field: func(c *config.Config) *string { return &c.Hypervisor },
		parse: func(v string) (string, error) {
			name, err := hypervisorpkg.Parse(strings.ToLower(v))
			if err != nil || name == "" {
				return "", fmt.Errorf("hypervisor must be %s, got %q", hypervisorpkg.Values(), v)
			}
			// auto is stored as no choice: the daemon then runs the
			// microVM backend wherever the host can.
			return strings.TrimPrefix(hypervisorpkg.Public(name), "auto"), nil
		},
	},
	{
		name:  "daemon.endpoint",
		help:  "daemon address the CLI dials: unix:///path/to.sock or tcp://host:port (JERBOA_HOST and --host override it)",
		field: func(c *config.Config) *string { return &c.Daemon.Endpoint },
		parse: func(v string) (string, error) {
			if err := api.ValidateEndpoint(v); err != nil {
				return "", fmt.Errorf("daemon.endpoint: %w", err)
			}
			return v, nil
		},
	},
	{
		name:   "daemon.token",
		help:   "token the CLI authenticates to the daemon with, and gives a daemon it starts (JERBOA_AUTH_TOKEN overrides it)",
		field:  func(c *config.Config) *string { return &c.Daemon.Token },
		parse:  parseSecret("daemon.token"),
		secret: true,
		launch: true,
	},
	{
		name:  "daemon.backend",
		help:  "Windows: where the daemon runs: native (default; jerboad.exe with VMs on Spark over the Windows Hypervisor Platform) or wsl (the dedicated WSL2 distro)",
		field: func(c *config.Config) *string { return &c.Daemon.Backend },
		parse: func(v string) (string, error) {
			switch strings.ToLower(v) {
			case config.BackendNative:
				return "", nil // the default is stored as no choice
			case config.BackendWSL:
				return config.BackendWSL, nil
			}
			return "", fmt.Errorf("daemon.backend must be native or wsl, got %q", v)
		},
		launch: true,
	},
	{
		name:  "daemon.jerboad_path",
		help:  "macOS and native Windows: absolute path of the jerboad that `jerboa daemon start` runs (default: the one beside jerboa)",
		field: func(c *config.Config) *string { return &c.Daemon.JerboadPath },
		parse: func(v string) (string, error) {
			if !filepath.IsAbs(v) {
				return "", fmt.Errorf("daemon.jerboad_path must be an absolute path, got %q", v)
			}
			return filepath.Clean(v), nil
		},
		launch: true,
	},
	{
		name:   "daemon.metrics_addr",
		help:   "host:port the daemon serves Prometheus metrics on, e.g. 127.0.0.1:9090",
		field:  func(c *config.Config) *string { return &c.Daemon.MetricsAddr },
		parse:  parseHostPort("daemon.metrics_addr"),
		launch: true,
	},
	{
		name:   "daemon.ui_addr",
		help:   "host:port the daemon serves its dashboard on, e.g. 127.0.0.1:8080",
		field:  func(c *config.Config) *string { return &c.Daemon.UIAddr },
		parse:  parseHostPort("daemon.ui_addr"),
		launch: true,
	},
	{
		name:   "daemon.trace_addr",
		help:   "OTLP gRPC host:port the daemon exports traces to, e.g. localhost:4317",
		field:  func(c *config.Config) *string { return &c.Daemon.TraceAddr },
		parse:  parseHostPort("daemon.trace_addr"),
		launch: true,
	},
	{
		name:  "daemon.log_format",
		help:  "daemon log format: text or json",
		field: func(c *config.Config) *string { return &c.Daemon.LogFormat },
		parse: func(v string) (string, error) {
			switch f := strings.ToLower(v); f {
			case "text", "json":
				return f, nil
			}
			return "", fmt.Errorf("daemon.log_format must be text or json, got %q", v)
		},
		launch: true,
	},
	{
		name:   "daemon.observability_token",
		help:   "token that scraping metrics and opening the dashboard require (generated when either is enabled)",
		field:  func(c *config.Config) *string { return &c.Daemon.ObservabilityToken },
		parse:  parseSecret("daemon.observability_token"),
		secret: true,
		launch: true,
	},
}

// lookupConfigKey finds a key by its full name or, for the [daemon] table,
// by its name alone (endpoint, metrics_addr), in any case.
func lookupConfigKey(name string) (configKey, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, k := range configKeys {
		if n == k.name || "daemon."+n == k.name {
			return k, nil
		}
	}
	return configKey{}, fmt.Errorf("unknown config key %q (jerboa config list shows them)", name)
}

// display is how a stored value is shown: secrets masked, and an unset
// hypervisor as the auto it means.
func (k configKey) display(v string) string {
	switch {
	case k.name == "hypervisor" && v == "":
		return "auto"
	case k.name == "daemon.backend" && v == "":
		return config.BackendNative
	case k.secret && v != "":
		return maskSecret(v)
	}
	return v
}

// maskSecret hides a secret but its last four characters, and those too
// when it is short enough that four would give much of it away.
func maskSecret(v string) string {
	if len(v) < 16 {
		return "********"
	}
	return "********" + v[len(v)-4:]
}

func parseSecret(name string) func(string) (string, error) {
	return func(v string) (string, error) {
		if v == "" {
			return "", fmt.Errorf("%s: the value is empty; to remove it use jerboa config unset %s", name, name)
		}
		for _, r := range v {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return "", fmt.Errorf("%s must not contain spaces or control characters", name)
			}
		}
		return v, nil
	}
}

func parseHostPort(name string) func(string) (string, error) {
	return func(v string) (string, error) {
		_, port, err := net.SplitHostPort(v)
		if err != nil {
			return "", fmt.Errorf("%s must be host:port, e.g. 127.0.0.1:9090 (an empty host, as in :9090, listens on every interface), got %q", name, v)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%s: port must be 1-65535, got %q", name, port)
		}
		return v, nil
	}
}

func configKeysHelp() string {
	var b strings.Builder
	for _, k := range configKeys {
		fmt.Fprintf(&b, "  %-28s %s\n", k.name, k.help)
	}
	return b.String()
}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage jerboa configuration",
		Long: `Read and change ~/.jerboa/config.toml.

Keys:

` + configKeysHelp() + `
Keys of the [daemon] table may be given without "daemon.". The tokens are
read from standard input and never printed in full.`,
	}
	cmd.AddCommand(
		newConfigSetCmd(),
		newConfigGetCmd(),
		newConfigUnsetCmd(),
		newConfigListCmd(),
	)
	return cmd
}

func newConfigSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set a configuration value",
		Long: `Set a configuration value.

Keys:

` + configKeysHelp() + `
A token is read from the first line of standard input, so it stays out of the
process list and the shell history:

  printf '%s\n' "$TOKEN" | jerboa config set daemon.token -

The settings of the [daemon] table other than endpoint reach a daemon that
jerboa starts (macOS, and Windows inside the WSL2 distro) the next time it
starts it: jerboa daemon restart. A Linux daemon run by systemd has its own
flags.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			var value string
			switch {
			case key.secret && (len(args) == 1 || args[1] == "-"):
				if value, err = readTokenLine(cmd.InOrStdin(), "jerboa config set "+key.name+" -"); err != nil {
					return fmt.Errorf("%s: %w", key.name, err)
				}
			case key.secret:
				return fmt.Errorf("%s is read from standard input, not the command line, where other users and the shell history see it: printf '%%s\\n' \"$TOKEN\" | jerboa config set %s -", key.name, key.name)
			case len(args) == 1:
				return fmt.Errorf("config set %s needs a value", key.name)
			default:
				value = args[1]
			}
			stored, err := key.parse(value)
			if err != nil {
				return err
			}

			cfgPath := config.DefaultPath()
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			*key.field(cfg) = stored
			// Metrics and the dashboard refuse to start without a token, so
			// enabling them here creates it as `jerboa daemon start` would.
			if key.name == "daemon.metrics_addr" || key.name == "daemon.ui_addr" {
				ensureObservabilityToken(cfg)
				if cfg.Daemon.ObservabilityToken == "" {
					return fmt.Errorf("%s: could not generate the observability token it needs; nothing was changed", key.name)
				}
			}
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s = %s\n", key.name, key.display(stored))
			if key.launch {
				fmt.Fprintln(cmd.ErrOrStderr(), "Applies the next time jerboa starts the daemon: jerboa daemon restart")
			}
			return nil
		},
	}
}

func newConfigGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Get a configuration value",
		Long:  "Print a configuration value; empty when it is not set. Tokens are masked.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			cfg, err := config.Load(config.DefaultPath())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), key.display(*key.field(cfg)))
			return nil
		},
	}
}

func newConfigUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove a configuration value, restoring its default",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := lookupConfigKey(args[0])
			if err != nil {
				return err
			}
			cfgPath := config.DefaultPath()
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			if *key.field(cfg) == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is not set\n", key.name)
				return nil
			}
			// The daemon refuses to serve metrics or the dashboard without
			// it, so it goes only with them.
			if key.name == "daemon.observability_token" && (cfg.Daemon.MetricsAddr != "" || cfg.Daemon.UIAddr != "") {
				return fmt.Errorf("daemon.observability_token is needed while daemon.metrics_addr or daemon.ui_addr is set: unset those first, or replace the token with jerboa config set daemon.observability_token -")
			}
			*key.field(cfg) = ""
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s unset\n", key.name)
			if key.launch {
				fmt.Fprintln(cmd.ErrOrStderr(), "Applies the next time jerboa starts the daemon: jerboa daemon restart")
			}
			return nil
		},
	}
}

func newConfigListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List every configuration key and its value",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(config.DefaultPath())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, k := range configKeys {
				v := k.display(*k.field(cfg))
				if v == "" {
					v = "(not set)"
				}
				fmt.Fprintf(out, "%s = %s\n", k.name, v)
			}
			return nil
		},
	}
}
