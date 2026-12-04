---
layout: default
title: VM snapshots
description: "Capture a running VM and restore it in place with jerboa snapshot, on Linux with Firecracker and on macOS with Spark: commands, limits, host compatibility and the JSON-RPC methods."
nav_order: 13
---

# VM snapshots

`jerboad` can capture a running VM into a private store and restore it **in
place**: the same stopped VM resumes from the captured instant with its ID,
MAC, IP, name, aliases and published ports. This is a deliberately narrow v1
for development on the host that took the snapshot. It is not a clone,
migration, backup or crash-consistency mechanism, and it is not approved for
production use.

Snapshots work with two backends:

- **Firecracker on Linux** (and WSL), the default Linux backend;
- **Spark on macOS** (Apple Silicon).

QEMU, on either platform, reports `UNSUPPORTED_CAPABILITY`. A snapshot is
restored only by the backend that took it.

## Requirements and scope

- The VM is attached to a named Jerboa network (`--network`). VMs without
  one (the default slirp network on macOS, no network on Linux) are rejected
  with `UNSUPPORTED_CAPABILITY`.
- The VM has **no Jerboa volumes**. A volume is external state the snapshot
  does not contain, so its consistency with guest RAM cannot be guaranteed;
  such VMs are rejected.
- Restore targets the VM the snapshot was taken from, while it is stopped.
- Linux: the guest's memory is not backed by huge pages (see
  [Linux (Firecracker)](#linux-firecracker)).
- macOS: Apple Silicon, the supported macOS 26 build, and `jerboad
  --hypervisor spark` with a snapshot-capable `Spark` build.

## CLI and API

```sh
jerboa snapshot create <vm> <name>    # pause, capture, resume
jerboa snapshot restore <vm> <name>   # stopped VM -> running, in place
jerboa snapshot ls [--output json]
jerboa snapshot inspect <name>
jerboa snapshot rm <name>
```

JSON-RPC methods: `VM.SnapshotCreate {id, name}` returns `SnapshotInfo`,
`VM.SnapshotRestore {id, name}` returns `VMInfo`, and `Snapshot.List {}`,
`Snapshot.Inspect {name}`, `Snapshot.Remove {name}`. Create and restore block
until they finish. Daemon shutdown cancels them; a client disconnect does not.

Names are 1-63 characters of lowercase letters, digits, `.`, `_` and `-`,
starting with a letter or digit. The client never chooses a path: the daemon
resolves names only inside its store.

## What is preserved

| Preserved from the snapshot | Recreated from the VM and current daemon |
| --- | --- |
| Guest RAM, vCPU and device state | The VM's network attachment (Linux: its tap on the network bridge; macOS: the switch link with a fresh private socket) |
| Ephemeral root disk contents | Service DNS, name and aliases |
| Guest-visible MAC (checked, not changed) | Published ports and health checks |
| CPU, memory and VMM limits | Network policy (guard rules on Linux, egress/DNS on macOS) |

The guest does not reboot; application state in memory resumes at the capture
instant. Established TCP connections and switch flow tables are **not**
preserved: clients must reconnect. After the restored incarnation stops, a
normal `VM.Start` boots the base image as usual. `VM.Start` on a stopped VM
creates a replacement with a new ID, so snapshots of the old ID cannot be
restored into it.

## Store

Snapshots live in `~/.jerboa/snapshots` of the daemon user (`jerboad
--snapshot-dir`). Each entry is a `0700` directory containing the artifact
(`vm.snapshot`) and an atomically written sidecar, `jerboa-snapshot.json`. The
artifact is a directory of components described by a `manifest.json` with
their sizes and SHA-256 digests: on macOS Spark writes it; on Linux Jerboa
writes it around Firecracker's files (`vmstate`, `memory`) and its copy of the
root disk (`rootfs.img`). The sidecar records the VM ID and name, backend,
image, CPU/memory, a configuration fingerprint (environment values are hashed,
not stored), network name, subnet, gateway, IP, MAC and aliases, published
ports, host compatibility data, per-component sizes and SHA-256 digests, and
the total size. It never stores socket or temporary paths.

- Restore re-hashes every component and requires it to match both the
  manifest and the sidecar. Every file must be private (`0600`), owned by the
  daemon user, single-link and not a symlink. Unexpected entries are rejected.
  On macOS Spark repeats its own compatibility and integrity checks on load.
- Quotas apply before capture, using an estimate (RAM + root disk, plus the
  kernel on macOS), and again at publication with the real size. Defaults: 16 snapshots and
  32 GiB total (`--snapshot-max-count`, `--snapshot-max-bytes`, 0 disables).
- Captures are staged under `.staging` and renamed into place only after the
  sidecar is flushed. Removal first moves the entry into staging. Incomplete
  staging is deleted at daemon start.
- `snapshot rm` refuses a snapshot a restore is using, including one referenced
  by an interrupted restore that has not been recovered yet.
- A snapshot contains guest RAM and device state, including environment
  variables passed to the VM. Treat the store as secret.

## Lifecycle coordination

Create pauses the guest through the VMM API, captures it, publishes the entry
and always resumes it. If resume fails, the VM is force-stopped and the error
says so. The daemon never reports a paused guest as running.

Restore runs under the same daemon lock as `VM.Run` and `VM.Start`. It:

1. validates the snapshot, the VM's identity and configuration fingerprint,
   the exact MAC, and that the registered network keeps its subnet and
   gateway, the IP belongs to this VM, and no other live VM on that network
   holds its name or aliases;
2. marks the VM `restoring` (persisted) and prepares the host side: on Linux
   the captured root disk is copied back where Firecracker reopens it and the
   VM's tap is recreated on the network bridge, bound by the guard to the same
   MAC and IP; on macOS the switch link gets the same MAC, a new socket, DNS
   and the original published ports;
3. starts a VMM without a guest, configures what the snapshot does not carry
   (Linux: metrics; macOS: the `unix-stream` interface and socket capability),
   loads the snapshot, waits for `Paused` and resumes;
4. on Linux applies the VM's resource limits and publishes its ports, then, on
   both, persists the VM as `running` before confirming success and starts
   health checks, statistics and the normal exit monitor. A persistence error
   triggers rollback instead of returning success.

Any failure (port or alias collision, integrity, compatibility, load or
resume error) stops only the VMM this restore launched, releases what it
prepared on the host (tap, root disk copy, link, publications) and returns
the VM to `stopped`.

A per-VM lifecycle claim is acquired by start, stop, kill, removal, snapshot
operations and automatic restart. Signals use the stop/kill lifecycle too.
Conflicting operations fail with "vm lifecycle operation in progress"; the
registry is rechecked after acquisition to reject an already removed VM. An automatic
restart waiting in backoff blocks restore, and a restart skips a VM that is no
longer stopped.

### Crash recovery

Create and restore write a durable journal record in `.operations` before each
externally visible effect (pause, capture, publication, VMM launch,
load, resume). At start-up, before adopting running VMs, the daemon:

- adopts an interrupted restore whose own VMM (matched by PID and
  VM-specific API socket in its command line) already reports `Running`;
- otherwise stops that VMM, removes what the restore left on the host and
  rolls the VM back to `stopped`, with a warning in `jerboa inspect`;
- resumes a guest left paused by an interrupted capture;
- then removes incomplete staging. An interrupted capture is never published.

If resuming the guest or persisting recovery fails, daemon startup fails and
keeps the operation journal for the next attempt. A failed restore also keeps
its journal when rollback cannot be persisted. Do not delete these records to
bypass an error; resolve the reported storage or VMM error and restart the
daemon.

This is ordered recovery, not atomicity. A restore interrupted after resume
but before the state was persisted is designed to come back running; one
interrupted earlier comes back stopped. On macOS, in local acceptance, daemon
kills at `supervisor-started`, `loading` and `resuming` all rolled back to
stopped; the adopt-while-restoring branch is implemented but was not observed
on real HVF, and adoption of a completed restore after a daemon kill was
observed. On Linux these paths are covered by unit tests against a simulated
Firecracker; a daemon kill during a real restore has not been exercised.

## Network policy

The snapshot never widens network permissions. A restored VM can reach only
what a freshly started VM with the same configuration could reach.

- Linux: the guard binds the recreated tap to the VM's MAC and IP before the
  guest resumes, and the network's current isolation rules apply.
- macOS: egress, DNS forwarding and listeners come from the daemon's current
  `--spark-security` policy. Spark rejects snapshots whose `unix-stream`
  interface ID or MAC differ, and IP rules inside the VMM configuration.

## Linux (Firecracker)

Jerboa drives upstream Firecracker's snapshot API: `PATCH /vm` to pause and
resume, `PUT /snapshot/create` for a full snapshot, and `PUT /snapshot/load`
into a fresh Firecracker process. Firecracker does not snapshot disks, so
Jerboa copies the VM's ephemeral root disk (a reflink clone where the
filesystem supports it, a sparse copy otherwise) while the guest is still
paused, after Firecracker has flushed it: memory and disk are from the same
instant. The guest resumes as soon as the copy is made; hashing the
components and writing the manifest happen after that.

