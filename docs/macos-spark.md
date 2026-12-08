---
layout: default
title: Spark on macOS
description: "Run jerboa on Spark, the native Hypervisor.framework microVM backend for macOS (a Firecracker fork)."
parent: macOS Apple Silicon
nav_order: 10
---

# Spark on macOS

Spark is Jerboa's microVM backend for macOS: a fork of Firecracker that runs on
Apple's Hypervisor.framework instead of KVM. It is built from the sibling
`../Spark` checkout. Spark requires macOS 26 and Apple Silicon; this
integration was exercised on the local M5 host. The default engine, `auto`, is Spark wherever the `spark` executable is found beside the daemon, on `PATH` or at `JERBOA_SPARK_BIN`, and QEMU otherwise.

Earlier releases called this backend `firecracker` on macOS. That value, the
`--fc-*` daemon flags and the `JERBOA_FIRECRACKER_*` variables are still
accepted.

## Install a published native release

On macOS 26+ in a native Apple Silicon terminal:

```sh
curl -fsSL https://jerboa.dev/install.sh | bash
# Or select a released version:
curl -fsSL https://jerboa.dev/install.sh | bash -s -- --version VERSION
jerboa status
```

Run without `sudo`; the script requests elevation only to install the package
and CLI wrappers. Homebrew supplies `jq` and `minisign` if they are missing.
The installer detects macOS/ARM64, verifies the signed release manifest and
package SHA-256, checks the Developer ID signature and Gatekeeper assessment,
then installs the complete package at `/usr/local/libexec/jerboa`. Wrappers in
`/usr/local/bin` preserve relative library and tool lookup. It selects
Spark in the user's config and starts the user's launchd daemon.
Stop running VMs before upgrading; the installer stops the managed daemon.

This route requires a published release whose signed manifest contains the
`macos` component. Releases without it are rejected before installation. CI
does not publish that package yet because releases are not Developer ID signed;
it publishes the unsigned, self-contained Jerboa Desktop DMG instead. Until a
signed package is published, use the DMG or the source build below. See the
[distribution pipeline]({% link macos-distribution.md %}).

## Build and run

Build Jerboa and the ARM64 kernel with `./scripts/build-macos.sh`. If the native
tools already exist, rebuilding only the CLI and daemon is sufficient:

```sh
go build -o dist/macos-arm64/ ./cmd/jerboa ./cmd/jerboad
export JERBOA_SPARK_BIN="$PWD/../Spark/build/macos-arm64/spark"
./dist/macos-arm64/jerboa config set hypervisor spark
./dist/macos-arm64/jerboa daemon start
./dist/macos-arm64/jerboa build examples/hello --platform linux/arm64 --name hello
./dist/macos-arm64/jerboa run hello:latest --attach
```

Stop existing VMs and the managed daemon before changing backends. To select
Spark for a single managed launch, use `daemon start --hypervisor spark`.
The launcher resolves `JERBOA_SPARK_BIN`, then a `spark` executable
beside `jerboad`, then PATH or `/opt/homebrew/bin`. It records the absolute path
in the launchd service. Keep Spark and its native dependencies in place.

Foreground operation permits explicit kernel and policy selection:

```sh
./dist/macos-arm64/jerboad \
  --hypervisor spark \
  --spark-bin "$PWD/../Spark/build/macos-arm64/spark" \
  --tools-dir "$PWD/dist/macos-arm64/tools"
```

On macOS the default kernel is `tools/kernel.img`, an ARM64 ELF. `--spark-kernel`
overrides it. Jerboa does not download the Linux/x86 kernel used on Linux for this
backend. The executable retains Spark's own code-signing and entitlement
requirements; Jerboa does not rebuild or re-sign it.

## The Rust kernel (preview)

Jerboa's new kernel, written in Rust, boots on Spark. An image is built for it
with `--kernel jerboa`, and the daemon needs the kernel and the `burrow` tool:

```sh
./dist/macos-arm64/jerboad \
  --hypervisor spark \
  --spark-bin "$PWD/../Spark/build/macos-arm64/spark" \
  --tools-dir "$PWD/dist/macos-arm64/tools" \
  --jerboa-kernel /path/to/jkernel.boot \
  --burrow /path/to/burrow
./dist/macos-arm64/jerboa build examples/hello --platform linux/arm64 --kernel jerboa
./dist/macos-arm64/jerboa run hello:latest -p 127.0.0.1:8080:8080 -e KEY=VALUE
```

