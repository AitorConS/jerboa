package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/wslboot"
	"github.com/AitorConS/jerboa/internal/wsldistro"
	"github.com/spf13/cobra"
)

var version = "dev"

func main() {
	// Re-executed to start mkfs (a registry push or pull) without ambient
	// capabilities, when the CLI was given any.
	childproc.HandleReexec()
	if err := newRootCmd().Execute(); err != nil {
		// Errors carry text from the daemon, registries and project files.
		fmt.Fprintln(os.Stderr, "Error:", sanitizeTerminal(err.Error()))
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var (
		endpoint   string // resolved daemon endpoint passed to subcommands
		hostFlag   string
		socketFlag string
		storePath  string
		outputFmt  string
		verbose    bool
	)

	root := &cobra.Command{
		Use:     "jerboa",
		Short:   "Unikernel engine CLI",
		Version: version,
		// A command that fails at runtime (VM not found, build error, daemon
		// unreachable) should print just its error, not the whole Usage/Flags block
		// — the latter buried the actual message on nearly every error (E2E finding
		// F-004). Cobra still prints usage for flag/argument PARSE errors, which is
		// where it helps. SilenceErrors lets main() print the error once, with a
		// consistent "Error:" prefix, instead of cobra also printing it.
		SilenceUsage:  true,
		SilenceErrors: true,
		// Resolve the daemon endpoint before any subcommand runs:
		// --host > --socket > JERBOA_HOST > config file > platform default.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			override := hostFlag
			if override == "" {
				override = socketFlag
			}
			endpoint = config.ResolveEndpoint(override)
			// Hand a config-file token to api.Dial through the session token,
			// not the environment, so child processes do not inherit it.
			config.SetSessionToken("")
			if tok := config.ResolveToken(); tok != "" {
				config.SetSessionToken(tok)
			}
			if nativeLifecycle() && config.ResolveToken() == "" && endpoint == config.DefaultEndpoint() {
				if tok, _, err := wslboot.LoadDaemonFile(daemonJSONPath()); err == nil && tok != "" {
					config.SetSessionToken(tok)
				}
			}
			// On Windows the daemon lives in the dedicated WSL2 distro: auto-start
			// it for any daemon-backed command, like Docker Desktop, and dial the
			// distro's VM IP (loopback does not reach a secondary distro).
			if windowsNativeDaemon() && needsDaemon(cmd) {
				// The native daemon starts on first use, as the WSL2 one does.
				if err := ensureNativeDaemon(cmd.Context(), endpoint); err != nil {
					return err
				}
				return nil
			}
			if runtime.GOOS == "windows" && strings.HasPrefix(endpoint, "tcp://") && needsDaemon(cmd) {
				dial, err := ensureDaemon(cmd.Context(), override)
				if err != nil {
					return err
				}
				endpoint = dial
			}
			return nil
		},
	}
	root.PersistentFlags().StringVarP(&hostFlag, "host", "H", "",
		"jerboad daemon endpoint (unix:///path or tcp://host:port)")
	root.PersistentFlags().StringVar(&socketFlag, "socket", "",
		"jerboad daemon socket path (deprecated: use --host)")
	_ = root.PersistentFlags().MarkDeprecated("socket", "use --host instead")
	root.PersistentFlags().StringVar(&storePath, "store",
		defaultStorePath(), "local image store path")
	root.PersistentFlags().StringVar(&outputFmt, "output", "table",
		"output format: table or json")
	root.PersistentFlags().BoolVarP(&verbose, "verbose", "V", false,
		"show raw build and download output (useful for debugging)")

	root.AddCommand(
		newRunCmd(&endpoint),
		newBuildCmd(&endpoint, &verbose),
		newInitCmd(),
		newImagesCmd(&endpoint, &outputFmt),
		newRmiCmd(&endpoint),
		newTagCmd(&endpoint),
		newPushCmd(&endpoint),
		newPullCmd(&endpoint),
		newLoginCmd(),
		newLogoutCmd(),
		newRegistryCmd(),
		newSignCmd(&endpoint),
		newVerifyCmd(&endpoint),
		newPsCmd(&endpoint, &outputFmt),
		newStatusCmd(&endpoint, &outputFmt),
		newLogsCmd(&endpoint),
		newStopCmd(&endpoint),
		newRmCmd(&endpoint),
		newInspectCmd(&endpoint),
		newExecCmd(&endpoint),
		newComposeCmd(&endpoint, &outputFmt),
		newVolumeCmd(&endpoint, &storePath, &outputFmt, &verbose),
		newKernelCmd(&verbose),
		newVersionCmd(&endpoint),
		newPkgCmd(&endpoint),
		newNetworkCmd(&endpoint, &outputFmt),
		newSnapshotCmd(&endpoint, &outputFmt),
		newDNSCmd(&endpoint, &outputFmt),
		newStatsCmd(&endpoint, &outputFmt),
		newConfigCmd(),
		newSystemCmd(&endpoint, &outputFmt),
		newDoctorCmd(&endpoint, &outputFmt),
	)
	// The daemon command group manages the dedicated WSL2 distro that hosts
	// jerboad on Windows (import/start/stop). On Linux jerboad runs natively
	// (see scripts/install.sh), so the group has nothing to do and is hidden.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		root.AddCommand(newDaemonCmd())
	}
	explainArgCounts(root)
	return root
}

