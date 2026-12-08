---
layout: default
title: Architecture
description: "How jerboa is built: the jerboa CLI, the jerboad daemon that owns state and runs VMs, and the JSON-RPC protocol between them."
nav_order: 6
---

# Architecture
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## High-Level Shape

Jerboa is a client/daemon system:

- `jerboa` parses command-line input
- `jerboad` owns the real state and runtime actions
- JSON-RPC connects the two

On Linux, the default transport is a Unix socket.
On Windows, the client boots and dials a daemon running inside a dedicated WSL2 distro.

## Main Components

### CLI

Path: `cmd/jerboa/`

Responsibilities:

- Cobra command surface
- config resolution
- local packaging/build context preparation
- JSON / table formatting
- Windows daemon bootstrap path

### Daemon

Path: `cmd/jerboad/`

Responsibilities:

- expose the RPC API
- manage image builds
- manage image storage
- manage VM lifecycle
- manage networks, volumes, snapshots and compose projects
- expose observability endpoints

### VM Layer

Path: `internal/vm/`

Backends:

- QEMU
- Firecracker (Linux)
- Spark (macOS): Jerboa's Hypervisor.framework fork of Firecracker. It shares
  the Firecracker backend code; users see it as `spark`

QEMU enables KVM automatically when `/dev/kvm` is accessible, and otherwise
falls back to TCG emulation with a warning. Firecracker requires KVM.

Capabilities:

- create/start/stop/remove
- persistence through file or SQLite stores
- runtime stats
- health checking
- restart policies
- serial log buffering

### Image Layer

Path: `internal/image/`

The daemon stores images by digest under `~/.jerboa/images/` and keeps name/tag references separately.

The build path:

1. client prepares build context
2. client streams it to daemon
3. daemon resolves `mkfs`
4. daemon writes the image into its own store

Each newly built image includes a 4 MiB embedded boot filesystem partition for
the kernel, reducing new image size versus the older 12 MiB layout. Existing
images keep the layout they were built with.

### Networking

Paths:

- `internal/network/`
- `internal/vm/portmap.go`

Current model:

- managed bridge networks
- one TAP per VM
- host-side IPAM
- internal DNS records
- port publishing through kernel NAT (nftables) where available, with a userspace proxy for other hosts by default (`jerboad --port-publish`)

Important constraints:

- no SLIRP fallback
- `-p` (or ports baked into the image) without `--network` puts the VM on the
  daemon's `default` network, created on first use; a VM that publishes no
  ports gets no network
- the userspace proxy forwards UDP per client address: each client gets its own socket to the guest, so replies go back to it; flows end after 90 seconds without a datagram, and at most 1024 are open per VM

### Desktop Agent

Paths:

- `cmd/jerboa-agent/`
- `internal/agent/`

A loopback HTTP/SSE facade over the daemon's JSON-RPC API, used as the backend
sidecar by the Jerboa Desktop app. Every request requires a bearer token
(`JERBOA_AGENT_TOKEN`); REST endpoints cover VMs, images, networks, DNS
and daemon lifecycle (start/stop/ensure via WSL on Windows), and SSE endpoints
stream the serial console and a VM/daemon event feed. It holds no state of its
own — it dials the same daemon endpoint and rendezvous file as the CLI.

### Compose

Path: `internal/compose/`

The compose package parses and orders stack definitions, and holds the
daemon's compose project store and orchestrator. The daemon runs compose:
`Compose.Up` takes the compose file's content, its directory and a project
identifier from the client, creates the project's volumes and networks and runs
its services through the same handlers as `Volume.*`, `Network.*` and `VM.*`,
and records each step in the project store. `Compose.Down`, `Compose.Get` and
`Compose.List` take projects down and describe them, and `Compose.Import` takes
over the state an earlier CLI kept on the client (with `replace`, over a
different state the daemon keeps: the client's copy was changed by the
previous release after a downgrade). Each VM the daemon starts for
a project keeps the project and service in its config (`vm.Config.Compose`),
which `VM.Start` copies to the VM it replaces a stopped one with, recording
the new ID in the project before booting it; `Compose.Down` takes down the
recorded VMs and every VM owned by the project. The CLI is a thin client: it
parses the file only to refuse a wrong one early, and prints what the daemon
reports.

### Windows Support

Paths:

- `cmd/jerboa/daemon_windows.go`, `cmd/jerboa/daemon.go`
- `internal/hypervisor/host_windows.go`
- `internal/vm/*_spark.go`, `internal/vm/*_windows.go`
- `internal/network/*_switch.go`
- `internal/wslboot/`, `internal/wsldistro/` (the WSL2 backend)

