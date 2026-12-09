//go:build linux || (darwin && arm64) || (windows && amd64)

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/dnsserver"
	"github.com/AitorConS/jerboa/internal/httpauth"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/metrics"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/registry/cas"
	"github.com/AitorConS/jerboa/internal/slogformat"
	"github.com/AitorConS/jerboa/internal/snapshot"
	"github.com/AitorConS/jerboa/internal/tools"
	"github.com/AitorConS/jerboa/internal/tracing"
	"github.com/AitorConS/jerboa/internal/ui"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/vmdns"
	"github.com/AitorConS/jerboa/internal/volume"
)

var version = "dev"

func main() {
	// Re-executed to start a VMM or mkfs without the daemon's capabilities.
	childproc.HandleReexec()
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var (
		hostFlag       string
		socketFlag     string
		authTokenFlag  string
		storePath      string
		vmStoreType    string
		metricsAddr    string
		uiAddr         string
		logFormat      string
		traceAddr      string
		obsToken       string
		sparkBin       string
		fcKernelPath   string
		fcSecurityPath string
		toolsDir       string
		vmDiskDir      string
		jerboaKernel   string
		nativePeering  string
		vmLogMaxBytes  int64
		memoryReclaim  bool
		allowInsecure  bool
		authTokenFile  string
		obsTokenFile   string
		snapshotDir    string
		snapshotCount  int
		snapshotBytes  int64
	)
	root := &cobra.Command{
		Use:     "jerboad",
		Short:   "Unikernel engine daemon",
		Version: version,
		RunE: func(cmd *cobra.Command, _ []string) error {
			endpoint := hostFlag
			if endpoint == "" {
				endpoint = socketFlag
			}
			if endpoint == "" {
				endpoint = config.DefaultEndpoint()
			}
			authToken, err := resolveSecret(authTokenFlag, authTokenFile, "JERBOA_AUTH_TOKEN")
			if err != nil {
				return err
			}
			// Fail closed: a TCP endpoint with no token is reachable by any local
			// process (and, depending on bind address, the LAN). A daemon that can
			// create VMs, delete resources, and build images must not serve one
			// unauthenticated unless the operator explicitly opts in.
			if authToken == "" && strings.HasPrefix(endpoint, "tcp://") && !allowInsecure {
				return fmt.Errorf("jerboad: refusing to serve TCP endpoint %q without authentication; "+
					"set --auth-token or JERBOA_AUTH_TOKEN, or pass --insecure to override", endpoint)
			}
			if err := checkTokenStrength(endpoint, authToken, allowInsecure); err != nil {
				return err
			}
			if obsToken, err = resolveSecret(obsToken, obsTokenFile, "JERBOA_OBSERVABILITY_TOKEN"); err != nil {
				return err
			}
			if err := checkExposure(metricsAddr, uiAddr, obsToken, allowInsecure); err != nil {
				return err
			}
			if err := checkObservabilityTokenStrength(metricsAddr, uiAddr, obsToken, allowInsecure); err != nil {
				return err
			}
			vm.SetVMLogMaxBytes(vmLogMaxBytes)
			vm.SetMemoryReclaim(memoryReclaim)
			var fcOpts []vm.FCOption
			if fcSecurityPath != "" {
				data, err := os.ReadFile(fcSecurityPath)
				if err != nil {
					return fmt.Errorf("read the Spark security policy: %w", err)
				}
				if !json.Valid(data) {
					return fmt.Errorf("the Spark security policy must be valid JSON")
				}
				fcOpts = append(fcOpts, vm.WithFCSecurity(data))
			}
			// Without --spark-security, guests resolve names through this
			// upstream, which JERBOA_DNS_UPSTREAM replaces.
			dns := "1.1.1.1:53"
			if upstream, exists := os.LookupEnv("JERBOA_DNS_UPSTREAM"); exists {
				dns = upstream
			}
			fcOpts = append(fcOpts, vm.WithFCDefaultDNS(dns))
			if jerboaKernel == "" {
				jerboaKernel = besideDaemon(jerboaKernelName)
			}
			if jerboaKernel != "" {
				fcOpts = append(fcOpts, vm.WithFCJerboaKernel(jerboaKernel))
			}
			if err := restrictDataDirs(jerboaHome(), storePath, volumeStorePath(storePath), composeStorePath(storePath),
				filepath.Join(filepath.Dir(storePath), "blobs"), vmDiskDir, snapshotDir, vmsDir(), networksDir()); err != nil {
				return fmt.Errorf("jerboad: %w", err)
			}
			fcOpts = append(fcOpts, snapshotStoreOption(snapshotDir, snapshot.Limits{MaxCount: snapshotCount, MaxBytes: snapshotBytes}))
			switch nativePeering {
			case "auto", "":
			case "off":
				network.SetNativePeering(false)
			default:
				return fmt.Errorf("jerboad: --native-peering %q is invalid (want auto or off)", nativePeering)
			}
			return serve(cmd.Context(), endpoint, authToken, obsToken, storePath, vmStoreType, metricsAddr, uiAddr, logFormat, traceAddr, sparkBin, fcKernelPath, jerboaKernel, toolsDir, vmDiskDir, fcOpts...)
		},
	}
	root.Flags().StringVarP(&hostFlag, "host", "H", "",
		"daemon listen endpoint (unix:///path or tcp://host:port)")
	root.Flags().StringVar(&socketFlag, "socket", "",
		"Unix socket path for VM management API (deprecated: use --host)")
	_ = root.Flags().MarkDeprecated("socket", "use --host instead")
	root.Flags().StringVar(&authTokenFlag, "auth-token", "",
		"shared secret required from clients via Auth.Hello (env: JERBOA_AUTH_TOKEN); empty disables auth")
	// A secret on the command line is readable by every local user through
	// ps and /proc/<pid>/cmdline; the file and environment forms are not.
	_ = root.Flags().MarkDeprecated("auth-token", "it exposes the token to other local users; use --auth-token-file or JERBOA_AUTH_TOKEN")
	root.Flags().StringVar(&authTokenFile, "auth-token-file", "",
		"file holding the client auth token (mode 0600); alternative to JERBOA_AUTH_TOKEN")
	root.Flags().BoolVar(&allowInsecure, "insecure", false,
		"allow serving a TCP endpoint, or metrics and the dashboard off loopback, without a token (unsafe; a Unix socket needs no token)")
	root.Flags().StringVar(&sparkBin, "spark-bin", hypervisorpkg.DefaultBin,
		"Spark executable (default: spark on the PATH, else beside jerboad)")
	root.Flags().StringVar(&fcSecurityPath, "spark-security", "",
		"Spark security policy JSON: the outbound and DNS permissions of guests, replacing the default (public addresses only)")
	root.Flags().StringVar(&fcKernelPath, "spark-kernel", "",
		"the C kernel, which Spark boots on macOS only (default: tools-dir/kernel.img)")
	root.Flags().StringVar(&jerboaKernel, "jerboa-kernel", "",
		"the Rust kernel, which boots images built with jerboa build --kernel jerboa (default: "+jerboaKernelName+" beside jerboad); the only kernel Spark boots on Linux and Windows")
	root.Flags().StringVar(&burrowPath, "burrow", "",
		"burrow tool that makes images for the Rust kernel (default: burrow on the PATH)")
	root.Flags().StringVar(&toolsDir, "tools-dir", "",
		"directory holding the kernel build toolchain (mkfs, boot.img, kernel.img); empty downloads/caches under ~/.jerboa/tools")
	root.Flags().StringVar(&snapshotDir, "snapshot-dir", defaultSnapshotPath(),
		"private snapshot store")
	root.Flags().IntVar(&snapshotCount, "snapshot-max-count", 16,
		"maximum number of stored snapshots (0 disables the limit)")
	root.Flags().Int64Var(&snapshotBytes, "snapshot-max-bytes", 32<<30,
		"maximum total bytes of stored snapshots (0 disables the limit)")
	root.Flags().StringVar(&storePath, "store", defaultStorePath(),
		"image store root directory")
	root.Flags().StringVar(&vmDiskDir, "vm-disk-dir", defaultVMDiskPath(),
		"directory for per-VM private boot disks; place it on the image store's filesystem so disks are cloned instead of copied")
	root.Flags().StringVar(&vmStoreType, "vm-store", "file",
		"VM state store backend: file (default) or sqlite")
	root.Flags().Int64Var(&vmLogMaxBytes, "vm-log-max-bytes", 0,
		"max in-memory serial log bytes retained per VM (0 uses the 4 MiB default)")
	root.Flags().BoolVar(&memoryReclaim, "memory-reclaim", true,
		"return the memory Rust-kernel guests free to the host (virtio-balloon free page reporting)")
	root.Flags().StringVar(&metricsAddr, "metrics-addr", "",
		"HTTP address for Prometheus metrics (e.g. :9090); empty disables metrics")
	root.Flags().StringVar(&uiAddr, "ui-addr", "",
		"HTTP address for web dashboard (e.g. 127.0.0.1:8080); empty disables dashboard; needs an observability token")
	root.Flags().StringVar(&logFormat, "log-format", "text",
		"log format: text (default) or json")
	root.Flags().StringVar(&traceAddr, "trace-addr", "",
		"OTLP gRPC address for trace export (e.g. localhost:4317); empty disables tracing")
	root.Flags().StringVar(&obsToken, "observability-token", "",
		"read-only bearer token required to scrape --metrics-addr and the --ui-addr dashboard (env: JERBOA_OBSERVABILITY_TOKEN); "+
			"kept separate from --auth-token so scraping never grants daemon access")
	_ = root.Flags().MarkDeprecated("observability-token", "it exposes the token to other local users; use --observability-token-file or JERBOA_OBSERVABILITY_TOKEN")
	root.Flags().StringVar(&obsTokenFile, "observability-token-file", "",
		"file holding the observability token (mode 0600); alternative to JERBOA_OBSERVABILITY_TOKEN")
	root.Flags().StringVar(&nativePeering, "native-peering", "auto",
		"direct VM-to-VM links on macOS networks: auto (when Spark supports them) or off (every frame crosses the switch)")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return removedFlagError(err) })
	return root
}