Give the daemon `jkernel.boot`, which the kernel's `cargo xtask build` writes
beside `jkernel`: the same kernel without its debug sections, 1.5 MB instead
of 25. The kernel this version of Jerboa is tested with is the release that
`kernel/rust-kernel.lock` pins; `scripts/rust-kernel.sh DIR` downloads it and
`burrow`, refuses any file whose SHA-256 is not the pinned one, and leaves
`DIR/jkernel-aarch64.boot` and `DIR/burrow` to pass to the daemon. Spark keeps the kernel file in memory while the machine runs, so
`jkernel` costs each machine about 24 MB more on the host.

The image says which kernel it is for (`"kernel": "jerboa"` in its manifest,
schema version 2), and the daemon boots that kernel for it; images without
the field keep booting the C kernel. Spark must offer the `v1` profile
(`spark --capabilities`), through which the kernel receives the environment,
network and mounts. `jerboa stop` delivers `SIGTERM` to the program, which the
kernel then shuts down cleanly.

The build warns of the system calls the program makes that the kernel does
not have (`warning: /program makes system calls this kernel does not have
...`); `burrow syscalls PROGRAM` lists every call it finds. A program may
never reach a call it links, so the image is built all the same.

The memory the program frees goes back to macOS about two seconds later:
the kernel reports free blocks of 2 MiB and more through a virtio-balloon
and Spark drops what is behind them, so the VM's footprint follows what the
program uses instead of staying at its peak. `jerboad --memory-reclaim=false`
leaves the device out. VMs of the C kernel on Spark do not get it, nor do
VMs on a Spark whose `spark --capabilities` does not list `memory_reclaim`.

Volumes (`-v`) hold Burrow, the new kernel's file system. A new volume is
formatted with it on the first `run` that mounts it writable, with the
volume's label; a volume that holds Burrow is mounted as it is. A volume of
the C kernel's file system (TFS) is refused with the way across:
`jerboa volume convert NAME` copies it into Burrow, verifies the copy and
keeps the TFS disk beside it as `disk-tfs.img`, the way back to the C
kernel until the volume is removed (what the program writes after the
conversion is not in it). A converted volume is not mounted by images of
the C kernel. An empty volume mounted `:ro` is refused, as it is for the C
kernel.

QEMU boots these images too (`jerboad --hypervisor qemu --jerboa-kernel
PATH`, on macOS and on Linux): the daemon answers the kernel's control
channel itself, with the same environment, network, volumes, stop and exit
status as on Spark. On an ARM64 Linux host it uses `qemu-system-aarch64`
(from the same directory as the default `qemu-system-x86_64`), with KVM
where `/dev/kvm` opens and emulation otherwise. Memory reclaim there needs a
QEMU whose balloon has the `vectors` property (QEMU 10 does; Debian 12's 7.2
does not, and the daemon logs that the VMs keep the memory they free).

Firecracker boots them on x86_64 Linux (`jerboad --hypervisor firecracker
--jerboa-kernel PATH`, Firecracker 1.13 or later): the daemon starts it with
`--enable-pci` and answers the control channel over the VM's vsock device,
with the same environment, network, volumes, stop and exit status.

Not yet supported for these images, and refused with that reason:
snapshots, and Firecracker on ARM64 Linux, whose machine the kernel does not
boot on. An older daemon that does not
know `--kernel` builds for the C kernel; the CLI notices and says to update
`jerboad`.

## Supported behavior

ARM64 ELF guests can use 1-8 vCPUs, 64-8192 MiB of RAM (1-4 and 64-2048 with a
VMM that does not answer `--capabilities`: Jerboa asks the VMM for its bounds), an ephemeral root disk,
and up to three persistent volumes. Environment, static network configuration and
mount labels are delivered through `opt/uni/*` firmware files. Root disk writes
never modify the image-store copy.

Without `--network`, existing private slirp configurations keep guest IP
`10.0.2.15` and VMM-owned TCP/UDP publishing. Their health checks still require
a published TCP port.

With `--network`, Spark connects its generic Unix Ethernet transport to
Jerboa's shared gVisor stack and Ethernet switch. QEMU is not required. Jerboa
allocates guest IPs from the network subnet, accepts `--ip`, and provides direct
VM-to-VM communication and DNS names/aliases within that network. Overlapping
subnets and duplicate allocated IPs are rejected. TCP/HTTP health checks dial
the guest through the stack, including ports that are not published.