By default the daemon runs natively, on the model of macOS rather than Linux:

- `jerboad.exe` is a process of the user, started detached by the CLI, on a
  Unix socket in `%USERPROFILE%\.jerboa`; the CLI keeps the rendezvous token
  in `daemon.json` as on macOS;
- the microVM backend is Spark on the Windows Hypervisor Platform, the same
  `FirecrackerManager` code path as Spark on macOS (`sparkHost`): an API
  supervisor per VM, published ports and outbound traffic through Spark's
  user-mode network, volumes as disk files, no TAP, bridge or nftables;
- only the Rust kernel boots there (`cKernelBoots` is false), so C kernel
  images are refused with a rebuild hint and builds default to it;
- Jerboa networks use the same user switch as macOS; Spark reaches its
  AF_UNIX socket through `spark netrelay`, since its confined VMM opens no
  sockets on Windows;
- the data directory and the socket get an owner-only ACL
  (`api.RestrictToOwner`), since file modes mean nothing there;
- what is macOS-only (QEMU on HVF, launchd, `ps`/libproc, codesign) stays in
  `_darwin` files; process identity, stats and termination have `_windows`
  counterparts (command line through `NtQueryInformationProcess`, Toolhelp,
  `TerminateProcess` where Unix sends SIGTERM to a supervisor).

With `daemon.backend = wsl` the CLI provisions a dedicated WSL2 distro instead,
runs the Linux daemon there, and dials it over loopback TCP.

## Config Resolution

Path: `internal/config/`

Supported config schema:

```toml
hypervisor = "qemu"

[daemon]
endpoint = "unix:///var/run/jerboad.sock"
distro = "jerboa"
jerboad_path = "/usr/local/bin/jerboad"
token = "..."
```

The `jerboa config` subcommand currently edits only `hypervisor`, but the code reads the full schema.

## Guest Injection Paths

Environment variables and static network configuration are injected through fw_cfg using:

- `opt/uni/env`
- `opt/uni/network`

With QEMU, `opt/uni/env` is read from a file readable only by the daemon's
user (mode 0600) in its private runtime directory, so the values given with
`-e` (often secrets) never appear on QEMU's command line, where any local user
could read them with `ps`. The file is deleted when the VM exits. The
Firecracker and Spark backends already kept them in their 0600 VM configuration files.

Recent code and docs use the `opt/uni/*` keys; older `opt/jerboa/*` names are stale.

## Persistence

Client-owned local state, under the user's `~/.jerboa` on the machine the CLI
runs on (on Windows, the Windows side):

- config file (`config.toml`)
- WSL daemon rendezvous file (`daemon.json`)
- registry credentials (`credentials.json`)
- package caches and the cached `jerboa` package index
- compose state of earlier versions (`compose/`, or beside the compose file),
  handed to the daemon; the file in `compose/` then stays as a copy of the
  daemon's project, kept up to date for the previous version to read after a
  downgrade
- the legacy volume store (`volumes/`) of versions that created volumes on the
  client. Nothing uses it any more except `jerboa volume migrate`, which copies
  a volume from it into the daemon's store

Daemon-owned state, under the `~/.jerboa` of the user running `jerboad` (on
Windows, inside the WSL distro):

- image store and the content-addressed blob store beside it
- VM registry
- network store and address leases
- volume store (`volumes/`, beside the image store)
- compose project store (`compose-projects/`, one file per project)
- snapshot store (macOS with Spark)

VM persistence backends:

- file
- SQLite

Volumes are raw TFS disk images that the daemon creates (sparse) in its own
store on `Volume.Create` and labels. They are referenced by name: `VM.Run`
resolves a volume name to its disk in the store, and never accepts a disk path
from the client. They are formatted lazily on first attach, or pre-populated up
front with `jerboa volume seed`: the client streams a package subtree to the
daemon, which builds a children-only Nanos manifest and runs `mkfs` to write
the files into the volume's filesystem. This lets a volume carry initialized
data (e.g. a database cluster that cannot be initialized inside the
single-process unikernel) before it is ever mounted.

## Tests And CI

The repo currently contains:

- unit tests across `cmd/` and `internal/`
- integration tests in `tests/integration/`
- e2e tests in `tests/e2e/`
- kernel tests under `kernel/test/`

CI also builds release binaries, a WSL distro rootfs artifact, and a nightly `jerboa-bench` run comparing QEMU, Firecracker (standard and compact layouts) and, when available, Docker on the same binary (see [Benchmarks]({% link benchmarks.md %})).