// removedClusterFlags are the flags of the cluster membership support that
// was removed. A daemon started with one of them is told why it fails rather
// than only that the flag is unknown.
var removedClusterFlags = []string{"cluster-addr", "cluster-token", "cluster-token-file", "insecure-cluster", "join"}

// removedFlagError explains an unknown-flag error for a removed cluster flag
// and returns every other error unchanged.
func removedFlagError(err error) error {
	for _, name := range removedClusterFlags {
		if err.Error() == "unknown flag: --"+name {
			return fmt.Errorf("jerboad: unknown flag --%s: cluster support was removed from Jerboa; "+
				"remove --%s (and any other cluster flag or JERBOA_CLUSTER_TOKEN) from the daemon's command line", name, name)
		}
	}
	return err
}

func serve(ctx context.Context, endpoint, authToken, obsToken, storePath, vmStoreType, metricsAddr, uiAddr, logFormat, traceAddr, sparkBin, cKernelPath, jerboaKernel, toolsDir, vmDiskDir string, fcOpts ...vm.FCOption) error {
	setupLogger(logFormat)

	// Where the kernel build toolchain (mkfs, boot.img, kernel.img) lives. An
	// explicit --tools-dir wins; otherwise fall back to the cached default,
	// which is downloaded on first use.
	if toolsDir == "" {
		toolsDir = defaultToolsPath()
	}

	// Spark is the one hypervisor: a host that cannot run it has nothing to
	// run VMs with, and the daemon says why instead of starting.
	if problem := sparkHostProblem(); problem != "" {
		return fmt.Errorf("jerboad: %s cannot run VMs on this host: %s", hypervisorpkg.Label, problem)
	}
	binDir := ""
	if exe, err := os.Executable(); err == nil {
		binDir = filepath.Dir(exe)
	}
	sparkBin, err := hypervisorpkg.Find(sparkBin, binDir)
	if err != nil {
		return fmt.Errorf("jerboad: %w", err)
	}
	// The kernel VMs boot. Only macOS boots the C kernel, from the toolset
	// (whose version marker Daemon.Version reports) unless it was named by
	// path; elsewhere Spark offers only the Rust kernel's profile.
	kernelDir := ""
	if runtime.GOOS == "darwin" {
		if cKernelPath == "" {
			cKernelPath = filepath.Join(toolsDir, "kernel.img")
			kernelDir = toolsDir
		}
		if _, err := os.Stat(cKernelPath); err != nil {
			slog.Warn("jerboad: no C kernel to boot; only images built with --kernel jerboa will run", "kernel", cKernelPath, "err", err)
		}
	} else {
		if cKernelPath != "" {
			return fmt.Errorf("jerboad: --spark-kernel names the C kernel, which Spark boots on macOS only; this host boots --jerboa-kernel")
		}
		if jerboaKernel == "" {
			return fmt.Errorf("jerboad: %s on %s boots the jerboa kernel only: put %s beside jerboad or pass --jerboa-kernel PATH", hypervisorpkg.Label, runtime.GOOS, jerboaKernelName)
		}
		cKernelPath = jerboaKernel
	}

	vmStore, err := newVMStore(vmStoreType, vmsDir())
	if err != nil {
		return fmt.Errorf("jerboad: vm store: %w", err)
	}

	// Created early (no dependencies beyond version) so the manager below can
	// be wired with WithFCMetrics for lifecycle counters.
	collectors := metrics.NewCollectors(version)

	// Opened before the VM manager, which consults it to skip re-hashing
	// store disks it has already verified, and early enough for the metrics
	// updater below to poll the real image count. Nil-safe: the updater and
	// Server.SetImageStore both tolerate a nil store.
	var imgStore *image.Store
	if store, ierr := image.NewStore(storePath); ierr != nil {
		slog.Warn("jerboad: image store unavailable", "err", ierr)
	} else {
		imgStore = store
	}
	trusted := func(path, digest string) bool { return imgStore != nil && imgStore.Trusted(path, digest) }

	slog.Info("jerboad: using "+hypervisorpkg.Label, "bin", sparkBin, "kernel", cKernelPath, "jerboa_kernel", jerboaKernel)
	fcOpts = append(fcOpts, vm.WithFCStore(vmStore), vm.WithFCMetrics(collectors), vm.WithFCDiskDir(vmDiskDir), vm.WithFCTrustedImages(trusted))
	mgr := vm.NewFirecrackerManager(sparkBin, cKernelPath, fcOpts...)

	netStore, err := network.NewStore(networksDir())
	if err != nil {
		return fmt.Errorf("jerboad: network store: %w", err)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	traceProvider, err := tracing.NewProvider(ctx, traceAddr, version)
	if err != nil {
		return fmt.Errorf("jerboad: tracing: %w", err)
	}
	defer func() {
		if err := traceProvider.Shutdown(context.Background()); err != nil {
			slog.Warn("trace provider shutdown", "err", err)
		}
	}()

	if metricsAddr != "" {
		warnIfExposed("metrics", metricsAddr, obsToken != "")
		go func() {
			if err := metrics.Serve(ctx, metricsAddr, obsToken, collectors); err != nil {
				slog.Error("metrics server", "err", err)
			}
		}()
		go metrics.NewVMStateUpdater(collectors, mgr, imgStore, 5*time.Second).Run(ctx)
	}

	if uiAddr != "" {
		if obsToken == "" {
			slog.Warn("dashboard is served without authentication; any local user can read VM names, addresses and logs",
				"addr", uiAddr)
		}
		go func() {
			if err := ui.Serve(ctx, uiAddr, obsToken, mgr, version, ui.WithGuestSource(guestSource(netStore))); err != nil {
				slog.Error("dashboard server", "err", err)
			}
		}()
	}

	// Guests on a network resolve each other's names, answered in the
	// switch; other names go to the upstream of Spark's DNS policy.
	upstream, err := mgr.GuestDNSUpstream()
	if err != nil {
		return fmt.Errorf("spark DNS policy: %w", err)
	}
	vm.WithFCGuestDNS(dnsserver.New(vmdns.NewResolver(mgr), upstream).Answer)(mgr)
	store := mgr.Store()
	if err := store.Restore(); err != nil {
		slog.Warn("jerboad: failed to restore VMs from disk", "err", err)
	}

	// Interrupted snapshot lifecycles are resolved before host runtime
	// adoption so a restored guest is adopted like any other running VM and a
	// rolled-back one is never re-attached.
	if err := mgr.RecoverSnapshotOperations(ctx); err != nil {
		return fmt.Errorf("recover snapshot operations: %w", err)
	}
	if err := mgr.RestoreHostRuntime(ctx); err != nil {
		return fmt.Errorf("restore native runtime: %w", err)
	}
	// Runs after restore and adoption so disks of re-adopted running VMs stay.
	vm.SweepBootDisks(vmDiskDir, store)
	// Earlier daemons left the image a rebuild replaced behind; reclaim those,
	// keeping every image a known VM boots from.
	if imgStore != nil {
		inUse := vm.ImageDigestsInUse(store.List())
		if removed, err := imgStore.PruneUnreferenced(func(d string) bool { return inUse[d] }); err != nil {
			slog.Warn("image store: prune unreferenced images", "err", err)
		} else if len(removed) > 0 {
			slog.Info("image store: removed unreferenced images", "count", len(removed))
		}
	}
	vmSrv, err := apiserver.NewServer(mgr, netStore, endpoint, stop, version)
	if err != nil {
		return fmt.Errorf("jerboad: vm server: %w", err)
	}
	vmSrv.SetCollectors(collectors)
	vmSrv.SetKernelDir(kernelDir)

	// Require a token on every connection when one is configured. A TCP
	// endpoint without a token is reachable by any local process, so warn.
	if authToken != "" {
		vmSrv.SetAuthToken(authToken)
		slog.Info("jerboad: client authentication enabled")
	} else if strings.HasPrefix(endpoint, "tcp://") {
		slog.Warn("jerboad: TCP endpoint without --auth-token is reachable by any local process; set a token")
	}
	if addr, ok := strings.CutPrefix(endpoint, "tcp://"); ok && !httpauth.IsLoopbackAddr(addr) {
		// Clients authenticate with a challenge, so the token itself is never
		// sent, but the session that follows is not encrypted.
		slog.Warn("jerboad: the API is reachable from other hosts and its traffic is not encrypted; "+
			"prefer a Unix socket or 127.0.0.1, or tunnel it (for example over SSH)", "endpoint", endpoint)
	}

	// Attach the daemon's image store (opened earlier, above) so it can
	// resolve image references for VM.Run and serve Image.List/Image.Remove.
	if imgStore != nil {
		vmSrv.SetImageStore(imgStore)
		// Enable server-side image builds (Image.Build) with a lazy mkfs
		// resolver: the kernel toolchain is downloaded (and cached) on the first
		// build instead of blocking startup.
		vmSrv.EnableImageBuildResolver(func(rctx context.Context) (image.MkfsFunc, error) {
			slog.Info("jerboad: resolving mkfs toolchain for image build", "tools_dir", toolsDir)
			return tools.ResolveMkfs(rctx, toolsDir, "")
		})
		slog.Info("jerboad: image build enabled", "store", storePath)
		if tool := resolveBurrow(burrowPath); tool != "" {
			vmSrv.EnableBurrow(func(ctx context.Context, args ...string) *exec.Cmd {
				return exec.CommandContext(ctx, tool, args...)
			})
			slog.Info("jerboad: images for the jerboa kernel can be built", "burrow", tool)
		}
		// Builds are recorded as recipes over a content-addressed blob store
		// beside the image store, so images can be pushed to a registry.
		blobsPath := filepath.Join(filepath.Dir(storePath), "blobs")
		if blobs, err := cas.New(blobsPath); err != nil {
			slog.Warn("jerboad: blob store unavailable; builds will not record recipes", "err", err)
		} else {
			vmSrv.EnableRecipes(blobs, func(platform string) (*image.Toolset, error) {
				return tools.ToolsetFor(toolsDir, platform)
			})
			vmSrv.EnableRegistry(func(ctx context.Context, version string) (string, error) {
				return tools.MkfsForVersion(ctx, toolsDir, version)
			})
		}
	}
	if volStore, err := volume.NewStore(volumeStorePath(storePath)); err != nil {
		slog.Warn("jerboad: volume store unavailable", "err", err)
	} else {
		vmSrv.SetVolumeStore(volStore)
	}
	// Compose projects are kept by the daemon, so every client (the CLI on
	// either side of WSL, Jerboa Desktop) sees and takes down the same stacks.
	if composeStore, err := compose.OpenStore(composeStorePath(storePath)); err != nil {
		slog.Warn("jerboad: compose store unavailable; compose commands are disabled", "err", err)
	} else {
		vmSrv.SetComposeStore(composeStore)
	}
	// What `jerboa system df`, `system prune` and `doctor` measure, clean and
	// check. VM records are directories only with the file store.
	sysPaths := apiserver.SystemPaths{DataDir: filepath.Dir(storePath), VMDisks: vmDiskDir, Tools: toolsDir}
	if vmStoreType == "file" || vmStoreType == "" {
		sysPaths.VMs = vmsDir()
	}
	vmSrv.SetSystemPaths(sysPaths)

	// Enable on-demand TFS formatting of attached volumes (lazy mkfs resolver).
	// Volumes are created as sparse files in the daemon-owned store;
	// the daemon formats them with a label the first time they are attached.
	vmSrv.EnableVolumeFormatResolver(func(rctx context.Context) (volume.Formatter, error) {
		slog.Info("jerboad: resolving mkfs toolchain for volume format", "tools_dir", toolsDir)
		return tools.ResolveVolumeFormatter(rctx, toolsDir, "")
	})

	// Enable Volume.Seed: populate a volume's disk with an initialized filesystem
	// (e.g. a database's pre-initialized data dir) streamed from the client, via
	// the same mkfs toolchain.
	vmSrv.EnableVolumeSeedResolver(func(rctx context.Context) (volume.Seeder, error) {
		slog.Info("jerboad: resolving mkfs toolchain for volume seed", "tools_dir", toolsDir)
		return tools.ResolveVolumeSeeder(rctx, toolsDir, "")
	})

	slog.Info("jerboad listening", "endpoint", endpoint)

	if err := vmSrv.Serve(ctx); err != nil {
		return fmt.Errorf("jerboad serve: %w", err)
	}
	slog.Info("jerboad shutdown complete")
	return nil
}

// sparkHostProblem is hypervisor.HostProblem, which tests of a daemon that
// runs no VM replace.
var sparkHostProblem = hypervisorpkg.HostProblem

func defaultToolsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "tools")
	}
	return filepath.Join(home, ".jerboa", "tools")
}

func defaultSnapshotPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "snapshots")
	}
	return filepath.Join(home, ".jerboa", "snapshots")
}

// snapshotStoreOption opens the store only when the Firecracker manager is
// built. An unusable store disables snapshots instead of the daemon.
func snapshotStoreOption(dir string, limits snapshot.Limits) vm.FCOption {
	return func(m *vm.FirecrackerManager) {
		store, err := snapshot.Open(dir, limits)
		if err != nil {
			slog.Warn("jerboad: snapshots disabled", "dir", dir, "err", err)
			return
		}
		vm.WithFCSnapshotStore(store)(m)
	}
}

func defaultStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".jerboa/images"
	}
	return home + "/.jerboa/images"
}

func newVMStore(storeType, dir string) (vm.Store, error) {
	switch storeType {
	case "sqlite":
		sqliteStore, err := vm.NewSQLiteStore(filepath.Join(dir, "vms.db"))
		if err != nil {
			return nil, fmt.Errorf("sqlite store: %w", err)
		}
		m := vm.NewMigrator(dir, sqliteStore)
		if _, err := m.Migrate(); err != nil {
			slog.Warn("jerboad: file-to-sqlite migration errors", "err", err)
		}
		return sqliteStore, nil
	case "file", "":
		return vm.NewFileStore(dir), nil
	default:
		return nil, fmt.Errorf("unknown vm-store backend %q (use file or sqlite)", storeType)
	}
}

func defaultVMDiskPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".jerboa/vm-disks"
	}
	return home + "/.jerboa/vm-disks"
}

func vmsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".jerboa/vms"
	}
	return home + "/.jerboa/vms"
}

func networksDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".jerboa/networks"
	}
	return home + "/.jerboa/networks"
}

func setupLogger(format string) {
	switch format {
	case "json":
		slog.SetDefault(slog.New(slogformat.NewJSONHandler(os.Stderr)))
	default:
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})))
	}
}

func volumeStorePath(storePath string) string {
	return filepath.Join(filepath.Dir(storePath), "volumes")
}

// composeStorePath is where the daemon keeps compose projects. It is not the
// CLI's own compose directory, which earlier clients used for their state.
func composeStorePath(storePath string) string {
	return filepath.Join(filepath.Dir(storePath), "compose-projects")
}

// minTCPTokenLength is the shortest token accepted on a TCP endpoint, which
// any local process (or, bound off loopback, any host) can try tokens on.
// Generated tokens are 64 hex characters.
const minTCPTokenLength = 32

// checkTokenStrength refuses a guessable token on a TCP endpoint. A Unix
// socket is already limited to its owner by file permissions.
func checkTokenStrength(endpoint, token string, allowInsecure bool) error {
	if token == "" || allowInsecure || !strings.HasPrefix(endpoint, "tcp://") || len(token) >= minTCPTokenLength {
		return nil
	}
	return fmt.Errorf("jerboad: the auth token for TCP endpoint %q is too short (%d characters, want at least %d); "+
		"generate one with: openssl rand -hex 32", endpoint, len(token), minTCPTokenLength)
}

