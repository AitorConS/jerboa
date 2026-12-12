---
layout: default
title: VM snapshots
description: "Capture a running VM and restore it in place with jerboa snapshot, with Spark on macOS, Linux and Windows: commands, limits, host compatibility and the JSON-RPC methods."
nav_order: 13
---

# VM snapshots

`jerboad` can capture a running VM into a private store and restore it **in
place**: the same stopped VM resumes from the captured instant with its ID,
MAC, IP, name, aliases and published ports. This is a deliberately narrow v1
for development on the host that took the snapshot. It is not a clone,
migration, backup or crash-consistency mechanism, and it is not approved for
production use.

Spark takes and restores the snapshots, of VMs of the Rust kernel on macOS
(Hypervisor.framework), Linux (KVM) and Windows (the Windows Hypervisor
Platform), with the Spark that `spark.lock` pins (0.2.1). On ARM64 hosts whose
VMs get a GICv2 (a Raspberry Pi 4 or 5) they are refused, as below.

Each refusal names its reason, the first that applies: a VM without a named
network and x86 emulation are refused as the requirements below say, and
then:

- `a VM of the C kernel, which Jerboa no longer runs`: a VM created before
  the C kernel was removed. It does not start either; rebuild its image and
  create the VM again. A snapshot taken of it is not restored.
- `this host gives VMs a GICv2 interrupt controller`: an ARM64 host whose own
  GIC cannot be virtualised as a GICv3 (a Raspberry Pi 4 or 5). Spark reports
  the controller in `spark --capabilities` (`"gic": "v2"`) and snapshots only
  a GICv3, so the daemon refuses before the VM is paused or stopped.
- `this Spark build does not offer snapshots on this host`: the VM's Spark
  supervisor does not say `"snapshots": true` in its API's `/capabilities`.
  Asked when a snapshot is created, before the VM is paused.
- `cannot restore a VM's volumes in place`: the Spark that would restore a VM
  with volumes does not say `"snapshot_drive_overrides": true` (Spark 0.2.0
  and later do). Asked before the snapshot is loaded; the VM stays stopped.

