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

The transport is a Unix socket, or TCP with a token:

- on Linux the default endpoint is `unix:///var/run/jerboad.sock`; the
  installer's systemd service listens on `tcp://127.0.0.1:7890` instead, with
  a token in `/etc/jerboa/daemon.env` that it also writes to the invoking
  user's `~/.jerboa/config.toml`;
- on macOS the daemon is a launchd job of the user (`dev.jerboa.daemon`) and
  on Windows a detached process of the user, both started by
  `jerboa daemon start` (or Jerboa Desktop) and dialed on a Unix socket in
  `~/.jerboa` (`%USERPROFILE%\.jerboa` on Windows), with the token kept in
  `daemon.json` beside it.

Every connection starts with an `Auth.Hello` handshake that carries the wire
protocol version (3); client and daemon refuse to talk across a mismatch.

Beside the daemon sit the pieces of the runtime a release pins and ships:
Spark (`spark.lock`), the Rust kernel and `burrow` (`rust-kernel.lock`).
`jerboad` finds Spark with `--spark-bin` (default: `spark` on the `PATH`,
else beside `jerboad`), the kernel with `--jerboa-kernel` (default: `jkernel`
beside `jerboad`) and `burrow` with `--burrow` (default: beside `jerboad`,
else on the `PATH`).

## Main Components

### CLI

Path: `cmd/jerboa/`

Responsibilities:

- Cobra command surface
- config resolution
- local packaging/build context preparation
- JSON / table formatting
- the daemon lifecycle on macOS (launchd) and Windows (`jerboa daemon
  start|stop|restart|status|logs`, and starting it on demand on Windows)
- `jerboa daemon dial-stdio` (hidden), which relays standard input and output
  to the daemon's socket for clients that cannot open a Unix socket on
  Windows, such as Jerboa Desktop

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

Backend: Spark, Jerboa's own VMM, the only one on every platform. It speaks
the Firecracker API, so its manager is `FirecrackerManager`, and runs on KVM
(Linux), Hypervisor.framework (macOS) and the Windows Hypervisor Platform. Each
VM is a Spark process supervised through its API socket; the daemon reads what
Spark can do on this host from `spark --capabilities`. The daemon refuses to
start on a host where Spark cannot run, saying why. On Linux it needs only
read and write access to `/dev/kvm`: no root and no network capabilities.

Spark boots the Rust kernel, the only kernel Jerboa runs; an image of the C
kernel (manifest schema 1) is refused with a hint to rebuild it. On Windows
each VM boots a copy of the kernel in its own temporary directory, so the
installed file is never changed.

Capabilities:

- create/start/stop/remove
- persistence through file or SQLite stores (`jerboad --vm-store`)
- runtime stats
- health checking
- restart policies
- serial log buffering
- snapshots of a running VM on a named network, volumes included (refused on
  hosts whose VMs get a GICv2, such as a Raspberry Pi 4 or 5)
- memory reclaim: the kernel reports the blocks of 2 MiB and more it frees to
  Spark through a virtio-balloon, and Spark returns them to the host
  (`jerboad --memory-reclaim=false` turns it off)
- resource limits: on Linux, a VM started with `--cpu-shares` or
  `--memory-max` runs its Spark in a cgroup below the daemon's own, which the
  service delegates (`Delegate=cpu memory`); macOS approximates them with
  scheduler priority and an RSS watchdog; Windows has none
- crash recovery: a VM is recorded as starting before its Spark process is
  launched, and a restarted daemon adopts the Spark processes that outlived
  it, or ends those of a start or restore it did not finish

### Image Layer

Path: `internal/image/`

The daemon stores images by digest under `~/.jerboa/images/` and keeps name/tag references separately.

The build path:

1. client prepares build context
2. client streams it to daemon
3. daemon writes the image's file system with `burrow mkfs` (manifest
   `schemaVersion` 2, `"kernel": "jerboa"`) and warns of system calls the
   program makes that the kernel does not have
4. daemon stores the image and its recipe

The recipe carries the disk in chunks of 1 MiB (toolset `jerboa-disk/1`):
`jerboa push` uploads only the chunks with data that the registry lacks, and
`jerboa pull` writes them in place and checks the disk against its digest,
without running any tool. See [Image registry]({% link registry.md %}).