// checkObservabilityTokenStrength refuses a guessable observability token
// when metrics or the dashboard listen off loopback, where other hosts can try
// tokens. --insecure, which allows those listeners with no token at all, also
// allows a short one.
func checkObservabilityTokenStrength(metricsAddr, uiAddr, token string, allowInsecure bool) error {
	if token == "" || allowInsecure || len(token) >= minTCPTokenLength {
		return nil
	}
	for _, addr := range []string{metricsAddr, uiAddr} {
		if addr != "" && !httpauth.IsLoopbackAddr(addr) {
			return fmt.Errorf("jerboad: the observability token is too short for %q, which is reachable from other hosts "+
				"(%d characters, want at least %d); generate one with: openssl rand -hex 32 and put it in "+
				"--observability-token-file or JERBOA_OBSERVABILITY_TOKEN (observability_token in ~/.jerboa/config.toml for a daemon "+
				"that jerboa starts), or bind metrics and the dashboard to 127.0.0.1",
				addr, len(token), minTCPTokenLength)
		}
	}
	return nil
}

// resolveSecret returns a secret from, in order, its (deprecated) flag, a
// file, or an environment variable. The file must not be readable by group
// or others, since it would hand the secret to other local users.
func resolveSecret(flagValue, file, envVar string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if file != "" {
		info, err := os.Stat(file)
		if err != nil {
			return "", fmt.Errorf("jerboad: %w", err)
		}
		why, err := secretExposed(file, info)
		if err != nil {
			return "", fmt.Errorf("jerboad: %w", err)
		}
		if why != "" {
			return "", fmt.Errorf("jerboad: %s is readable by other users: %s", file, why)
		}
		data, err := os.ReadFile(file) //nolint:gosec // operator-chosen secret file
		if err != nil {
			return "", fmt.Errorf("jerboad: %w", err)
		}
		v := strings.TrimSpace(string(data))
		if v == "" {
			return "", fmt.Errorf("jerboad: %s is empty", file)
		}
		return v, nil
	}
	return os.Getenv(envVar), nil
}

