package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/naming"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/signing"
)

func newRunCmd(socketPath *string) *cobra.Command {
	var (
		memory      string
		cpus        int
		ports       []string
		envs        []string
		envFile     string
		name        string
		rm          bool
		volumes     []string
		attach      bool
		raw         bool
		detach      bool
		ipAddr      string
		network     string
		emulateX86  bool
		healthCheck string
		restart     string
		verify      string
		cpuShares   uint64
		memoryMax   string
		diskIOPS    uint64
		diskBPS     string

		diskIOEngine string
		volumeCache  string
		pullPolicy   string
	)
	cmd := &cobra.Command{
		Use:   "run <image>",
		Short: "Create and start a unikernel VM (image = path or name:tag)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			imgArg := args[0]
			// A file path is sent to the daemon as a direct image path; a
			// name:tag reference is resolved by the daemon against its store.
			imageRef, imagePath, err := splitImageArg(imgArg)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			// The daemon resolves paths from its own working directory.
			if imagePath != "" {
				if abs, absErr := filepath.Abs(imagePath); absErr == nil {
					imagePath = abs
				}
			}

			// The flags that decide how the image is found and checked are
			// read before anything reaches the daemon.
			if err := checkImageFlags(imageRef, verify, pullPolicy); err != nil {
				return fmt.Errorf("run: %w", err)
			}

			portMaps, err := api.ParsePortMaps(ports)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			// --port without --network is decided by the daemon, which knows
			// its own platform: on Linux and WSL the VM joins the default
			// network, which the daemon creates on first use.
			// A VM needs at least one CPU. Rejecting an explicit non-positive value
			// also disambiguates "flag omitted" (inherit the image's baked default)
			// from "explicitly requested", which both map to CPUs == 0 on the wire.
			if cmd.Flags().Changed("cpus") && cpus < 1 {
				return fmt.Errorf("run: --cpus must be at least 1")
			}

			env, err := buildEnv(envs, envFile)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}

			volSpecs, err := resolveVolumes(volumes)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}

			if ipAddr != "" {
				if net.ParseIP(ipAddr) == nil {
					return fmt.Errorf("run: invalid IP address %q", ipAddr)
				}
				if network == "" {
					return fmt.Errorf("run: --ip requires --network")
				}
			}

			var (
				gwIP      string
				bridgeNm  string
				subnetMsk string
			)
			// "none" and "default" are resolved by the daemon: the first is
			// no network, the second is created when it does not exist yet.
			if network != "" && network != netconst.NoNetwork && network != netconst.DefaultNetwork {
				client, err := api.Dial(*socketPath)
				if err != nil {
					return fmt.Errorf("run: connect to daemon: %w", err)
				}
				netInfo, err := client.NetworkGet(cmd.Context(), network)
				if err != nil {
					return fmt.Errorf("run: network %q not found: %w", network, err)
				}
				gwIP = netInfo.Gateway
				bridgeNm = netInfo.Bridge
				subnetMsk = extractMask(netInfo.Subnet)
				if ipAddr != "" && gwIP == "" {
					gwIP = gatewayIP(ipAddr)
				}
				_ = client.Close()
			}

			if cmd.Flags().Changed("attach") {
				detach = false
			}

			client, err := api.Dial(*socketPath)
			if err != nil {
				return fmt.Errorf("run: connect to daemon: %w", err)
			}
			defer func() {
				if closeErr := client.Close(); closeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: close client: %v\n", closeErr)
				}
			}()

			// Leave Memory/CPUs unset unless the user passed the flag, so the
			// daemon can inherit the image's baked [run] defaults. An explicit
			// flag always wins; absent that, the manifest value applies; absent
			// both, the daemon falls back to 256M / 1 CPU.
			reqMemory := ""
			if cmd.Flags().Changed("memory") {
				reqMemory = memory
			}
			reqCPUs := 0
			if cmd.Flags().Changed("cpus") {
				reqCPUs = cpus
			}

			params := api.RunParams{
				EmulateX86:  emulateX86,
				ImagePath:   imagePath,
				Memory:      reqMemory,
				CPUs:        reqCPUs,
				NetworkName: network,
				Env:         env,
				Name:        name,
				AutoRemove:  rm,
				Volumes:     volSpecs,
				Attach:      !detach,
				IPAddress:   ipAddr,
				// A user-supplied --ip is a static address the daemon must reserve
				// and conflict-check. Dynamic addresses are allocated by the daemon.
				StaticIP:   cmd.Flags().Changed("ip"),
				GatewayIP:  gwIP,
				BridgeName: bridgeNm,
				SubnetMask: subnetMsk,
			}
			if cpuShares > 0 {
				params.CPUShares = cpuShares
			}
			if memoryMax != "" {
				memBytes, err := parseByteSize("memory-max", memoryMax)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.MemoryMax = memBytes
			}
			if diskIOPS > 0 {
				params.DiskIOPS = diskIOPS
			}
			params.DiskIOEngine = diskIOEngine
			params.VolumeCache = volumeCache
			if diskBPS != "" && diskBPS != "0" {
				bps, err := parseByteSize("disk-bps", diskBPS)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.DiskBPS = bps
			}
			if healthCheck != "" {
				hc, err := parseHealthCheck(healthCheck)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.HealthCheck = &hc
			}
			if restart != "" {
				rp, err := parseRestartPolicy(restart)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
				params.Restart = &rp
			}
			params.PortMaps = portMaps

			// Every check above is local or about the network: only now is the
			// daemon asked for the image, and pulls it when it is missing.
			storedDigest := ""
			if imageRef != "" {
				imageRef, storedDigest, err = ensureImage(cmd, *socketPath, imageRef, pullPolicy)
				if err != nil {
					return fmt.Errorf("run: %w", err)
				}
			}

			// The image is run by the name:tag given, so its own manifest
			// supplies the run defaults; the digest that was verified is sent
			// along and the daemon refuses to run any other disk. Running by
			// the digest instead would take the defaults from the disk's
			// shared manifest, which another tag of the same disk wrote.
			expectedDigest := ""
			if verify != "off" && imageRef != "" {
				expectedDigest = storedDigest
				if expectedDigest == "" {
					digest, err := imageDigest(cmd, socketPath, imageRef)
					if err != nil {
						return err
					}
					expectedDigest = digest
				}
			}
			if err := verifyImageSignature(cmd, socketPath, imageRef, expectedDigest, verify); err != nil {
				return err
			}
			params.Image = imageRef
			// Set by --verify: the disk whose signature was checked.
			params.ExpectedDigest = expectedDigest

			startTime := time.Now()
			info, err := client.Run(cmd.Context(), params)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			startElapsed := time.Since(startTime)
			for _, n := range info.Notices {
				fmt.Fprintf(cmd.ErrOrStderr(), "notice: %s\n", n)
			}

			if attach {
				// Collect the serial stream so known Nanos failure signatures can
				// be explained once the VM stops (see hints.go).
				collector := newHintCollector(guestOutput(cmd.OutOrStdout(), raw))
				if err := client.Attach(cmd.Context(), info.ID, collector); err != nil {
					return fmt.Errorf("run: attach: %w", err)
				}
				collector.PrintHints(cmd.ErrOrStderr())
				return nil
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", info.ID)
			fmt.Fprintf(cmd.ErrOrStderr(), "Started in %s\n", formatDuration(startElapsed))
			return nil
		},
	}
	cmd.Flags().StringVar(&memory, "memory", "256M", "VM memory (e.g. 256M, 1G)")
	cmd.Flags().IntVar(&cpus, "cpus", 1, "number of virtual CPUs")
	cmd.Flags().StringArrayVarP(&ports, "port", "p", nil, "publish port(s): [bindaddr:]host:guest[/tcp|udp] (repeatable; on Linux and WSL, without --network the VM joins the \"default\" network)")
	cmd.Flags().StringArrayVarP(&envs, "env", "e", nil, "set environment variable KEY=VALUE (repeatable)")
	cmd.Flags().StringVar(&envFile, "env-file", "", "read environment variables from file (one KEY=VALUE per line)")
	cmd.Flags().StringVar(&name, "name", "", "assign a name to the VM instance")
	cmd.Flags().BoolVar(&rm, "rm", false, "automatically remove the VM when it stops")
	cmd.Flags().StringArrayVarP(&volumes, "volume", "v", nil, "mount a volume: name:guestpath[:ro] (repeatable)")
	cmd.Flags().BoolVar(&attach, "attach", false, "attach to VM serial console (blocks until VM stops)")
	cmd.Flags().BoolVar(&raw, "raw", false, "print the serial console unfiltered, terminal control sequences included")
	cmd.Flags().BoolVarP(&detach, "detach", "d", true, "run VM in the background")
	cmd.Flags().StringVar(&ipAddr, "ip", "", "static IP address (requires --network)")
	cmd.Flags().StringVar(&network, "network", "", "network name to attach (managed by 'jerboa network'), or \"none\" for no network; on Linux and WSL a VM that publishes ports without one joins the \"default\" network, created on first use")
	cmd.Flags().BoolVar(&emulateX86, "emulate-x86", false, "explicitly emulate an x86 image on macOS (TCG, slower than ARM64/HVF)")
	cmd.Flags().StringVar(&healthCheck, "health-check", "", "health check: tcp:PORT or http:PORT:/path")
	cmd.Flags().StringVar(&restart, "restart", "", "restart policy: never, on-failure, always[:max-retries]")
	cmd.Flags().StringVar(&verify, "verify", "off", "image signature verification: off, warn, enforce")
	cmd.Flags().StringVar(&pullPolicy, "pull", pullMissing, "pull the image from its registry: missing (when it is not stored here), always, or never")
	cmd.Flags().Uint64Var(&cpuShares, "cpu-shares", 0, "CPU weight (1-10000; Linux cgroup, macOS scheduler priority)")
	cmd.Flags().StringVar(&memoryMax, "memory-max", "", "memory limit (e.g. 512M; Linux hard limit, macOS RSS watchdog)")
	cmd.Flags().Uint64Var(&diskIOPS, "disk-iops", 0, "disk I/O throttle: max IOPS for boot disk (0=no limit)")
	cmd.Flags().StringVar(&diskBPS, "disk-bps", "", "disk I/O throttle: max bytes/sec for boot disk (e.g. 10M, 0=no limit)")
	cmd.Flags().StringVar(&diskIOEngine, "disk-io-engine", "", "host block I/O engine: sync or async (Linux io_uring, 5.10+); default: async on Linux hosts that support it, else sync")
	cmd.Flags().StringVar(&volumeCache, "volume-cache", "", "volume flush handling: writeback (default, guest fsync is durable) or unsafe (faster, may lose data on host crash)")
	return cmd
}

