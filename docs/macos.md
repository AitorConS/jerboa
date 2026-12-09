---
layout: default
title: macOS Apple Silicon
description: "The native macOS port of jerboa, a development preview: the ARM64 CLI, daemon, Desktop and filesystem tools, and ARM64 unikernels."
nav_order: 9
---

# macOS Apple Silicon

The native macOS port is a **development preview**. The CLI, daemon, Desktop and filesystem tools run as ARM64 processes on macOS. ARM64 unikernels run on [Spark]({% link macos-spark.md %}), Jerboa's own Firecracker-compatible VMM, on Apple's Hypervisor.framework (HVF). No Linux host VM, WSL or Rosetta is used, and there is no x86 emulation.

The port covers the VM, image, volume, shared-network, DNS, health-check, restart, Compose, snapshot and observability workflows. Linux-specific mechanisms have explicit native alternatives below; scheduler priority and a sampled memory watchdog are **not equivalent to cgroup isolation**. macOS is the only platform where Spark boots the C kernel as well as the Rust kernel.

The published stable kernel toolset targets Linux/x86_64. Native builds compile their own ARM64 tools.

## Build

Use an Apple Silicon Mac with macOS 26, Xcode Command Line Tools, Go 1.25 or newer, Node and pnpm, and a Spark build (see [Spark on macOS]({% link macos-spark.md %})). Install GNU cross-binutils:

```sh
brew install aarch64-elf-binutils
export PATH="/opt/homebrew/bin:$PATH"
./scripts/build-macos.sh
JERBOA_SPARK_BIN="$PWD/../Spark/build/macos-arm64/spark" python3 scripts/test-spark-macos.py
```

The build fetches the kernel's existing pinned source dependencies. Outputs are under `dist/macos-arm64/`: `jerboa`, `jerboad`, native `mkfs` and `dump`, and the ARM64 kernel. `tools/platform.txt` distinguishes this toolset from old Linux caches. The kernel includes the MMIO `fw_cfg` driver for runtime environment and mount injection and supports the GICv3/V2M combination used by HVF.

The smoke test uses an isolated temporary home and exercises one- and four-vCPU boots, environment injection, persistent volumes, TCP/UDP, occupied ports, guest exit, daemon recovery, failure restart and stop. Test data and test VMs are cleaned up afterward.

The implementation has been exercised on one Apple Silicon Mac. This is not a certification of every M-series chip or macOS version. The build explicitly enables cgo for Apple's native resource-accounting API.

Kernel host tests also require Fourmilab `ent` and Python 3. Run
`brew install ent`, then `make test-kernel`. This includes loopback HTTP tests
for the poll/select notifiers and a UDP echo test; no external server is needed.
Set an absolute `OUTDIR` to keep test build output isolated.

## Start the native engine

```sh
./dist/macos-arm64/jerboa daemon start
./dist/macos-arm64/jerboa status
./dist/macos-arm64/jerboa build examples/hello --platform linux/arm64 --name hello
./dist/macos-arm64/jerboa run hello:latest --attach
./dist/macos-arm64/jerboa daemon stop
```

`daemon start` registers `dev.jerboa.daemon` in the current user's GUI launchd domain. It uses a private Unix socket at `~/.jerboa/jerboad.sock`, shares the CLI/Desktop token in `~/.jerboa/daemon.json`, and logs to `~/.jerboa/jerboad.log`. It requires a logged-in GUI session. `restart` and `stop` operate on that named service, never on a PID from a stale file. This preview does not register automatic startup at login.

The bundled daemon and tools are resolved beside the CLI. Spark is found at `JERBOA_SPARK_BIN`, beside `jerboad`, on PATH or at `/opt/homebrew/bin/spark`. To control a different endpoint, use the regular client commands with `--host`; managed start/stop require the default local endpoint.

Managed launches accept and persist `--metrics-addr`, `--ui-addr`, `--trace-addr` and `--log-format`, just as on Linux. For foreground operation, run `jerboad` directly:

```sh
./dist/macos-arm64/jerboad \
  --tools-dir "$PWD/dist/macos-arm64/tools" \
  --spark-bin "$PWD/../Spark/build/macos-arm64/spark"
```

## Desktop

With sibling `jerboa`, `Spark` and `JerboaDesktop` checkouts, stage the native build and the Spark package:

```sh
cd ../JerboaDesktop
pnpm install
./scripts/stage-macos.sh ../jerboa/dist/macos-arm64 <spark-package>
pnpm run dist:mac
```

The ARM64 DMG is written to `dist/` and requires macOS 26+. Its app is self-contained: `Contents/Resources/bin` holds the CLI, daemon, kernel tools, Spark and `engine-version.txt`, and `Contents/Resources/lib` the libraries Spark loads, so nothing else needs installing. Finder launches use the same native launchd lifecycle as the CLI; the app refuses to start the engine outside Applications because launchd keeps the absolute daemon path. Once the engine runs it offers to install `/usr/local/bin/jerboa` and `jerboad` wrappers (administrator prompt) and leaves commands it did not create, such as the pkg installer's, untouched. The native engine updates with the app, rather than through WSL distro updates.

On a release, `build-macos` in the candidate workflow builds the runtime and this DMG on a GitHub-hosted macOS 26 runner and stages it as the `desktop` component's `darwin-arm64` asset. A separate promotion publishes it together with the Windows installer after candidate validation. Neither the runtime nor the DMG is Developer ID signed or notarized yet (binaries keep ad-hoc signatures), so macOS blocks the first launch of a downloaded copy until it is allowed in System Settings → Privacy & Security. See [distribution]({% link macos-distribution.md %}). Windows keeps its WSL lifecycle, but both installers share the same coordinated product release.