// checkExposure refuses to serve metrics off loopback without a token, and the
// dashboard without a token at all, unless the operator opts out explicitly.
// The dashboard shows VM names, addresses and serial logs, and every local
// user can reach loopback.
func checkExposure(metricsAddr, uiAddr, obsToken string, allowInsecure bool) error {
	if metricsAddr != "" && obsToken == "" && !allowInsecure && !httpauth.IsLoopbackAddr(metricsAddr) {
		return fmt.Errorf("jerboad: refusing to serve --metrics-addr %q off loopback without a token; "+
			"bind it to 127.0.0.1, set --observability-token-file or JERBOA_OBSERVABILITY_TOKEN, or pass --insecure", metricsAddr)
	}
	if uiAddr != "" && obsToken == "" && !allowInsecure {
		return fmt.Errorf("jerboad: refusing to serve the --ui-addr %q dashboard without a token, since other local users can reach it; "+
			"set --observability-token-file or JERBOA_OBSERVABILITY_TOKEN, or pass --insecure", uiAddr)
	}
	return nil
}

// warnIfExposed logs a warning when an auxiliary HTTP endpoint is bound to a
// non-loopback address without a token, since that hands its data (VM names,
// IPs or logs) to anyone who can reach the port.
func warnIfExposed(kind, addr string, hasToken bool) {
	if hasToken || httpauth.IsLoopbackAddr(addr) {
		return
	}
	slog.Warn("endpoint is exposed without authentication; bind to 127.0.0.1 or set a token",
		"endpoint", kind, "addr", addr)
}

