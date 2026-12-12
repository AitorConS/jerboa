# Jerboa

**Smaller than a container. Sharper than a VM.**

Jerboa is a unikernel engine: it compiles an application — a Go/Node/Python/Rust
project, a static binary, or a database from the ops package ecosystem — into a
single-purpose, bootable VM image running the **Jerboa kernel**, a minimal,
single-process kernel written in Rust. Every VM runs on
[**Spark**](https://github.com/JerboaVM/Spark), Jerboa's own microVM monitor. No
OS, no container, no shared kernel — just your code and the metal underneath it.

Because there is no shell, no init system, no package manager, and no other
process that will ever run alongside your program, there is nothing inside the
image to exploit. What you get is the isolation of a VM with the speed and size
of a container: fast boot, a tiny attack surface, and a disk image measured in
megabytes instead of hundreds of megabytes.

> **Jerboa restarted at 0.1.0.** Versions up to 0.64.0 ran a C kernel on QEMU
> or Firecracker (and on Windows inside WSL2). There is no upgrade from them:
> remove the old installation, install 0.1.0 afresh and rebuild your images.
> Images and volumes of the C kernel are refused. See
> [Coming from 0.64.0 or earlier](docs/getting-started.md#coming-from-0640-or-earlier).

- Website: [jerboa.dev](https://jerboa.dev)
- Documentation: [docs.jerboa.dev](https://docs.jerboa.dev)
- License: [Apache 2.0](LICENSE)

---

## What It Is

Jerboa is split into two parts:

- **`jerboa`** — the CLI you run locally.
- **`jerboad`** — the daemon that owns builds, images, VM lifecycle, networks,
  volumes, snapshots and compose state.

Each release ships, beside them, the runtime it was tested with: Spark
(pinned by [`spark.lock`](spark.lock), 0.2.1), and the Rust kernel and
`burrow`, the tool that writes its file systems (pinned by
[`rust-kernel.lock`](rust-kernel.lock), 0.2.0). `jerboa version` lists the
ones the latest release ships.

| Platform | Hypervisor | How it is installed | Status |
|---|---|---|---|
| Linux x86_64 (Debian/Ubuntu) | KVM | `install.sh`: a systemd service running as an unprivileged user | stable |
| Linux ARM64 | KVM | daemon built from source (releases publish only the CLI for it) | not packaged |
| macOS 26+ on Apple Silicon | Hypervisor.framework | Jerboa Desktop (DMG) | preview |
| Windows 10 1809+/11/Server 2022+, x86_64 | Windows Hypervisor Platform | Jerboa Desktop (installer) | preview |

See [Windows](docs/windows.md), [macOS Apple Silicon](docs/macos.md) for the
native build and compatibility matrix, and
[Linux ARM64 packages](docs/packages-arm64.md) for local sysroot packaging,
Docker imports, package provenance and Spark acceptance.

## Current Capabilities

- **Build** Rust-kernel images (written with `burrow mkfs`) from:
  - static ELF binaries
  - Go, Node.js, Python, Rust, and `raw` (package-driven) projects
- **Run** VMs on:
  - [Spark](https://github.com/JerboaVM/Spark), Jerboa's own microVM monitor
    (it speaks the Firecracker API) and the only hypervisor on every platform:
    KVM on Linux, Hypervisor.framework on Apple Silicon with macOS 26, and the
    Windows Hypervisor Platform on Windows
- **Distribute** images through a registry (`registry.jerboa.dev` by default):
  - `push` uploads an image's recipe and only the 1 MiB chunks of its disk the registry lacks; `pull` writes them in place and checks the disk against its digest
  - Sigstore signatures from trusted publishers, verified before anything is downloaded
  - `jerboa run` pulls an image it does not have yet (see [Image registry](docs/registry.md))
- **Manage**:
  - images and volumes (Burrow file systems, formatted on first mount or seeded from a package)
  - userspace networks: a switch in the daemon and Spark's user-mode networking, with no bridges, TAP devices or firewall rules
  - internal DNS for service discovery
  - snapshots of running VMs, volumes included ([snapshots](docs/snapshots.md))
  - compose stacks
- **Observe**:
  - live VM serial logs and stats
  - Prometheus metrics and OTLP traces from the daemon
  - a read-only dashboard
- **Maintain**:
  - `jerboa doctor` checks the machine, the daemon and its stored data
  - `jerboa system df` and `jerboa system prune` show and reclaim disk space

### Runtime constraints worth knowing up front

- Stable releases target Linux; macOS on Apple Silicon and Windows are previews.
- On Linux, `jerboad` runs unprivileged: it needs no root and no `CAP_NET_ADMIN`, only read and write access to `/dev/kvm` (membership of the `kvm` group). The installer's service keeps `CAP_NET_BIND_SERVICE`, so ports below 1024 can be published.
- By default guests reach public addresses only, not the host or private networks; `jerboad --spark-security` replaces that policy.
- On Linux, published ports reach a VM through a managed network. `jerboa run -p 8080:80 app` without `--network` puts the VM on the `default` network, which the daemon creates the first time it is needed; VMs that publish no ports get no network. On macOS and Windows every VM has a user-mode network of its own, so `-p` works without `--network`.
- Published TCP and UDP ports are served in user space, by the daemon or Spark, on every platform.
- Images run the Rust kernel, the only kernel Jerboa builds and boots. There is no x86 emulation (and no Intel Mac support): an image runs on a host of its own architecture.
- Snapshots need a VM on a named network; they are refused on ARM64 hosts whose VMs get a GICv2 (Raspberry Pi 4 and 5).
- VMs give back the memory they free to the host (virtio-balloon free page reporting, where Spark announces it); `jerboad --memory-reclaim=false` turns it off.
- `--cpu-shares` and `--memory-max` use a cgroup on Linux (the service delegates `cpu` and `memory`); macOS approximates them with CPU priority and an RSS watchdog, which are not cgroup isolation guarantees; Windows has no host CPU or memory limits.

See [Architecture](docs/architecture.md) for the full component breakdown.

## Why a unikernel

Jerboa images boot the Jerboa kernel, a small kernel written in Rust and
purpose-built to run exactly one application. There is no shell to interpret scripts, no init
system, and no `fork`/`exec` — the kernel boots straight into your program and
nothing else ever runs beside it. This is what makes a unikernel fundamentally
different from a container: a container shares the host kernel and userland; a
Jerboa image packages your app into one disk that the kernel boots as its own
VM.

The practical implication is the **one-process model**: setup tooling that
spawns child processes (an `initdb`, a Docker-style entrypoint script) cannot
run inside the guest. Jerboa handles this by doing that work *at build time*
instead — for example, the `eyberg/postgresql` package ships a pre-initialized
data directory baked directly into the image. Read
[Build Concepts](docs/build-concepts.md) for the full explanation, including
volume seeding for stateful services.

The kernel lives in its own repository; [`rust-kernel.lock`](rust-kernel.lock)
pins the release of it, and of `burrow`, that this version of Jerboa runs.

## Quick Start

```bash
# Scaffold a project (detects the language, writes a documented unikernel.toml)
jerboa init

# Build an image
jerboa build examples/hello --name hello --lang go

# Run it
jerboa run hello:latest
jerboa ps
jerboa logs <vm-id>

# Or run an image from a registry: the first run pulls it and checks its signature
jerboa run <namespace>/<repository>
```

For networking, volumes, DNS, and compose stacks, see
[Getting Started](docs/getting-started.md).

## Installing

Releases are published on the signed stable channel at
`https://releases.jerboa.dev` (see [SECURITY.md](SECURITY.md#verifying-a-download)
for checking a download by hand).

### macOS Apple Silicon

Spark requires macOS 26+ on Apple Silicon; Intel Macs are not supported.
Releases publish a self-contained Jerboa Desktop DMG (the `desktop`
component's `darwin-arm64` asset,
`https://releases.jerboa.dev/desktop/vVERSION/jerboa-desktop-VERSION-macos-arm64.dmg`).
Its app bundles the CLI, the daemon, Spark, the Rust kernel and `burrow`,
starts the user daemon through launchd, offers to add `jerboa` to
`/usr/local/bin` and updates itself from inside the app. It is not
Developer ID signed or notarized yet, so allow its first launch in System
Settings → Privacy & Security. The macOS path of `install.sh` needs a signed
installer package, which releases do not publish yet. See
[Using Jerboa on macOS](docs/macos-guide.md),
[Spark installation and source builds](docs/macos-spark.md) and
[release infrastructure requirements](docs/macos-distribution.md).

### Linux

One-shot installer for Debian or Ubuntu with systemd, on x86_64 with
`/dev/kvm`. It installs `jerboa` and `jerboad` from the release's signed
manifest, Spark, the Rust kernel and burrow in `/usr/local/libexec/jerboa`
(each pinned by its SHA-256), and a systemd service that runs the daemon as
the unprivileged `jerboa` user:

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo bash
jerboa status
```

`jerboa doctor` checks the result. Run the installer again to update. To
remove everything, including images and volumes, run it with `--uninstall`
(`--keep-data` keeps them). Other distributions and Linux ARM64 run a
daemon built from source: see
[Getting Started](docs/getting-started.md#running-the-daemon-by-hand).

### Windows

On Windows, `jerboa.exe` and `jerboad.exe` run natively (no WSL) and VMs run
on Spark over the Windows Hypervisor Platform. Releases publish the Jerboa
Desktop installer (`https://releases.jerboa.dev/desktop/jerboa-desktop-setup-VERSION.exe`):
it carries the CLI, the daemon, Spark, burrow and the x86_64 Rust kernel,
puts them on the `PATH`, and turns on the Windows Hypervisor Platform
(asking to restart Windows when that needs it). The installer is not
Authenticode-signed yet, so SmartScreen may warn; check it against the signed
manifest as [SECURITY.md](SECURITY.md#verifying-a-download) shows. After
that, nothing runs as administrator:

```powershell
jerboa doctor
jerboa daemon start
```

The first command that needs the daemon also starts it. See
[Windows](docs/windows.md) for the requirements, the unsigned zip
distribution without Desktop, and the differences from Linux.

## Building From Source

Requires **Go 1.27+** (`go.mod` pins the toolchain).

```bash
git clone https://github.com/JerboaVM/jerboa.git
cd jerboa
make build
```

Artifacts are written to `dist/`. Useful targets:

| Target | Description |
|---|---|
| `make build` | Build both `jerboa` (CLI) and `jerboad` (daemon) |
| `make build-cli` | Build only the CLI |
| `make build-daemon` | Build only the daemon |
| `make -j2 build` | Build both binaries in parallel |
| `make test` | Run the unit test suite with race detection and coverage |
| `make tidy-check` | Check that `go.mod` and `go.sum` are tidy |
| `make e2e` | Run end-to-end tests (`tests/e2e/`); needs Spark, the Rust kernel and a hypervisor (`/dev/kvm` on Linux) |
| `make smoke` | Build the CLI and run the smoke test binary against it |
| `make lint` | Run `golangci-lint` |
| `make coverage` | Generate an HTML coverage report |

Source builds use `-trimpath` and stripped linker flags. A daemon built from
source needs Spark, the Rust kernel and `burrow` at the versions the lock
files pin: `scripts/spark.sh DIR` and `scripts/rust-kernel.sh DIR` fetch them
for this host and refuse any other bytes.

## Repository Layout

```
cmd/jerboa/         CLI commands
cmd/jerboad/        daemon entrypoint
cmd/jerboa-agent/   loopback HTTP/SSE facade over the daemon's API
cmd/jerboa-sign/    minisign signatures for release documents (CI)
cmd/jerboa-verify/  release manifest verification
cmd/jerboa-manifest/ release channel manifest generation
cmd/jerboa-smoke/, cmd/jerboa-bench/   test and measurement tools
internal/vm/        VM lifecycle: Spark, stats, persistence, cgroups
internal/hypervisor/ host checks for Spark (KVM, Hypervisor.framework, WHP)
internal/image/     image store and build pipeline
internal/network/   userspace switch, IPAM, port forwarder
internal/compose/   compose parser, project store and orchestrator
internal/registry/, internal/ociregistry/, internal/ociblob/   image registry client
internal/snapshot/, internal/volume/   snapshots and volumes
internal/durable/   crash-safe state files
internal/release/, internal/signing/   signed releases and updates
scripts/            installers (install.sh, windows/), Spark and kernel fetchers, package
                    build scripts and release tooling (scripts/release/)
spark.lock, rust-kernel.lock   the pinned Spark, Rust kernel and burrow
examples/           sample projects (Go, Node, Python, Ruby, databases, ...)
docs/               documentation source consumed by Jerboa_Public_Docs
tests/integration/, tests/e2e/                   higher-level test suites
```

## Documentation

Full documentation is published at [docs.jerboa.dev](https://docs.jerboa.dev),
maintained and deployed from [Jerboa_Public_Docs](https://github.com/JerboaVM/Jerboa_Public_Docs).
Its sync workflow still consumes [`docs/`](docs/) from this repository; the engine
no longer builds or deploys the old Jekyll site. Local source references:

- [Getting Started](docs/getting-started.md)
- [Build Concepts](docs/build-concepts.md)
- [CLI Reference](docs/cli-reference.md)
- [Compose](docs/compose.md)
- [Architecture](docs/architecture.md)
- [Image registry](docs/registry.md)
- [Snapshots](docs/snapshots.md)
- [Windows](docs/windows.md)
- [Using Jerboa on macOS](docs/macos-guide.md)
- [Observability](docs/observability.md)
- [Troubleshooting](docs/troubleshooting.md)
- [Changelog](CHANGELOG.md)

## CI and releases

CI validates changes without publishing. The candidate workflow builds every platform
from pinned revisions; a separate reviewed promotion publishes the verified artifacts
and synchronizes website downloads. See [release operations](docs/release-process.md).

## Versioning

- CLI/daemon version: [`VERSION.md`](VERSION.md) (source version; wire protocol 3)
- Spark version: [`spark.lock`](spark.lock)
- Rust kernel and `burrow` version: [`rust-kernel.lock`](rust-kernel.lock)
- What changed in each version: [`CHANGELOG.md`](CHANGELOG.md)

Check installed versions against the latest release:

```bash
jerboa version          # installed CLI and daemon vs the latest release of every component
```

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, test suites, and
contribution scope. In short:

```bash
make build
make test
make lint
```

## Security

See [SECURITY.md](SECURITY.md) for the security policy and how to report
issues. Jerboa is currently best treated as a public beta / experimental
systems project.

## License

Licensed under the [Apache License, Version 2.0](LICENSE). See
[NOTICE](NOTICE) for third-party attribution.