## Capabilities and current limits

| Capability | macOS implementation / alternative |
| --- | --- |
| ARM64 boot, stop, kill, console/logs | Spark + HVF |
| Raw ARM64 disks | Direct `jerboa run /path/disk.img` with the ARM64 kernel |
| x86_64 images | Not available: Spark has no emulation, so `--emulate-x86` is refused. Rebuild for `linux/arm64` |
| Go / Rust source builds | Linux guest targets selected by architecture; Rust requires its cross-toolchain |
| Python dependencies | manylinux ARM64/x86 wheels selected by target; cache stamp includes architecture |
| Ops runtime packages | Architecture-specific package lookup, SHA-256 and separate ARM64 cache; Node and Python tested |
| Environment and volume mounts | `opt/uni/*` firmware files; persistent volumes (TFS for the C kernel, Burrow for the Rust kernel) and ephemeral root disks |
| Networks, IPAM and static guest IPs | Private Ethernet switches and gVisor IP stacks, without a kernel TAP driver |
| Guest service DNS | Network-scoped DNS over the virtual gateway; supports the previous preview resolver too |
| Guest outbound networking | Userspace TCP/UDP forwarding to public addresses; the Mac's loopback through the gateway and private addresses only when a `--spark-security` policy allows them |
| Published TCP and UDP ports | Host listeners forwarded into the VM's network; bind failures reject the run |
| TCP/HTTP health checks | Direct guest service checks through the userspace stack; no public port required |
| Restart policies | `never`, `always`, `on-failure`, backoff/max retries; PCI pvpanic reports ARM64 failure |
| Compose | Shared networks, service discovery, dependencies, volumes and teardown |
| CPU, memory, disk and network stats | Apple `proc_pid_rusage` over the VM's process tree + per-VM Ethernet counters; source `darwin-libproc-tree` ([details]({% link macos-stats.md %})) |
| `--cpu-shares` | Mapped to macOS nice priority (0–19); advisory, not proportional cgroup scheduling |
| `--memory-max` | 100ms RSS watchdog stops a VM exceeding the limit; transient overshoot is possible |
| Disk IOPS/BPS limits | Spark's aggregate device limits |
| Daemon crash recovery | Reconnects surviving Spark processes to networks, published ports, probes and collectors |
| Metrics / dashboard / tracing | Shared daemon implementation; managed launchd flags supported |
| Snapshots | VMs of the C kernel on named networks; see [VM snapshots]({% link snapshots.md %}) |
| Image registries, package stores and signing | Shared implementation; Go test suite passes, external service deployments not retested here |

### Native alternatives and exact Linux semantics

Native network addresses belong to the userspace stack, so arbitrary macOS host applications cannot route directly to a guest IP. Publish a port to access the service from the host. Guest-to-guest traffic, internal health checks and DNS use the guest addresses directly.

`--cpu-shares` maps larger weights to higher scheduler priority. `--memory-max` observes resident memory and kills the Spark process when a sample exceeds the requested budget. Both modes appear as warnings in `jerboa inspect`; they do not provide the same resource-isolation guarantees as Linux cgroup v2. The guest's own RAM remains configured by `--memory`.

For exact cgroup semantics or x86_64 images, run a Linux daemon and connect the native macOS CLI/Desktop to it. An SSH tunnel can expose the authenticated daemon's loopback endpoint without publishing the RPC service:

```sh
ssh -N -L 17890:127.0.0.1:7890 linux-host
# In another terminal, with JERBOA_AUTH_TOKEN set to that daemon's token:
jerboa --host tcp://127.0.0.1:17890 ps
```

The Linux daemon must already listen on `127.0.0.1:7890`. Set Desktop's endpoint override to the tunneled endpoint and configure its matching token. This alternative requires a Linux machine. No remote Linux environment was provisioned in this migration.

### Packages

Ops runtime availability depends on the upstream catalog. The tested ARM64 packages were Node 20.5.0 and Python 3.10.6. Other versions depend on catalog availability. For a required runtime/version without an ARM package, provide a Linux ARM64 package using the existing package/import workflow (for example, extract it from an ARM64 Docker image). Native Node addons and source-only Python extensions need a Linux target build environment; host macOS binaries cannot be embedded unchanged.

Example HTTP service with persistence:

```toml
[build]
lang = "go"
dirs = ["/data"]
```

```sh
jerboa build ./service --platform linux/arm64 --name service
jerboa volume create service-data --size 64M
jerboa run service:latest -p 127.0.0.1:8080:8080 \
  -e MODE=production -v service-data:/data
```

Guest root-disk writes remain ephemeral; mounted volume writes persist. Before a stable release, validate the supported hardware/macOS matrix, sleep/wake, higher vCPU counts, sustained workloads, upgrades, and signed distribution. Adopted VMs retain the shared Linux implementation’s limitations around historical console capture and restart policies after adoption.

References: [pvpanic](https://www.qemu.org/docs/master/specs/pvpanic.html), [gvproxy networking](https://github.com/containers/gvisor-tap-vsock), [Apple process accounting](https://github.com/apple-oss-distributions/xnu/blob/main/libsyscall/wrappers/libproc/libproc.h).