// guestSource reports whether ip is an address a guest on one of the jerboa
// networks in netStore connects from. Loopback is never a guest's source, and
// is answered without reading the store. When the store cannot be read the
// address is treated as a guest's: the dashboard then refuses non-loopback
// clients rather than risk serving a guest.
func guestSource(netStore *network.Store) func(net.IP) bool {
	return func(ip net.IP) bool {
		if ip.IsLoopback() {
			return false
		}
		held, err := netStore.HoldsAddress(ip)
		if err != nil {
			slog.Warn("dashboard: cannot read the guest networks; refusing a non-loopback client", "err", err)
			return true
		}
		return held
	}
}

// burrowPath is --burrow: the tool that makes images for the Rust kernel.
// A flag of the daemon read by serve.
var burrowPath string

// resolveBurrow returns the burrow tool to build images for the Rust
// kernel with: the one named, or burrow on the PATH; empty when there is
// none, and such builds are then refused with a reason.
func resolveBurrow(named string) string {
	if named != "" {
		if info, err := os.Stat(named); err != nil || !info.Mode().IsRegular() {
			slog.Warn("jerboad: --burrow names no file; images for the jerboa kernel cannot be built", "path", named)
			return ""
		}
		return named
	}
	if beside := besideDaemon("burrow" + exeSuffix); beside != "" {
		return beside
	}
	path, err := exec.LookPath("burrow")
	if err != nil {
		return ""
	}
	return path
}

// exeSuffix ends the name of an executable on this host.
var exeSuffix = map[bool]string{true: ".exe"}[runtime.GOOS == "windows"]

// jerboaKernelName is the Rust kernel's file in an installation, beside
// jerboad.
const jerboaKernelName = "jkernel"

// besideDaemon returns the path of name in the daemon's own directory when a
// regular file is there, as an installation lays them out; empty otherwise.
func besideDaemon(name string) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	path := filepath.Join(filepath.Dir(exe), name)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

// jerboaHome is ~/.jerboa, whose files are all jerboa's, or "" without a
// home directory.
func jerboaHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".jerboa")
}