Firecracker restores a snapshot only on the software and hardware it was
taken on, and Jerboa sets no CPU template, so the guest saw the host CPU's
features. Each snapshot records the host it was taken on and restore refuses,
with an error that names the difference, when:

- the Firecracker version differs (take a new snapshot after upgrading
  Firecracker);
- the architecture or the CPU vendor differs;
- this host's CPU lacks a feature the snapshot's CPU had;
- the host kernel series (major.minor) differs. Patch updates of the same
  series are accepted.

Other conditions:

- Firecracker reopens the root disk at the path recorded in the snapshot, so
  the daemon must keep its VM disks where it did then (`jerboad --disk-dir`).
  A restore under another directory is refused.
- The VM's tap name and vsock socket are passed again on load
  (`network_overrides`, `vsock_override`) when they changed since the
  capture, for instance after the runtime directory moved.
- VMs whose memory is backed by 2 MiB huge pages are refused: Firecracker
  restores those only through a userfaultfd page-fault handler, which Jerboa
  does not run. `jerboad` uses huge pages for a VM when the host has enough
  free ones reserved (`vm.nr_hugepages`) and its memory size is an even
  number of MiB.
- Guest time resumes from the capture instant (kvmclock is not advanced).
- The VMM log and metrics are configured again on the new process; the
  snapshot does not carry them.