TCP/UDP publishing supports explicit IPv4 bind addresses. An omitted address
binds `0.0.0.0` on all host IPv4 interfaces, for both slirp and shared
networks; use `127.0.0.1:HOST:GUEST` for local access. Slirp grants exactly
that address/protocol/nonzero port in `security.listeners`. A wildcard
listener grants no egress or DNS permission and does not match a concrete bind.
Darwin TCP `SO_REUSEADDR` can allow a concrete bind to coexist with a wildcard
bind on the same port (the concrete bind takes precedence); identical listener
endpoints collide. Binding collisions
fail startup and roll back the new VM's resources. Ports, accepted connections,
outbound sockets and the private link are closed when that VM stops, even if
other VMs keep the shared network alive. The daemon recreates links, forwarding,
DNS and health checks after replacement, and the VMM reconnects automatically.
Established connections may break and applications must retry.

Console output and VMM diagnostics are available through `jerboa logs`. The
manager observes guest exit separately from the persistent API supervisor,
preserving `on-failure` restart behavior. Existing VMs can be adopted after a
daemon crash; automatic restart policies are not applied to adopted VMs, matching
Jerboa's existing adoption behavior. Console history is not recovered.

## Network policy and limits

By default a guest reaches the public Internet and nothing nearer:

- **Allowed:** TCP and UDP to public IPv4 addresses, and external DNS through
  the daemon's resolver (`1.1.1.1:53`, or `JERBOA_DNS_UPSTREAM`; an empty value
  leaves guests without external DNS).
