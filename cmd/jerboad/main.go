//go:build linux || (darwin && arm64) || (windows && amd64)

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/apiserver"
	"github.com/AitorConS/jerboa/internal/childproc"
	"github.com/AitorConS/jerboa/internal/compose"
	"github.com/AitorConS/jerboa/internal/config"
	"github.com/AitorConS/jerboa/internal/dnsserver"
	"github.com/AitorConS/jerboa/internal/httpauth"
	hypervisorpkg "github.com/AitorConS/jerboa/internal/hypervisor"
	"github.com/AitorConS/jerboa/internal/image"
	"github.com/AitorConS/jerboa/internal/metrics"
	"github.com/AitorConS/jerboa/internal/netconst"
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
	"github.com/spf13/cobra"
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
		qemuBin        string
		storePath      string
		vmStoreType    string
		metricsAddr    string
		uiAddr         string
		logFormat      string
		traceAddr      string
		obsToken       string
		hypervisor     string
		fcBin          string
		fcKernelPath   string
		fcSecurityPath string
		toolsDir       string
		vmDiskDir      string
		fcMetricsDir   string
		jerboaKernel   string
		portPublish    string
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
				if !hypervisorpkg.SparkHost {
					return fmt.Errorf("--fc-security is only supported with Spark (macOS and Windows)")
				}
				data, err := os.ReadFile(fcSecurityPath)
				if err != nil {
					return fmt.Errorf("read the Spark security policy: %w", err)
				}
				if !json.Valid(data) {
					return fmt.Errorf("the Spark security policy must be valid JSON")
				}
				fcOpts = append(fcOpts, vm.WithFCSecurity(data))
			}
			if hypervisorpkg.SparkHost {
				// Without --spark-security, Spark guests resolve names where
				// QEMU guests do.
				dns := "1.1.1.1:53"
				if upstream, exists := os.LookupEnv("JERBOA_DNS_UPSTREAM"); exists {
					dns = upstream
				}
				fcOpts = append(fcOpts, vm.WithFCDefaultDNS(dns))
			}
			if jerboaKernel == "" {
				jerboaKernel = besideDaemon(jerboaKernelName)
			}
			if jerboaKernel != "" {
				// The Rust kernel takes its configuration on the control
				// channel: Spark answers it on macOS, the daemon on QEMU
				// and, over vsock, on Firecracker.
				fcOpts = append(fcOpts, vm.WithFCJerboaKernel(jerboaKernel))
				qemuJerboaKernel = jerboaKernel
			}
			if fcMetricsDir != "" {
				if runtime.GOOS != "linux" {
					return fmt.Errorf("--fc-metrics-dir is only supported on Linux")
				}
				fcOpts = append(fcOpts, vm.WithFCMetricsDir(fcMetricsDir))
			}
			if err := restrictDataDirs(jerboaHome(), storePath, volumeStorePath(storePath), composeStorePath(storePath),
				filepath.Join(filepath.Dir(storePath), "blobs"), vmDiskDir, snapshotDir, vmsDir(), networksDir()); err != nil {
				return fmt.Errorf("jerboad: %w", err)
			}
			if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows" {
				fcOpts = append(fcOpts, snapshotStoreOption(snapshotDir, snapshot.Limits{MaxCount: snapshotCount, MaxBytes: snapshotBytes}))
			}
			switch nativePeering {
			case "auto", "":
			case "off":
				network.SetNativePeering(false)
			default:
				return fmt.Errorf("jerboad: --native-peering %q is invalid (want auto or off)", nativePeering)
			}
			if runtime.GOOS == "linux" {
				mode, err := network.InitPortPublishing(portPublish)
				if err != nil {
					return fmt.Errorf("jerboad: %w", err)
				}
				slog.Info("jerboad: published ports", "mode", mode)
				defer network.ShutdownPortPublishing()
			}
			return serve(cmd.Context(), endpoint, authToken, obsToken, qemuBin, storePath, vmStoreType, metricsAddr, uiAddr, logFormat, traceAddr, hypervisor, fcBin, fcKernelPath, toolsDir, vmDiskDir, fcOpts...)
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
	root.Flags().StringVar(&qemuBin, "qemu", vm.DefaultQEMUBinary(),
		"QEMU binary to use")
	root.Flags().StringVar(&hypervisor, "hypervisor", "",
		"Hypervisor backend: "+hypervisorpkg.Values()+" (overrides ~/.jerboa/config.toml; default auto: "+hypervisorpkg.Label+" where the host can run it, else QEMU)")
	microVMFlags(root.Flags(), &fcBin, &fcSecurityPath, &fcKernelPath, &fcMetricsDir)
	root.Flags().StringVar(&jerboaKernel, "jerboa-kernel", "",
		"the Rust kernel, which boots images built with jerboa build --kernel jerboa (Spark on macOS, QEMU, and Firecracker on x86_64 Linux)")
	root.Flags().StringVar(&burrowPath, "burrow", "",
		"burrow tool that makes images for the Rust kernel (default: burrow on the PATH)")
	root.Flags().StringVar(&toolsDir, "tools-dir", "",
		"directory holding the kernel build toolchain (mkfs, boot.img, kernel.img); empty downloads/caches under ~/.jerboa/tools")
	root.Flags().StringVar(&snapshotDir, "snapshot-dir", defaultSnapshotPath(),
		"private snapshot store (Firecracker on Linux, Spark on macOS)")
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
		"return the memory guests free to the host (virtio-balloon free page reporting; Firecracker and QEMU on Linux)")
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
	root.Flags().StringVar(&portPublish, "port-publish", network.PublishAuto,
		"how published ports reach guests on Linux: auto (kernel NAT for clients on this host when available, else userspace proxy), "+
			"nat, nat-lan (kernel NAT for clients on other hosts too, as Docker does; those connections skip the host's INPUT firewall rules) or proxy")
	root.Flags().StringVar(&nativePeering, "native-peering", "auto",
		"direct VM-to-VM links on macOS networks: auto (when the VMM supports them) or off (every frame crosses the switch)")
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