// splitImageArg classifies an image argument. A filesystem path is returned as
// imagePath (validated not to be a raw ELF binary); a name:tag reference is
// returned as imageRef for the daemon to resolve against its store.
func splitImageArg(imgArg string) (imageRef, imagePath string, err error) {
	// A registry reference such as aitorcons/web:v1 names a stored image even
	// though it contains a slash; anything with a path prefix is a file.
	if _, statErr := os.Stat(imgArg); statErr != nil && !isFilePath(imgArg) {
		return imgArg, "", nil
	}
	if isFilePath(imgArg) {
		if err := rejectELF(imgArg); err != nil {
			return "", "", err
		}
		return "", imgArg, nil
	}
	return imgArg, "", nil
}

// rejectELF returns an error if path is an ELF binary instead of a disk image.
func rejectELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return nil // let QEMU produce the real error
	}
	defer func() { _ = f.Close() }()
	magic := make([]byte, 4)
	if _, err := f.Read(magic); err != nil {
		return nil
	}
	if magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		return fmt.Errorf("%s is an ELF binary, not a bootable disk image.\nRun 'jerboa build --name <name> %s' first, then 'jerboa run <name>:latest'", path, path)
	}
	return nil
}

func isFilePath(s string) bool {
	if strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, ".") {
		return true
	}
	// Windows absolute paths: C:\ or C:/
	return len(s) >= 3 && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// buildEnv merges -e flags with an optional --env-file.