A restore of a VM with volumes is also refused when a volume
[changed since the snapshot](#volumes) or another running VM has it.

## Requirements and scope

- The VM runs the Rust kernel, on macOS, Linux or Windows.
- On ARM64, the host gives VMs a GICv3.
- The VM is attached to a named Jerboa network (`--network`). VMs without
  one (on macOS and Windows, those on their own private network; on Linux,
  those with no network) are rejected with `UNSUPPORTED_CAPABILITY`.
- A VM with Jerboa volumes is restored only while each volume holds exactly
  what the snapshot copied of it (see [Volumes](#volumes)).
- Restore targets the VM the snapshot was taken from, while it is stopped.
- A Spark build whose supervisor offers snapshots (`"snapshots": true` in
  its API's `/capabilities`), the one `spark.lock` pins.

## CLI and API

```sh
jerboa snapshot create <vm> <name>    # pause, capture, resume
jerboa snapshot restore <vm> <name>   # stopped VM -> running, in place
jerboa snapshot restore <vm> <name> --discard-volume-changes
                                      # put the snapshot's copy back in each
                                      # writable volume first
jerboa snapshot ls [--output json]
jerboa snapshot inspect <name>
jerboa snapshot rm <name>
```

JSON-RPC methods: `VM.SnapshotCreate {id, name}` returns `SnapshotInfo`,
`VM.SnapshotRestore {id, name, discard_volume_changes}` returns `VMInfo`
(`discard_volume_changes` is optional and false when absent, so a client that
does not know it gets the refusal of changed volumes), and `Snapshot.List {}`,
`Snapshot.Inspect {name}`, `Snapshot.Remove {name}`. Create and restore block
until they finish. Daemon shutdown cancels them; a client disconnect does not.

Names are 1-63 characters of lowercase letters, digits, `.`, `_` and `-`,
starting with a letter or digit. The client never chooses a path: the daemon
resolves names only inside its store.

## What is preserved

| Preserved from the snapshot | Recreated from the VM and current daemon |
| --- | --- |
| Guest RAM, vCPU and device state | The VM's network attachment (the switch link, with a fresh private socket) |
| Ephemeral root disk contents | Service DNS, name and aliases |
| A copy of each volume, to check the volume against | The volumes themselves, opened in place |
| Guest-visible MAC (checked, not changed) | Published ports and health checks |
| CPU, memory and VMM limits | Network policy (egress and DNS) |

The guest does not reboot; application state in memory resumes at the capture
instant. Established TCP connections and switch flow tables are **not**
preserved: clients must reconnect. After the restored incarnation stops, a
normal `VM.Start` boots the base image as usual. `VM.Start` on a stopped VM
creates a replacement with a new ID, so snapshots of the old ID cannot be
restored into it.

## Store

Snapshots live in `~/.jerboa/snapshots` of the daemon user (`jerboad
--snapshot-dir`): the home of the user who runs it on macOS and Windows, and
`/var/lib/jerboa/.jerboa/snapshots` for the `jerboa` service user that
`install.sh` sets up on Linux. Each entry is a `0700` directory containing the artifact
(`vm.snapshot`) and an atomically written sidecar, `jerboa-snapshot.json`. The
artifact is a directory of components, written by Spark, described by a
`manifest.json` with their sizes and SHA-256 digests. The sidecar records the VM ID and name, backend,
image, CPU/memory, a configuration fingerprint (environment values are hashed,
not stored), network name, subnet, gateway, IP, MAC and aliases, published
ports, host compatibility data, per-component sizes and SHA-256 digests, and
the total size. It never stores socket or temporary paths.

- Restore re-hashes every component and requires it to match both the
  manifest and the sidecar. Every file must be private (`0600`), owned by the
  daemon user, single-link and not a symlink. Unexpected entries are rejected.
  Spark repeats its own compatibility and integrity checks on load.
- Quotas apply before capture, using an estimate (RAM, root disk, kernel and
  volumes), and again at publication with the real size. Defaults: 16 snapshots and
  32 GiB total (`--snapshot-max-count`, `--snapshot-max-bytes`, 0 disables).
- Captures are staged under `.staging` and renamed into place only after the
  sidecar is flushed. Removal first moves the entry into staging. Incomplete
  staging is deleted at daemon start.
- `snapshot rm` refuses a snapshot a restore is using, including one referenced
  by an interrupted restore that has not been recovered yet.
- A snapshot contains guest RAM and device state, including environment
  variables passed to the VM. Treat the store as secret.

## Volumes

A snapshot of a VM with volumes holds a copy of each volume as it was at the
capture instant, beside the guest's memory, which has the volume's file
system mounted and may cache parts of it. The restored guest must find each
volume exactly as its memory remembers it, so a restore:

- opens each volume **in place** (Spark's `drive_overrides`): what the
  restored guest writes reaches the volume, as it would for a VM started on
  it. The root disk is restored on a private copy, as for any VM;
- is refused, before anything is launched, while another starting, running,
  stopping or restoring VM has the volume (`volume "NAME" is in use by STATE VM
  ID; stop it first`), unless both mount it read-only;
- has Spark compare each volume with the snapshot's copy (size and SHA-256)
  before the guest runs. A volume that differs is refused with
  `volume "NAME" (mounted at PATH) was written after the snapshot was taken`
  and `a volume changed since the snapshot`; the VM stays stopped and the
  volume is not modified.

A volume changes when any VM writes to it after the snapshot, the snapshotted
VM included, and also when a VM **stops gracefully**: the guest unmounts the
volume on the way down, which writes to it. So after a plain `jerboa stop` a
VM with a writable volume is not restored as it is. There are two ways back
to the snapshot:

- **Stop with `jerboa stop --force`** when you mean to go back to the
  snapshot, and run no other VM on its volumes meanwhile. The guest is killed
  without unmounting, the volume still holds what the snapshot copied, and a
  plain `jerboa snapshot restore` opens it as it is.
- **Restore with `--discard-volume-changes`.** Before the load, the
  snapshot's copy of each writable volume is put back in the volume, and the
  restore then goes on as above. **Everything written to those volumes since
  the snapshot is lost**, by this VM or by any other. The checks that can
  refuse the restore (the snapshot's integrity, the VM's configuration, a
  volume another running VM has, a Spark without `drive_overrides`) all run
  before anything is overwritten.

`--discard-volume-changes` replaces each volume atomically. The snapshot's
copy is written to a temporary file beside the volume, with its mode and
owner, flushed, read back and compared with the size and SHA-256 the
snapshot's manifest records; only when every writable volume's copy matches
are they renamed over the volumes, and the directory flushed. A failure
before that leaves every volume as it was; a daemon killed meanwhile leaves
a temporary `.disk.img.tmp-restore`, which the daemon removes when it starts.
Each rename is atomic, but a VM's volumes are renamed one after another: if
a rename fails, or the daemon is killed, after the first volume was put back,
some volumes hold the snapshot's content and the rest do not. The error names
the volumes already put back; running the restore again with
`--discard-volume-changes` puts back all of them.
The copy keeps the volume sparse, but needs as much free space on the
volume's file system as the snapshot's copy takes. Each volume's copy is
refused before it is written when it does not fit (counting the copies of
the VM's other volumes already staged on that file system); the copies
already written are then removed and no volume is changed.

A read-only volume is never overwritten, not even with
`--discard-volume-changes`: the VM mounts it read-only, so whoever writes to
it is another VM, whose writes are not this snapshot's to discard. Spark still
compares it, and a read-only volume that changed is refused with that reason.
With `--discard-volume-changes` the daemon compares the read-only volumes
itself first, so a changed one refuses the restore before any writable volume
is overwritten.

The comparison reads every volume whole, on create (Spark copies it into the
snapshot; a clone where the file system makes them, a full copy elsewhere)
and on restore (Spark hashes it before the guest runs). Both take longer, and
a snapshot takes more space, with large volumes: the store's quota counts
each volume's full size, and the daemon waits for a load for ten minutes plus
one second per 32 MiB of volume.

While a restore runs, the daemon does not start, run or remove other VMs or
build images: the restore holds the lock that keeps two of them from claiming
the same address, name or volume, from its checks to the guest's resume. With
small volumes that is seconds; with volumes of several GiB, and more with
`--discard-volume-changes`, which copies each one first, those operations
wait for the restore to end.

## Lifecycle coordination

Create pauses the guest through the VMM API, captures it, publishes the entry
and always resumes it. If resume fails, the VM is force-stopped and the error
says so. The daemon never reports a paused guest as running.

Restore runs under the same daemon lock as `VM.Run` and `VM.Start`. It:

1. validates the snapshot, the VM's identity and configuration fingerprint,
   the exact MAC, and that the registered network keeps its subnet and
   gateway, the IP belongs to this VM, no other live VM on that network
   holds its name or aliases, and no other running VM has one of its
   volumes (unless both mount it read-only);
2. marks the VM `restoring` (persisted) and prepares the host side: the
   switch link gets the same MAC, a new socket, DNS and the original
   published ports;
3. starts a VMM without a guest, configures what the snapshot does not carry
   (the `unix-stream` interface and socket capability), loads the snapshot
   with each volume opened in place, waits for `Paused` and resumes;
4. persists the VM as `running` before confirming success and starts
   health checks, statistics and the normal exit monitor. A persistence error
   triggers rollback instead of returning success.

Any failure (port or alias collision, integrity, compatibility, a volume
that changed, load or resume error) stops only the VMM this restore launched, releases what it
prepared on the host (link, publications) and returns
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
interrupted earlier comes back stopped. In local acceptance, daemon kills at
`supervisor-started`, `loading` and `resuming` all rolled back to stopped; the
adopt-while-restoring branch is implemented but was not observed on real HVF,
and adoption of a completed restore after a daemon kill was observed.

## Network policy

The snapshot never widens network permissions. A restored VM can reach only
what a freshly started VM with the same configuration could reach.

Egress, DNS forwarding and listeners come from the daemon's current
`--spark-security` policy. Spark rejects snapshots whose `unix-stream`
interface ID or MAC differ, and IP rules inside the VMM configuration.

## What Spark captures

Spark captures RAM, vCPU and interrupt-controller state (the GICv3 on ARM64),
VirtIO state, the ephemeral root disk and each volume into its own artifact. The daemon recreates the switch link, service DNS,
aliases and publications from the VM's own configuration.

## Limits

- Not portable: the same host, OS build, VMM build and device model are
  required, and the store is not an export format.
- No VMs without a named network, no cross-VM clone, no change of network
  or IP. A VM with volumes is restored only onto volumes that have not
  changed since the snapshot.
- Established TCP connections are lost across stop/restore.
- Every restore of the same snapshot resumes the same memory, including the
  guest's random-number generator state and any keys or tokens it holds.
  Do not rely on the guest to produce unique secrets after a restore.
- The guest is paused for the whole capture, and services do not answer
  during it. Jerboa does not adjust guest time. Guest clock behaviour across
  pause, capture and restore was not measured by the Jerboa acceptance.
- Snapshot sizes are roughly guest RAM plus the root disk plus the volumes.
  Quotas bound them, but there is no compression or deduplication.
- The Jerboa-owned `VM.Start` path does not use snapshots, and restart
  policies always boot the base image.
- Validation: the end-to-end snapshot tests (`tests/e2e/snapshot_test.go`:
  create and restore, a VM with a volume, a changed volume refused, and
  `--discard-volume-changes`) run on the Linux KVM and Windows Hypervisor
  Platform runners, and each release candidate's macOS app passes the harness
  below on an Apple Silicon Mac (see the [0.1.0 evidence](https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.0)).
  Untested scenarios are not supported claims.

## macOS acceptance harnesses

The daemon/CLI acceptance runs an isolated `jerboad` (its own `HOME`,
`TMPDIR`, socket and dynamic ports) against real HVF guests. `--bin-dir` holds
the `jerboa` and `jerboad` under test; the kernel and `burrow` default to
`jkernel` and `burrow` in it, as in a bundle's `bin/` or the Desktop app's
`Contents/Resources/bin`:

```sh
B=path/to/jerboa-bundle/bin
python3 scripts/test-jerboa-snapshots.py --bin-dir "$B" \
  --spark-bin "$B/spark" --go-bin "$(command -v go)" --output-dir /absolute/output
```

It covers create and JSON-RPC restore, a VM with a volume, negative cases,
races and daemon `SIGKILL` recovery, and signals only processes carrying its
private path. `scripts/release/native-macos.sh` runs it against each release
candidate's app.

The low-level Spark harness drives the supervisor API directly with Jerboa's
switch, without `jerboad`:

```sh
python3 scripts/test-spark-snapshot-network.py \
  --spark-bin path/to/spark \
  --seed-snapshot path/to/seed.snapshot \
  --output-dir /absolute/output \
  --go-bin "$(command -v go)"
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
PUT /snapshot/load      {"snapshot_path":"/absolute/private/vm.snapshot",
                         "drive_overrides":[{"drive_id":"vol0","path_on_host":"/absolute/volume/disk.img"}]}
GET /operations/<id>
PUT /actions            {"action_type":"Resume"}
```

Do not send `ForceStop`, pause or snapshot requests directly to a
Jerboa-managed VM's VMM. Use the CLI or API so the daemon's state, claims and journal stay
consistent.