// qemuJerboaKernel is --jerboa-kernel, for the QEMU manager serve makes.
var qemuJerboaKernel string

func serve(ctx context.Context, endpoint, authToken, obsToken, qemuBin, storePath, vmStoreType, metricsAddr, uiAddr, logFormat, traceAddr, hypervisor, fcBin, fcKernelPath, toolsDir, vmDiskDir string, fcOpts ...vm.FCOption) error {
	setupLogger(logFormat)

	// Where the kernel build toolchain (mkfs, boot.img, kernel.img) lives. An
	// explicit --tools-dir wins; otherwise fall back to the cached default,
	// which is downloaded on first use.
	if toolsDir == "" {
		toolsDir = defaultToolsPath()
	}

	vmStore, err := newVMStore(vmStoreType, vmsDir())
	if err != nil {
		return fmt.Errorf("jerboad: vm store: %w", err)
	}

	// Created early (no dependencies beyond version) so hypervisor managers
	// below can be wired with WithMetrics/WithFCMetrics for lifecycle counters.
	collectors := metrics.NewCollectors(version)

	// chosenByHost: nobody asked for this hypervisor, so what the microVM
	// backend still lacks (its kernel) sends the daemon to QEMU instead of
	// failing.
	chosenByHost := false
	// Resolve hypervisor: flag > config file > whatever this host can run.
	hypervisorReason := "chosen with --hypervisor"
	if hypervisor == "" {
		cfg, err := config.Load(config.DefaultPath())
		if err != nil {
			slog.Warn("jerboad: could not read config, choosing the hypervisor from the host", "err", err)
		} else {
			hypervisor = cfg.Hypervisor
			hypervisorReason = "chosen in " + config.DefaultPath()
		}
	}
	// "spark" on macOS (and "firecracker", which earlier releases wrote
	// there) names the microVM backend.
	parsed, err := hypervisorpkg.Parse(hypervisor)
	if err != nil {
		return fmt.Errorf("jerboad: unknown hypervisor %q (valid: %s)", hypervisor, hypervisorpkg.Values())
	}
	hypervisor = parsed
	binDir := ""
	if exe, err := os.Executable(); err == nil {
		binDir = filepath.Dir(exe)
	}
	// What this host can run, whatever was chosen: a daemon held on QEMU
	// says so when the microVM backend would run here.
	hostChoice := hypervisorpkg.Default(fcBin, binDir)
	firecrackerAvailable := hostChoice.Name == hypervisorpkg.Firecracker
	if hypervisor == "" || hypervisor == hypervisorpkg.Auto {
		// The microVM backend wherever it can run; QEMU where it cannot (no
		// KVM, no VMM binary, an older macOS).
		hypervisor = hostChoice.Name
		if hostChoice.FCBin != "" {
			fcBin = hostChoice.FCBin
		}
		hypervisorReason = hostChoice.Reason
		slog.Info("jerboad: no hypervisor was chosen", "using", hypervisorpkg.Public(hypervisor), "because", hostChoice.Reason)
		chosenByHost = true
	} else if hypervisor == hypervisorpkg.QEMU && firecrackerAvailable {
		// Releases before 0.59 wrote hypervisor = "qemu" into the config
		// without being asked, so this may not be anyone's choice.
		slog.Info("jerboad: this host can run "+hypervisorpkg.Label+", but QEMU was chosen; `jerboa config set hypervisor auto` selects "+hypervisorpkg.Label,
			"qemu", hypervisorReason)
	}

	// Opened before the VM managers, which consult it to skip re-hashing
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

	var mgr interface {
		vm.Manager
		Store() vm.Store
	}
	// The kernel VMs boot comes from toolsDir, whose version marker
	// Daemon.Version reports, unless it was named by path.
	kernelDir := toolsDir
	if hypervisor == hypervisorpkg.Firecracker && fcKernelPath != "" {
		kernelDir = ""
	}
	if hypervisor == hypervisorpkg.Firecracker {
		var kerr error
		if runtime.GOOS == "windows" {
			// Spark on the Windows Hypervisor Platform boots the Rust
			// kernel only: it is the one kernel there is, and images of
			// the C kernel are refused with a reason when they are run.
			if qemuJerboaKernel == "" {
				kerr = fmt.Errorf("spark on Windows boots the jerboa kernel only: put %s beside jerboad.exe or pass --jerboa-kernel PATH", jerboaKernelName)
			}
			fcKernelPath = qemuJerboaKernel
			kernelDir = ""
		} else if runtime.GOOS == "darwin" && fcKernelPath == "" {
			fcKernelPath = filepath.Join(toolsDir, "kernel.img")
			if _, err := os.Stat(fcKernelPath); err != nil {
				kerr = fmt.Errorf("spark needs the ARM64 ELF kernel: build kernel PLATFORM=virt and pass --spark-kernel or --tools-dir: %w", err)
			}
		}
		if kerr == nil && fcKernelPath == "" {
			slog.Info("jerboad: ensuring Firecracker kernel is available", "dir", toolsDir)
			dlCtx, dlCancel := context.WithTimeout(ctx, 5*time.Minute)
			defer dlCancel()
			var err error
			fcKernelPath, err = tools.EnsureFCKernel(dlCtx, toolsDir)
			if err != nil {
				kerr = fmt.Errorf("jerboad: download Firecracker kernel: %w", err)
			}
		}
		switch {
		case kerr != nil && chosenByHost:
			slog.Warn("jerboad: "+hypervisorpkg.Label+" has no kernel to boot; using QEMU", "err", kerr)
			hypervisor = "qemu"
			hypervisorReason = hypervisorpkg.Label + " has no kernel to boot"
			firecrackerAvailable = false
		case kerr != nil:
			return kerr
		}
	}
	if runtime.GOOS == "windows" && hypervisor != hypervisorpkg.Firecracker {
		// There is no QEMU on Windows: a daemon that cannot run Spark has
		// nothing to run VMs with.
		return fmt.Errorf("jerboad: Spark cannot run VMs on this Windows: %s", hypervisorReason)
	}
	switch hypervisor {
	case hypervisorpkg.Firecracker:
		slog.Info("jerboad: using the "+hypervisorpkg.Label+" hypervisor", "bin", fcBin, "kernel", fcKernelPath)
		fcOpts = append(fcOpts, vm.WithFCStore(vmStore), vm.WithFCMetrics(collectors), vm.WithFCDiskDir(vmDiskDir), vm.WithFCTrustedImages(trusted))
		mgr = vm.NewFirecrackerManager(fcBin, fcKernelPath, fcOpts...)
	case "qemu":
		// JERBOA_GUEST_HOST_ACCESS=1 restores guest access to the host's
		// loopback and private addresses on macOS (Linux: the guard, below).
		hostAccess := os.Getenv("JERBOA_GUEST_HOST_ACCESS") == "1"
		mgr = vm.NewQEMUManager(qemuBin, vm.WithStore(vmStore), vm.WithMetrics(collectors), vm.WithKernel(filepath.Join(toolsDir, "kernel.img")), vm.WithDiskDir(vmDiskDir), vm.WithTrustedImages(trusted), vm.WithGuestHostAccess(hostAccess), vm.WithJerboaKernel(qemuJerboaKernel))
	default:
		return fmt.Errorf("jerboad: unknown hypervisor %q (valid: %s)", hypervisor, hypervisorpkg.Values())
	}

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

	if qm, ok := mgr.(*vm.QEMUManager); ok {
		dnsUpstream := "1.1.1.1:53"
		if upstream, exists := os.LookupEnv("JERBOA_DNS_UPSTREAM"); exists {
			dnsUpstream = upstream
		}
		vm.WithGuestDNS(dnsserver.New(vmdns.NewResolver(mgr), dnsUpstream).Answer)(qm)
	}
	if fm, ok := mgr.(*vm.FirecrackerManager); ok && hypervisorpkg.SparkHost {
		upstream, err := fm.GuestDNSUpstream()
		if err != nil {
			return fmt.Errorf("spark DNS policy: %w", err)
		}
		vm.WithFCGuestDNS(dnsserver.New(vmdns.NewResolver(mgr), upstream).Answer)(fm)
	}
	store := mgr.Store()
	if err := store.Restore(); err != nil {
		slog.Warn("jerboad: failed to restore VMs from disk", "err", err)
	}

	// Interrupted snapshot lifecycles are resolved before host runtime
	// adoption so a restored guest is adopted like any other running VM and a
	// rolled-back one is never re-attached.
	if snap, ok := mgr.(interface{ RecoverSnapshotOperations(context.Context) error }); ok {
		if err := snap.RecoverSnapshotOperations(ctx); err != nil {
			return fmt.Errorf("recover snapshot operations: %w", err)
		}
	}
	if runtime.GOOS == "linux" {
		// Before the re-adopted VMs get their published ports back: kernel
		// NAT publishes on 127.0.0.1 only while the guard is loaded.
		if err := network.EnsureDNSAddress(netconst.DNSAnycastIP); err != nil {
			slog.Warn("jerboad: guest dns address setup failed", "err", err)
		}
		// Isolate guest networks from the host's loopback, from each other
		// and from address spoofing between guests. VMs on networks do not
		// start while it is not loaded, unless the operator opted out.
		guardOpts := network.GuardOptions{
			AllowUnguarded: os.Getenv(network.AllowUnguardedEnv) == "1",
			// As on macOS: guests reach the host and private networks
			// only when the operator says so.
			HostAccess: os.Getenv("JERBOA_GUEST_HOST_ACCESS") == "1",
		}
		if err := network.InstallGuard(netconst.DNSAnycastIP, guardOpts); err != nil {
			if !network.CheckGuard().Enforced {
				slog.Warn("jerboad: guest network guard not installed; guests on networks run without isolation (set by "+network.AllowUnguardedEnv+"=1, or not enforced on WSL)", "err", err)
			} else {
				slog.Error("jerboad: guest network guard not installed; VMs on networks will not start until it is (install nftables, or set "+network.AllowUnguardedEnv+"=1 to run them without isolation)", "err", err)
			}
		}
	}
	if native, ok := mgr.(interface{ RestoreHostRuntime(context.Context) error }); ok {
		if err := native.RestoreHostRuntime(ctx); err != nil {
			return fmt.Errorf("restore native runtime: %w", err)
		}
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
	vmSrv.SetHypervisor(api.DaemonHypervisor{Name: hypervisorpkg.Public(hypervisor), Reason: hypervisorReason, FirecrackerAvailable: firecrackerAvailable})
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

	if runtime.GOOS == "linux" {
		// Start the guest DNS server so VMs can resolve each other by name on their
		// network. The reserved address is bound to loopback and reached by guests
		// through their default gateway; queries are scoped by source IP. Address
		// setup is best-effort (it is idempotent and usually already in place from a
		// prior run), and the server starts regardless so a benign "already
		// assigned" never disables name resolution.
		// (The address and the guard were set up before the VMs that
		// outlived the previous daemon got their published ports back.)
		// A firewall reload ("flush ruleset") removes the guard behind the
		// daemon: reinstall it, and keep guests off the host's loopback
		// while it cannot be.
		go network.WatchGuard(ctx, network.GuardCheckInterval)
		// Upstream resolver for names the daemon does not own. Overridable so
		// restricted/offline environments can point at their own resolver (or set
		// it empty to disable forwarding).
		dnsUpstream := "1.1.1.1:53"
		if v, set := os.LookupEnv("JERBOA_DNS_UPSTREAM"); set {
			dnsUpstream = v
		}
		dnsSrv := dnsserver.New(vmdns.NewResolver(mgr), dnsUpstream)
		// Close the listener on shutdown so ListenAndServe returns cleanly.
		go func() {
			<-ctx.Done()
			_ = dnsSrv.Close()
		}()
		go func() {
			addr := net.JoinHostPort(netconst.DNSAnycastIP, strconv.Itoa(netconst.DNSPort))
			// A freshly restarted daemon can briefly race the previous process's
			// UDP socket; retry the bind a few times before giving up.
			var err error
			for attempt := 0; attempt < 10; attempt++ {
				err = dnsSrv.ListenAndServe(addr)
				if err == nil {
					return // clean shutdown (listener closed)
				}
				// Stop retrying once the daemon is shutting down.
				if ctx.Err() != nil {
					return
				}
				slog.Warn("jerboad: guest dns server bind failed; retrying", "attempt", attempt+1, "err", err)
				time.Sleep(time.Second)
			}
			// Another process has the address: name it, since the daemon
			// goes on without guest DNS and guests then fail to resolve
			// names, far from this line.
			heldBy := "not found"
			if errors.Is(err, syscall.EADDRINUSE) {
				if hs, herr := dnsserver.Holders(addr); herr != nil {
					heldBy = herr.Error()
				} else if len(hs) > 0 {
					names := make([]string, len(hs))
					for i, h := range hs {
						names[i] = h.String()
					}
					heldBy = strings.Join(names, ", ")
				}
				slog.Error("jerboad: guest dns server not started: another process holds its address; guests on networks cannot resolve names until it is stopped and jerboad restarted",
					"addr", addr, "held_by", heldBy, "err", err)
				return
			}
			slog.Error("jerboad: guest dns server not started; guests on networks cannot resolve names", "addr", addr, "err", err)
		}()

	}

	slog.Info("jerboad listening", "endpoint", endpoint, "hypervisor", hypervisor)

	if err := vmSrv.Serve(ctx); err != nil {
		return fmt.Errorf("jerboad serve: %w", err)
	}
	slog.Info("jerboad shutdown complete")
	return nil
}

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
// A flag of the daemon read by serve, like the hypervisor's own.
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

// jerboaKernelName is the Rust kernel's file in a Windows installation,
// beside jerboad.exe.
const jerboaKernelName = "jkernel"

// besideDaemon returns the path of name in the daemon's own directory when a
// regular file is there, as a Windows installation lays them out; empty
// otherwise, and always off Windows, where the kernel and tools are named.
func besideDaemon(name string) string {
	if runtime.GOOS != "windows" {
		return ""
	}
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