// File lines starting with # or empty are ignored.
func buildEnv(envFlags []string, envFile string) ([]string, error) {
	result := make([]string, 0, len(envFlags))

	if envFile == "" {
		return mergeEnv(envFlags), nil
	}
	f, err := os.Open(envFile)
	if err != nil {
		return nil, fmt.Errorf("open env-file %s: %w", envFile, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		result = append(result, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read env-file %s: %w", envFile, err)
	}
	return mergeEnv(append(result, envFlags...)), nil
}

func mergeEnv(values []string) []string {
	out := []string{}
	positions := map[string]int{}
	for _, value := range values {
		key, _, _ := strings.Cut(value, "=")
		if i, ok := positions[key]; ok {
			out[i] = value
		} else {
			positions[key] = len(out)
			out = append(out, value)
		}
	}
	return out
}

// resolveVolumes converts "-v name:guestpath[:ro]" specs to VolumeMountSpec.
// Names are resolved by the daemon, including when it runs on another host.
func resolveVolumes(specs []string) ([]api.VolumeMountSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}

	out := make([]api.VolumeMountSpec, 0, len(specs))
	for _, spec := range specs {
		mount, err := parseNamedVolumeSpec(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, mount)
	}
	return out, nil
}

// parseNamedVolumeSpec leaves lookup to the daemon that owns the volume.
func parseNamedVolumeSpec(spec string) (api.VolumeMountSpec, error) {
	name, path, ro, err := api.ParseVolumeMount(spec)
	if err != nil {
		return api.VolumeMountSpec{}, err
	}
	return api.VolumeMountSpec{Name: name, GuestPath: path, ReadOnly: ro}, nil
}

// parseVolumePortString parses a port spec string into a wire port map.
// Shared with compose.go within the same package.
func parseVolumePortString(s string) (api.PortMapSpec, error) {
	return api.ParsePortMap(s)
}

func volumeStorePath(storePath string) string {
	// Volumes live alongside images but in their own subdirectory.
	idx := strings.LastIndexAny(storePath, "/\\")
	if idx < 0 {
		return "volumes"
	}
	return storePath[:idx+1] + "volumes"
}

// gatewayIP derives a gateway address from a guest IP.
// For a /24 subnet, the gateway is the first host address (x.y.z.1).
// If ipAddr is empty, returns empty.
func gatewayIP(ipAddr string) string {
	if ipAddr == "" {
		return ""
	}
	ip := net.ParseIP(ipAddr)
	if ip == nil {
		return ""
	}
	ip = ip.To4()
	if ip == nil {
		return ""
	}
	ip[3] = 1
	return ip.String()
}

func extractMask(cidr string) string {
	parts := strings.SplitN(cidr, "/", 2)
	if len(parts) == 2 {
		return parts[1]
	}
	return "24"
}

func parseHealthCheck(s string) (api.HealthCheckSpec, error) { return api.ParseHealthCheck(s) }
func parseRestartPolicy(s string) (api.RestartSpec, error)   { return api.ParseRestartPolicy(s) }

// verifyImageSignature checks the signature of a daemon-stored image (by its
// disk digest, looked up when digest is empty) according to the policy.
// File-path runs (empty imageRef) have no store reference to verify.
func verifyImageSignature(cmd *cobra.Command, endpoint *string, imageRef, digest, verifyFlag string) error {
	policy, err := signing.ParseVerifyPolicy(verifyFlag)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if policy == signing.VerifyOff {
		return nil
	}
	if imageRef == "" {
		if policy == signing.VerifyEnforce {
			return fmt.Errorf("run: verify: signature verification requires a name:tag image, not a file path")
		}
		return nil
	}

	if digest == "" {
		digest, err = imageDigest(cmd, endpoint, imageRef)
		if err != nil {
			if policy == signing.VerifyEnforce {
				return fmt.Errorf("run: verify: %w", err)
			}
			log.Printf("warning: verify: %v", err)
			return nil
		}
	}

	sigStore, err := signing.NewStore(signingStorePath())
	if err != nil {
		if policy == signing.VerifyEnforce {
			return fmt.Errorf("run: verify: open signing store: %w", err)
		}
		log.Printf("warning: verify: open signing store: %v", err)
		return nil
	}

	sig, verifyErr := sigStore.VerifyDigest(digest)
	if policy == signing.VerifyWarn {
		if verifyErr != nil {
			log.Printf("warning: verify: %v", verifyErr)
		} else if sig == nil {
			log.Printf("warning: no signature found for %s", imageRef)
		}
		return nil
	}
	if verifyErr != nil {
		return fmt.Errorf("run: verify: %w", verifyErr)
	}
	if sig == nil {
		return fmt.Errorf("run: verify: no signature found for %s", imageRef)
	}
	return nil
}

// parseByteSize parses a binary byte size such as "512M", "1G", "10MB" or
// "10MiB". flag names the flag being parsed so the error points at it.
func parseByteSize(flag, s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	s = strings.TrimSpace(strings.ToUpper(s))
	// Accept the "B", "iB" and "iB"-style spellings users type: 10M, 10MB, 10MiB.
	if strings.HasSuffix(s, "B") {
		s = strings.TrimSuffix(s, "B")
		s = strings.TrimSuffix(s, "I")
	}
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		multiplier = 1024 * 1024 * 1024
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		multiplier = 1024 * 1024
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		multiplier = 1024
		s = strings.TrimSuffix(s, "K")
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid value %q (use e.g. 512M, 1G)", flag, s)
	}
	if val <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %d", flag, val)
	}
	if val > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("%s: %s is too large", flag, s)
	}
	return val * multiplier, nil
}