## macOS (Spark)

The Spark fork captures RAM, vCPU/GIC and VirtIO state and the ephemeral root
disk into its own artifact. The daemon recreates the switch link, service DNS,
aliases and publications from the VM's own configuration.

## Limits

- Not portable: the same host, OS build, VMM build and device model are
  required, and the store is not an export format.
- No volumes, no VMs without a named network, no cross-VM clone, no change of
  network or IP.
- Established TCP connections are lost across stop/restore.
- Every restore of the same snapshot resumes the same memory, including the
  guest's random-number generator state and any keys or tokens it holds.
  Do not rely on the guest to produce unique secrets after a restore.
- The guest is paused for the whole capture, and services do not answer
  during it. Jerboa does not adjust guest time. Guest clock behaviour across
  pause, capture and restore was not measured by the Jerboa acceptance.
- Snapshot sizes are roughly guest RAM plus the root disk. Quotas bound them,
  but there is no compression or deduplication.
- The Jerboa-owned `VM.Start` path does not use snapshots, and restart
  policies always boot the base image.
- macOS validation so far covers one Apple M5 host. See the acceptance report
  for what was tested; untested scenarios are not supported claims. On Linux
  the integration suite takes, changes, stops and restores a real Firecracker
  VM on the KVM CI runner (`tests/integration`).

## macOS acceptance harnesses

The daemon/CLI acceptance runs an isolated `jerboad` (its own `HOME`,
`TMPDIR`, socket and dynamic ports) against real HVF guests:

```sh
export GO="$PWD/../Spark/experiments/hvf/build/guest-tools/go/bin/go"
B=path/to/jerboa-bundle/bin
python3 scripts/test-jerboa-snapshots.py --bin-dir path/to/jerboa-under-test \
  --spark-bin "$B/spark" --tools-dir "$B/tools" \
  --go-bin "$GO" --output-dir /absolute/output
```

It covers create and JSON-RPC restore, negative cases, races and daemon
`SIGKILL` recovery, and signals only processes carrying its private path.

The low-level Spark harness drives the supervisor API directly with Jerboa's
switch, without `jerboad`:

```sh
python3 scripts/test-spark-snapshot-network.py \
  --spark-bin dist/sol-closure/snapshots/bin/spark \
  --seed-snapshot dist/sol-closure/snapshots/seed.snapshot \
  --output-dir dist/sol-closure/snapshots/versioned-run \
  --go-bin "$GO"
```

## Low-level Spark workflow

For reference, the Spark API sequence the daemon automates:

```text
PUT /actions         {"action_type":"Pause"}
PUT /snapshot/create {"snapshot_path":"/absolute/private/vm.snapshot"}
GET /operations/<id>

# restore, from a supervisor started with only --api-sock
PUT /network-interfaces [{"iface_id":"eth0","guest_mac":"02:…","backend":"unix-stream","socket_path":"/absolute/private/new.sock"}]
PUT /security           {"version":1,"unix_stream":"/absolute/private/new.sock"}
PUT /snapshot/load      {"snapshot_path":"/absolute/private/vm.snapshot"}
GET /operations/<id>
PUT /actions            {"action_type":"Resume"}
```

Do not send `ForceStop`, pause or snapshot requests directly to a
Jerboa-managed VM's VMM, on either platform. Use the CLI or API so the daemon's state, claims and journal stay
consistent.
