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
[View on GitHub](https://github.com/AitorConS/jerboa){: .btn .fs-5 .mb-4 .mb-md-0 }

---

## What It Is

Jerboa is split into two parts:

- `jerboa`: the CLI
- `jerboad`: the daemon that owns builds, images, VM lifecycle, networks, and compose state

Stable daemon releases target Linux. The [native macOS ARM64 preview]({% link macos.md %}) is available from source. On Windows, the CLI runs on the host and boots the daemon inside a dedicated WSL2 distro managed by `jerboa daemon`.

## Current Capabilities

- Build unikernel images from:
  - static ELF binaries
  - Go, Node.js, Python, Rust, and `raw` projects
- Run VMs on:
  - Spark, Jerboa's own Firecracker-compatible VMM: KVM on Linux,
    Hypervisor.framework on macOS, the Windows Hypervisor Platform on Windows
- Manage:
  - images
  - volumes
  - userspace networks (a switch in the daemon plus Spark's user-mode networking)
  - internal DNS
  - compose stacks
- Observe:
  - VM logs
  - live stats
  - Prometheus metrics
  - OTLP traces
  - a read-only dashboard

## Important Runtime Constraints

- Native VM execution supports Linux and macOS Apple Silicon (preview).
- On Linux the daemon runs unprivileged; it only needs access to `/dev/kvm`.
- Published ports reach a VM through a managed network; without `--network`, Linux puts a VM that publishes ports on the `default` network.
- The daemon publishes TCP and UDP ports with a userspace forwarder on every platform.
- Linux and Windows boot only the Rust kernel; the C kernel boots on macOS only.

## Repo Shape

- `cmd/jerboa/` - CLI commands
- `cmd/jerboad/` - daemon entrypoint
- `cmd/jerboa-agent/` and `internal/agent/` - local HTTP/SSE sidecar for the desktop app
- `internal/vm/` - VM lifecycle, Spark, stats, persistence
- `internal/image/` - image store and build pipeline
- `internal/network/` - userspace switch, IPAM, port forwarder
- `internal/compose/` - compose parser and ordering
- `internal/wsldistro/` and `internal/wslboot/` - Windows/WSL integration
- `tests/integration/` and `tests/e2e/` - higher-level verification
- `kernel/` - Nanos-derived kernel tree and tooling

## Versions In This Repo

- CLI version source: `VERSION.md`
- Kernel version source: `kernel/VERSION`

Current released versions (regenerated from those files on every docs deploy):

- CLI version: `v{{ site.data.versions.cli }}`
- Kernel version: `v{{ site.data.versions.kernel }}`

## Next

- [Getting Started]({% link getting-started.md %})
- [Build Concepts]({% link build-concepts.md %})
- [CLI Reference]({% link cli-reference.md %})
- [Compose]({% link compose.md %})
- [Architecture]({% link architecture.md %})
- [Observability]({% link observability.md %})
- [Troubleshooting]({% link troubleshooting.md %})
