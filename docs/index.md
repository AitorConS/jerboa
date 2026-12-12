---
layout: home
title: Home
nav_order: 1
---

# Jerboa
{: .fs-9 }

Unikernel engine for building, running, and orchestrating VM-based application images.
{: .fs-6 .fw-300 }

[Get Started]({% link getting-started.md %}){: .btn .btn-primary .fs-5 .mb-4 .mb-md-0 .mr-2 }
[View on GitHub](https://github.com/JerboaVM/jerboa){: .btn .fs-5 .mb-4 .mb-md-0 }

---

## What It Is

Jerboa is split into two parts:

- `jerboa`: the CLI
- `jerboad`: the daemon that owns builds, images, VM lifecycle, networks, volumes, snapshots and compose state

Every VM runs Jerboa's Rust kernel on Spark, Jerboa's own microVM monitor. A release ships the Spark, kernel and `burrow` it was tested with, pinned by `spark.lock` and `rust-kernel.lock`.

Stable daemon releases target Linux x86_64, installed with `install.sh` as a systemd service of an unprivileged user. Jerboa Desktop installs the engine on [macOS Apple Silicon]({% link macos.md %}) (macOS 26+) and on [Windows]({% link windows.md %}), where the CLI and the daemon run natively (no WSL) with VMs on the Windows Hypervisor Platform; both are previews.

Jerboa restarted at 0.1.0: there is no upgrade from 0.64.0 or earlier, which ran a C kernel on QEMU or Firecracker. See [Getting Started]({% link getting-started.md %}#coming-from-0640-or-earlier).

## Current Capabilities

- Build Rust-kernel images from:
  - static ELF binaries
  - Go, Node.js, Python, Rust, and `raw` projects
- Run VMs on:
  - Spark, Jerboa's own microVM monitor (it speaks the Firecracker API): KVM on Linux,
    Hypervisor.framework on macOS, the Windows Hypervisor Platform on Windows
- Distribute images through a registry: `push` and `pull` move a recipe and only the 1 MiB chunks the other side lacks, with Sigstore signatures checked before anything is downloaded ([Image registry]({% link registry.md %}))
- Manage:
  - images
  - volumes (Burrow file systems)
  - userspace networks (a switch in the daemon plus Spark's user-mode networking)
  - internal DNS
  - snapshots of running VMs, volumes included ([Snapshots]({% link snapshots.md %}))
  - compose stacks
- Observe:
  - VM logs
  - live stats
  - Prometheus metrics
  - OTLP traces
  - a read-only dashboard

## Important Runtime Constraints

- Native VM execution supports Linux, and macOS Apple Silicon and Windows as previews. There is no x86 emulation: an image runs on a host of its own architecture.
- On Linux the daemon runs unprivileged; it only needs access to `/dev/kvm`.
- On Linux, published ports reach a VM through a managed network; without `--network`, a VM that publishes ports joins the `default` network. On macOS and Windows every VM has a user-mode network of its own.
- Published TCP and UDP ports are served in user space, by the daemon or Spark, on every platform; guests reach public addresses only, unless `jerboad --spark-security` says otherwise.
- Images run the Rust kernel, the only kernel Jerboa builds and boots.
- Snapshots need a VM on a named network and are refused on ARM64 hosts whose VMs get a GICv2 (Raspberry Pi 4 and 5).

## Repo Shape

- `cmd/jerboa/` - CLI commands
- `cmd/jerboad/` - daemon entrypoint
- `cmd/jerboa-agent/` and `internal/agent/` - loopback HTTP/SSE facade over the daemon's API
- `internal/vm/` - VM lifecycle, Spark, stats, persistence
- `internal/image/` - image store and build pipeline
- `internal/network/` - userspace switch, IPAM, port forwarder
- `internal/compose/` - compose parser, project store and orchestrator
- `spark.lock`, `rust-kernel.lock` - the pinned Spark, Rust kernel and `burrow`
- `tests/integration/` and `tests/e2e/` - higher-level verification

## Versions In This Repo

- CLI version source: `VERSION.md`
- Spark version source: `spark.lock`
- Kernel version source: `rust-kernel.lock`

Current released versions (regenerated from those files on every docs deploy):

- CLI version: `v{{ site.data.versions.cli }}`
- Kernel version: `v{{ site.data.versions.kernel }}`

## Next

- [Getting Started]({% link getting-started.md %})
- [Build Concepts]({% link build-concepts.md %})
- [CLI Reference]({% link cli-reference.md %})
- [Compose]({% link compose.md %})
- [Architecture]({% link architecture.md %})
- [Image registry]({% link registry.md %})
- [Snapshots]({% link snapshots.md %})
- [Windows]({% link windows.md %})
- [Observability]({% link observability.md %})
- [Troubleshooting]({% link troubleshooting.md %})