// needsDaemon reports whether the command (or any ancestor) talks to the
// daemon. Local-only command groups and the bare root are excluded so that
// e.g. `jerboa config` or `jerboa kernel` never spin up WSL.
func needsDaemon(cmd *cobra.Command) bool {
	// `pkg load` downloads a package and then builds AND runs an image through
	// the daemon (api.Dial → Image.Build/VM.Run), so despite living in the
	// otherwise-local `pkg` group it must trigger the same Windows distro
	// auto-boot and endpoint resolution — otherwise it dials the loopback
	// default and fails with "connection refused" (E2E finding, same class as
	// F-019 for sign/verify).
	if cmd.Name() == "load" && cmd.Parent() != nil && cmd.Parent().Name() == "pkg" {
		return true
	}
	// sign/verify are intentionally NOT excluded here: they resolve the image's
	// disk digest through the daemon (api.Dial → Image.Get), so on Windows they
	// must trigger the same distro auto-boot and endpoint/token resolution as any
	// other daemon-backed command — otherwise they dial the loopback default
	// (which never reaches the WSL distro) with no auth token and fail with
	// "connection refused" / "authentication required" (E2E finding F-019).
	// Every volume command uses the daemon-owned store, including create,
	// list and migration. Keep the whole group on the remote-command path.
	localGroups := map[string]bool{
		"config": true, "kernel": true, "pkg": true,
		"completion": true, "help": true,
		"daemon": true, "init": true, "version": true,
		// The doctor reports an unreachable daemon as a finding; it brings
		// the Windows daemon up itself.
		"doctor": true,
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "jerboa" && c.Parent() == nil {
			break // reached root
		}
		if localGroups[c.Name()] {
			return false
		}
	}
	return cmd.Name() != "jerboa"
}

// ensureDaemon makes sure the WSL2 daemon is running and returns the address the
// client should dial. override, when non-empty, is an explicit --host that wins
// over the distro's auto-discovered VM IP.
func ensureDaemon(ctx context.Context, override string) (string, error) {
	token := config.ResolveToken()
	if token == "" {
		t, err := wslboot.LoadOrCreateToken(daemonJSONPath())
		if err != nil {
			return "", fmt.Errorf("daemon token: %w", err)
		}
		token = t
		config.SetSessionToken(token)
	}
	// The daemon lives in the dedicated jerboa distro; auto-boot requires it.
	installed, err := wsldistro.Exists()
	if err != nil {
		return "", err
	}
	if !installed {
		return "", fmt.Errorf("the %q WSL2 distro is not installed — run: jerboa daemon install", wsldistro.Name)
	}

	dial := override
	if dial == "" {
		d, derr := distroDialEndpoint()
		if derr != nil {
			return "", derr
		}
		dial = d
	}

	var hypervisor string
	var obs wslboot.Observability
	if cfg, cerr := config.Load(config.DefaultPath()); cerr == nil {
		hypervisor = cfg.Hypervisor
		obs = observabilityFromConfig(cfg)
	}
	if err := wslboot.EnsureDaemon(ctx, wslboot.Config{
		Endpoint:       dial,
		ListenEndpoint: distroListenEndpoint(),
		Distro:         wsldistro.Name,
		User:           daemonLaunchUser,
		Token:          token,
		Hypervisor:     hypervisor,
		Observability:  obs,
	}); err != nil {
		return "", err
	}
	// Record the rendezvous so later runs and `jerboa daemon` reach the same
	// daemon with the same secret.
	_ = wslboot.SaveDaemonFile(daemonJSONPath(), token, dial)
	return dial, nil
}

// observabilityFromConfig maps the persisted [daemon] observability settings to
// the wslboot launch config, so every managed-daemon launch (auto-boot and
// explicit `daemon start`) enables the same metrics/UI/tracing/log-format.
func observabilityFromConfig(cfg *config.Config) wslboot.Observability {
	return wslboot.Observability{
		MetricsAddr: cfg.Daemon.MetricsAddr,
		UIAddr:      cfg.Daemon.UIAddr,
		TraceAddr:   cfg.Daemon.TraceAddr,
		LogFormat:   cfg.Daemon.LogFormat,
		Token:       cfg.Daemon.ObservabilityToken,
	}
}

// ensureObservabilityToken generates and records a token for the managed
// daemon's metrics and dashboard when either is enabled and none exists yet.
// It reports whether cfg changed and needs saving.
func ensureObservabilityToken(cfg *config.Config) bool {
	if cfg.Daemon.ObservabilityToken != "" || (cfg.Daemon.MetricsAddr == "" && cfg.Daemon.UIAddr == "") {
		return false
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return false
	}
	cfg.Daemon.ObservabilityToken = hex.EncodeToString(b)
	fmt.Fprintln(os.Stderr, "Metrics and the dashboard need the token stored as observability_token in "+config.DefaultPath())
	return true
}

// daemonJSONPath returns the path to the client-owned daemon secret file.
//
// It is config.DaemonFilePath, so without a home directory the file lives in
// the same per-user fallback as the config (and is read and written through
// its ownership checks by wslboot) rather than in ./.jerboa, which would put
// the daemon token wherever the command happened to run.
func daemonJSONPath() string {
	return config.DaemonFilePath()
}

func defaultStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".jerboa/images"
	}
	return home + "/.jerboa/images"
}