### Networking

Paths:

- `internal/network/`
- `internal/vm/portmap.go`

Current model:

- a userspace Ethernet switch per network inside the daemon, to which each
  VM connects through Spark's user-mode networking; the same on Linux, macOS
  and Windows, with no bridge, TAP device, firewall rule or route on the host
- daemon-side IPAM
- internal DNS records, answered by the switch
- port publishing in user space, for TCP and UDP: by the daemon for a VM on
  a Jerboa network, by Spark's own user-mode network for a VM on macOS or
  Windows that has none
- outbound traffic limited by Spark's security policy (public addresses only
  by default, `jerboad --spark-security` replaces it)
- guest DNS answered by the daemon at the network's resolver address and at
  its gateway; other names are forwarded upstream (`1.1.1.1:53`, or
  `JERBOA_DNS_UPSTREAM`)

Important constraints:

- on Linux, `-p` (or ports baked into the image) without `--network` puts the
  VM on the daemon's `default` network, created on first use; a VM that
  publishes no ports gets no network. On macOS and Windows every VM has a
  user-mode network of its own, so `--network none` is refused there
- a network created by an earlier version is listed and used as before; there
  are no network drivers (a compose file's `driver:` is accepted and ignored)
- the forwarder handles UDP per client address: each client gets its own flow
  to the guest, so replies go back to it

### Jerboa Desktop and the HTTP agent

Jerboa Desktop (macOS and Windows, its own repository) carries the CLI, the
daemon, Spark, the Rust kernel and `burrow`, and speaks the daemon's JSON-RPC
API directly: over the Unix socket on macOS, and through
`jerboa daemon dial-stdio` on Windows, where its Node runtime cannot open a
Unix socket. It starts and stops the daemon with `jerboa daemon
start|stop|restart`, as the CLI does.

Paths of the HTTP agent:

- `cmd/jerboa-agent/`
- `internal/agent/`

`jerboa-agent` is a loopback HTTP/SSE facade over the daemon's JSON-RPC API,
for clients that prefer HTTP. Every request requires a bearer token
(`JERBOA_AGENT_TOKEN`); REST endpoints cover VMs, images, networks, DNS
and daemon status (it reports whether a daemon answers; starting and stopping
one is left to `jerboa daemon`), and SSE endpoints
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

The daemon runs natively, on the model of macOS rather than Linux:

- `jerboad.exe` is a process of the user, started detached by the CLI (or
  Jerboa Desktop, through the CLI), on a Unix socket in
  `%USERPROFILE%\.jerboa`; the CLI keeps the rendezvous token in
  `daemon.json` as on macOS. No WSL is involved;
- the microVM backend is Spark on the Windows Hypervisor Platform, the same
  `FirecrackerManager` code path as on Linux and macOS: an API supervisor per
  VM, published ports and outbound traffic through Spark's user-mode network,
  volumes as disk files formatted by `burrow.exe`;
- Jerboa networks use the same user switch as macOS; Spark reaches its
  AF_UNIX socket through `spark netrelay`, since its confined VMM opens no
  sockets on Windows;
- the data directory and the socket get an owner-only ACL
  (`api.RestrictToOwner`), since file modes mean nothing there;
- what is macOS-only (launchd, `ps`/libproc, codesign) stays in
  `_darwin` files; process identity, stats and termination have `_windows`
  counterparts (command line through `NtQueryInformationProcess`, Toolhelp,
  `TerminateProcess` where Unix sends SIGTERM to a supervisor).

## Config Resolution

Path: `internal/config/`

Supported config schema:

```toml
[daemon]
endpoint = "unix:///var/run/jerboad.sock"   # or tcp://127.0.0.1:7890
token = "..."
jerboad_path = "/path/to/jerboad"           # macOS and Windows only
metrics_addr = "127.0.0.1:9090"
ui_addr = "127.0.0.1:8080"
trace_addr = "localhost:4317"
log_format = "text"
observability_token = "..."
```

The endpoint resolves as `--host`, then `JERBOA_HOST`, then
`[daemon] endpoint`, then the platform default; the token as
`JERBOA_AUTH_TOKEN`, then `[daemon] token` (or the rendezvous file on macOS
and Windows). The keys other than `endpoint` and `token` reach a daemon that
`jerboa daemon start` launches on macOS and Windows; a Linux daemon run by
systemd takes its own flags. `jerboa config` edits the `[daemon]` keys; see the
[CLI reference]({% link cli-reference.md %}#config-commands).

## Guest Injection Paths

Environment variables, mounts and static network configuration reach the guest
as firmware entries that Spark passes to the kernel:

- `opt/uni/env`
- `opt/uni/mounts`
- `opt/uni/network`

The daemon writes each to a file readable only by its own user (mode 0600)
and hands Spark the path, so the values given with `-e` (often secrets) never
appear on a command line, where any local user could read them with `ps`.

## Persistence

Client-owned local state, under the user's `~/.jerboa` on the machine the CLI
runs on (on Windows, the Windows side):

- config file (`config.toml`)
- daemon rendezvous file (`daemon.json`, macOS and Windows)
- registry credentials (`credentials.json`)
- package caches and the cached `jerboa` package index
- release freshness state (`release-state.json`), so an older signed manifest
  is never taken for an update
- image signers and policy (`signers.json`, `policy.json`)
- compose state of earlier versions (`compose/`, or beside the compose file),
  handed to the daemon; the file in `compose/` then stays as a copy of the
  daemon's project, kept up to date for the previous version to read after a
  downgrade
- the legacy volume store (`volumes/`) of versions that created volumes on the
  client. Nothing uses it any more except `jerboa volume migrate`, which copies
  a volume from it into the daemon's store

Daemon-owned state, under the `~/.jerboa` of the user running `jerboad` (on
Windows, `%USERPROFILE%\.jerboa`; with the Linux installer,
`/var/lib/jerboa/.jerboa`):

- image store and the content-addressed blob store beside it
- VM registry and per-VM boot disks (`vm-disks/`, `--vm-disk-dir`)
- network store and address leases
- volume store (`volumes/`, beside the image store)
- compose project store (`compose-projects/`, one file per project)
- snapshot store (`snapshots/`, `--snapshot-dir`, bounded by
  `--snapshot-max-count` and `--snapshot-max-bytes`)

Per-VM runtime files (API sockets, firmware entries) live in a private
`jerboa-run-<uid>` directory under the system temp directory, which the daemon
makes again if a temp cleaner removes it.

VM persistence backends:

- file
- SQLite

Volumes are raw disk images that the daemon creates (sparse) in its own
store on `Volume.Create` and labels. They are referenced by name: `VM.Run`
resolves a volume name to its disk in the store, and never accepts a disk path
from the client. Their file system is Burrow, the Rust kernel's; a volume
of the C kernel's file system (TFS) is refused when a VM mounts it. They are
formatted lazily on first attach, or pre-populated up
front with `jerboa volume seed`: the client streams a package subtree to the
daemon, which runs `burrow mkfs` to write the files into the volume's
filesystem. This lets a volume carry initialized
data (e.g. a database cluster that cannot be initialized inside the
single-process unikernel) before it is ever mounted. A snapshot holds a copy
of each volume of its VM, and a restore opens the volumes in place; see
[Snapshots]({% link snapshots.md %}).

## Tests And CI

The repo currently contains:

- unit tests across `cmd/` and `internal/`
- integration tests in `tests/integration/`
- e2e tests in `tests/e2e/`, run with Spark, the Rust kernel and `burrow`
  the lock files pin (`make e2e`)

The `Validate` workflow runs the unit tests, lint, the vulnerability scan
and cross-builds for macOS and Windows on hosted runners (the Windows daemon's
unit tests on a hosted Windows runner), boots a Rust-kernel image on Spark
with KVM on a hosted Ubuntu runner, and runs the e2e suite on a self-hosted
Linux KVM runner; `Windows E2E` runs on a self-hosted Windows runner with the
Windows Hypervisor Platform. The release candidate (`release.yml`) builds every
platform from pinned revisions and a reviewed promotion (`promote.yml`)
publishes it; see [release operations]({% link release-process.md %}).
CI also builds release binaries and a nightly `jerboa-bench` run comparing an unprivileged Spark daemon running the Rust kernel with Docker on the same host (see [Benchmarks]({% link benchmarks.md %})).