- **Refused:** the host itself (its loopback, through the guest's gateway) and
  private (`10/8`, `172.16/12`, `192.168/16`), shared (`100.64/10`),
  link-local (`169.254/16`), multicast and reserved addresses.

This is the policy QEMU guests have. Joining a named network adds
communication and service DNS inside that network; names of the network are
answered locally and never forwarded.

To state the permissions yourself, supply a JSON security object with
`jerboad --spark-security /absolute/path/policy.json`, or set
`JERBOA_SPARK_SECURITY` when starting the managed service. It replaces
the default entirely: `{"version": 1}` closes every outbound connection and
external DNS, as releases up to 0.58 did by default. For example:

```json
{
  "version": 1,
  "egress": [{"protocol": "tcp", "address": "192.0.2.10", "port": 443}],
  "dns": {"address": "1.1.1.1", "port": 53}
}
```

Add `"public_egress": true` to keep public addresses reachable beside the
exact rules, for instance to also open one address of the local network.

Replace the example destination with the actual endpoint needed by the guest.
Policy is shared by this daemon's Spark VMs. Slirp receives these rules
in the VMM and adds published listener permissions. For shared networks,
Jerboa enforces exact IPv4/protocol/port egress rules and uses only `dns` as its
external resolver. `JERBOA_DNS_UPSTREAM` does not override a supplied policy.
Service DNS is answered locally. Access through the network gateway to the
host is translated to `127.0.0.1`, so authorize that address and the required
port explicitly. Granting DNS does not authorize TCP/UDP to resolved addresses.

Shared networking requires version 1 hardened mode. It rejects development
mode, unknown policy fields and manually supplied `listeners`; publish host
listeners using port mappings. Jerboa gives the VMM only the exact private
Unix socket capability. Seatbelt remains enabled in the VMM and broker;
Internet sockets are owned by the policy-enforcing daemon.

The shared stack binds each Ethernet link to its assigned source MAC/IP,
rejects source spoofing, IPv6 and VLAN frames, validates framing before
allocating, and bounds each link's pending output to 64 frames. The transport
limit is 65536 bytes per frame; the stack MTU is 1500. Shared host connections
(published and outbound, including pending dials) are capped at 64 per VM and
256 per network. A VM may have 16 outbound TCP connections being set up at a
time, and a guest that does not finish its handshake within five seconds of
the host dial loses the attempt. UDP flows expire after 30 seconds without
response activity; TCP dials time out after five seconds. DNS has bounded
query workers, at most 16 of them per VM. A link whose VMM drains its output
too slowly to turn its queue over within 100 ms has frames dropped instead of
holding up the rest of the network, and is closed if it sends nothing for that
long. Removing a VM cancels its pending dials and closes its live host
connections.

- One IPv4 interface per VM. Custom IPs require a named network; TAP and
  multi-network attachments are explicitly rejected. The gateway is the first
  subnet host; custom Compose IPAM gateways are rejected.
- Jerboa provides snapshot CLI commands and RPCs for RAM, CPU/device state and
  the ephemeral root disk on named networks. Restore resumes the same stopped
  VM in place and recreates its network identity, DNS and published ports.
  VMs with volumes are rejected; snapshots are local-development artifacts,
  not portable backups. Established TCP connections are not preserved. See
  [snapshot requirements and acceptance]({% link snapshots.md %}).
- x86 emulation requires QEMU; Spark rejects `--emulate-x86`.
- Stop requests a VirtIO power-button shutdown. The updated Nanos kernel sends
  SIGTERM and synchronizes kernel-held writes before powering off. A compatible
  updated Spark binary is required alongside this kernel. The VMM forces exit
  after 35 seconds, with a separate 40-second Jerboa bound; force-stop/kill and
  timeout do not guarantee a flush. Application-only buffers still require
  application cleanup. See [shutdown behavior]({% link macos-shutdown.md %}).
- Host CPU shares and memory watchdog limits are rejected. Disk limits map to
  Spark's aggregate device limits: 1-1000000 IOPS and 1 MiB/s-1 TiB/s.
  Omitted values retain Spark's defaults, not unlimited I/O.
- Spark statistics aggregate the live supervisor/VMM process
  tree, with persistent CPU deltas and PID/start-time identity checks. RSS is
  host resident memory, not guest-internal used RAM. Native accounting requires
  cgo; see [statistics semantics]({% link macos-stats.md %}).

## Verification

```sh
go test ./...
python3 scripts/test-spark-macos.py
JERBOA_TEST_BIN="$PWD/dist/macos-arm64" python3 scripts/test-spark-network.py
```

The standalone smoke uses a temporary home, builds its own ARM64 guest through
Jerboa, and exercises one/four CPU boots, environment, persistent volumes,
TCP/UDP, occupied ports, guest exit, daemon recovery, failure restart and stop.
It uses `JERBOA_SPARK_BIN` or the sibling Spark build path. It does not
replace the user's managed daemon.

An additional manager-level test can use Spark's optional Jerboa demo disk
(HTTP 8080, UDP echo 8081, `MARKER=hvf-smoke`, `/shutdown`):

```sh
JERBOA_TEST_SPARK_BIN="$PWD/../Spark/build/macos-arm64/spark" \
JERBOA_TEST_SPARK_KERNEL="$PWD/dist/macos-arm64/tools/kernel.img" \
JERBOA_TEST_SPARK_DISK="$PWD/../Spark/build/macos-arm64/demo/root.img" \
go test ./internal/vm -run TestNativeSpark -v
```

## Shared networks and Compose

```sh
jerboa network create app --subnet 192.168.77.0/24
jerboa run service:latest --name postgres --network app --ip 192.168.77.10 \
  --health-check tcp:5432
jerboa run backend:latest --network app -e DATABASE_HOST=postgres \
  -p 127.0.0.1:8080:8080
```

Both images must contain ARM64 executables compatible with the Jerboa kernel.
A working network does not make an x86 PostgreSQL package executable on HVF.
The OPS PostgreSQL packages consulted on 2026-09-13 are x86_64. A separate
[ARM64 PostgreSQL fixture]({% link postgres-arm64.md %}) now builds a pinned
experimental pthread fork and tests real SQL from another guest, including
volume persistence after server replacement. It is not stock PostgreSQL or a
production/durability qualification. The general shared-network regression
still uses an ARM64 HTTP/UDP guest and reports that distinction explicitly.

Compose accepts the existing network list or an attachment mapping:

```yaml
services:
  postgres:
    image: postgres-arm64:latest
    health_check: tcp:5432
    networks:
      app:
        ipv4_address: 192.168.77.10
        aliases: [database]
  backend:
    image: backend-arm64:latest
    depends_on: [postgres]
    networks: [app]
    environment: [DATABASE_HOST=database, DATABASE_PORT=5432]
    ports: ['127.0.0.1:8080:8080']
networks:
  app:
    ipam:
      config:
        - subnet: 192.168.77.0/24
```

Services without attachments join an implicit network whose generated name is
scoped to the Compose file. Explicitly declared network names keep Jerboa's
existing global naming semantics. This remains
Jerboa's Compose subset, not a promise to accept every Docker Compose option.
Only one attachment/subnet is supported. Names and aliases are network-scoped
and persisted in VM configuration (`network_aliases` in the Run API).
A literal name/alias in the caller's network takes priority over stripping a
network suffix: `database.app` assigned to `postgres` wins over service
`database` in network `app`. If no literal match exists, `host.network`
is tried within that same scope. Explicit caller scope never switches networks.
Unscoped dotted queries infer their scope from the final suffix.

For an isolated build, put the rebuilt CLI and daemon in a separate directory
and link its `tools` directory to the existing ARM64 tools. Set
`JERBOA_TEST_BIN` to that directory and `JERBOA_SPARK_BIN` to the signed
Spark executable. `test-spark-network.py` covers IPAM, IP/name/alias
traffic, isolation, unpublished health, TCP/UDP bindings and collisions,
daemon SIGKILL/restart, Compose and default/explicit outbound and DNS policies.
The tests use a temporary HOME and a separate daemon socket.