const (
	pullMissing = "missing"
	pullAlways  = "always"
	pullNever   = "never"
)

// ensureImage makes sure the daemon stores the image a run names, pulling
// it as jerboa pull does when policy asks for it: always, or when the store
// does not hold it (missing). It returns the name:tag to run, which after a
// pull is the one the daemon stored (a digest reference is stored under a
// tag made from the digest), and its disk digest when it was looked up
// (empty with --pull never). A name that is not a registry reference
// (namespace/repository) can only be a local image. Any other failure to
// look the image up ends the run there.
func ensureImage(cmd *cobra.Command, endpoint, ref, policy string) (string, string, error) {
	if policy == pullNever {
		return ref, "", nil
	}
	if policy == pullMissing {
		c, err := api.Dial(endpoint)
		if err != nil {
			return "", "", fmt.Errorf("connect to daemon: %w", err)
		}
		m, err := c.ImageGet(cmd.Context(), ref)
		_ = c.Close()
		switch {
		case err == nil:
			if m.DiskDigest == "" {
				return "", "", fmt.Errorf("the daemon reported no disk digest for %s", ref)
			}
			return ref, m.DiskDigest, nil
		case isMethodNotFound(err):
			// A daemon without an image store: the run reports what it can do.
			return ref, "", nil
		case !api.IsNotFound(err):
			return "", "", err
		}
	}
	if _, err := naming.ParseImageReference(ref); err != nil {
		if policy == pullAlways {
			return "", "", fmt.Errorf("--pull always: %w", err)
		}
		return "", "", fmt.Errorf("image %s is not stored here, and it is not a registry reference to pull (namespace/repository[:tag]): build it with jerboa build, or check the name with jerboa images", ref)
	}
	res, err := pullImage(cmd, endpoint, ref, pullOptions{})
	if err != nil {
		return "", "", fmt.Errorf("pull %s: %w", ref, err)
	}
	return res.Image.Name + ":" + res.Image.Tag, res.Image.DiskDigest, nil
}

// checkImageFlags checks --verify and --pull, which need nothing from the
// daemon to be refused.
func checkImageFlags(imageRef, verify, pull string) error {
	switch pull {
	case pullMissing, pullAlways, pullNever:
	default:
		return fmt.Errorf("--pull must be missing, always or never, not %q", pull)
	}
	policy, err := signing.ParseVerifyPolicy(verify)
	if err != nil {
		return err
	}
	if policy == signing.VerifyEnforce && imageRef == "" {
		return fmt.Errorf("verify: signature verification requires a name:tag image, not a file path")
	}
	return nil
}

// isMethodNotFound reports whether the daemon does not offer the call.
func isMethodNotFound(err error) bool {
	var rpc *api.RPCError
	return errors.As(err, &rpc) && rpc != nil && rpc.Code == -32601
}
