# Changelog

What changed in each version of Jerboa (the `jerboa` CLI, the `jerboad`
daemon and the Spark hypervisor and Rust kernel they ship with), written for
people who use it.

The format follows
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). Each version
leads with the changes that can affect an existing setup and what to do about
them. Numbers such as (#396) are pull requests of
[JerboaVM/jerboa](https://github.com/JerboaVM/jerboa/pulls?q=is%3Apr+is%3Amerged).
Dates are the UTC day a version was published on the signed stable channel,
`https://releases.jerboa.dev`; [`docs/releases/`](docs/releases/) holds the
validation evidence of each one.

Jerboa restarted at 0.1.0. The versions before it (up to 0.64.0) ran the C
kernel on QEMU and Firecracker, and nothing they installed or built is
upgraded in place: their history is in the git history of this file.

## [Unreleased]

### Fixed

- On Windows, stopping or removing a VM whose guest had already exited after
  the daemon restarted no longer fails with "TerminateProcess: Access is
  denied"; the VM is stopped as on Linux and macOS.
- **`jerboa logs` explains a system call the kernel does not have again.** It
  looked for the old kernel's `unimplemented syscall` and missed the Rust
  kernel's `unimplemented system call N`. The help of `jerboa snapshot` and of
  `jerboa run --emulate-x86`, `--disk-io-engine` and `--volume-cache` now says
  what Spark does: snapshots work on every platform, with volumes, and Spark
  refuses x86 emulation, `async` disk I/O and the `unsafe` volume cache.
- **A volume that does not mount is warned about again.** `jerboa inspect`
  looked for the old kernel's `storage: mount point` lines, which the Rust
  kernel never prints, so a volume that failed to mount went unnoticed and its
  writes were lost on stop. It now reads the Rust kernel's
  `mount <path>: <reason>` line and shows the reason in the warning. A mount
  point missing from the image is no longer a failure: the kernel makes it, so
  it need not be listed in `[build] dirs`.
- **The registry and port-forward metrics count.** `jerboa_push_total`,
  `jerboa_pull_total`, `jerboa_push_errors_total` and
  `jerboa_pull_errors_total` follow the daemon's pushes and pulls, and
  `jerboa_port_forwards_active` the published ports of running VMs; they
  stayed at 0. `jerboa_vm_restarts_total` already counted restarts by the
  restart policy, which the docs now say.

## [0.1.0] - 2026-12-11

### Changed

- **Jerboa starts again at 0.1.0, on Spark and the Rust kernel only.** Every
  VM, on Linux, macOS and Windows, runs Jerboa's Rust kernel on the Spark
  hypervisor: KVM on Linux, Hypervisor.framework on Apple Silicon and the
  Windows Hypervisor Platform on Windows. There is no upgrade from 0.64.0 or
  earlier: install 0.1.0 afresh and rebuild your images (#392, #393, #394,
  #395, #396).
- **A release pins the runtime it was tested with.** Each release ships the
  Spark that `spark.lock` pins (0.2.1) and the Rust kernel and `burrow` that
  `rust-kernel.lock` pins (0.2.0), and names them in its signed manifest as
  the `spark`, `kernel` and `burrow` components. Every file is checked
  against the SHA-256 its lock records and against the build provenance of
  the release workflow that produced it at the pinned tag. `jerboa version`
  lists them. The manifest also names a `jerboad` for Windows.
- **`jerboad` runs as an ordinary user on Linux.** It needs `/dev/kvm` (the
  `kvm` group), not root or `CAP_NET_ADMIN`. Guest networks are the daemon's
  own switch, as on macOS: no bridges, tap devices or nftables tables, and
  published ports are served by the daemon. `jerboad` finds Spark with
  `--spark-bin` (default: `spark` on the PATH, else beside `jerboad`), the
  kernel with `--jerboa-kernel` and `burrow` with `--burrow` (default: beside
  `jerboad`, else on the PATH).
- **The Linux installer sets up Spark.** `install.sh` needs `/dev/kvm` and
  installs Spark, the Rust kernel and `burrow` in
  `/usr/local/libexec/jerboa`, beside `jerboa` and `jerboad`, each checked
  against the SHA-256 the installer pins. The `jerboad` service runs as the
  `jerboa` user in the `kvm` group with `CAP_NET_BIND_SERVICE` only.
- **`--cpu-shares` and `--memory-max` work without root on Linux.** Each
  VM's Spark starts in a cgroup below the daemon's own, which the
  `jerboad` service now delegates (`Delegate=cpu memory`), instead of in
  `/sys/fs/cgroup/jerboa`, which only root could create. Spark's VMM and
  network processes are in it from the start, and it is removed when the VM
  stops or, after a crash, when the daemon starts again. A daemon whose
  cgroup is not delegated refuses the run and says how to delegate it.
- **The macOS app carries the kernel and `burrow`** beside `jerboad`, so the
  daemon finds them without flags.

### Added

- **Snapshots of VMs of the Rust kernel on macOS, Linux and Windows.**
  `jerboa snapshot create` and `restore` now work for a VM of the Rust kernel
  on a named network, on Apple Silicon, on Linux with KVM and on Windows with
  the Windows Hypervisor Platform. They are still refused on an ARM64 host
  whose VMs get a GICv2 (a Raspberry Pi 4 or 5), with the reason. See
  [docs/snapshots.md](docs/snapshots.md).
- **Snapshots of VMs with volumes.** A snapshot holds a copy of each volume,
  and a restore opens the volumes in place, so what the restored guest writes
  reaches them. A restore is refused, and the VM stays stopped with its
  volumes untouched, when a volume changed since the snapshot (`a volume
  changed since the snapshot`, naming it) or another running VM has it. A
  graceful `jerboa stop` writes to the volumes as the guest unmounts them:
  stop a VM you mean to restore with `jerboa stop --force`, or restore with
  `jerboa snapshot restore --discard-volume-changes`, which puts the
  snapshot's copy back in each writable volume first and so discards
  everything written to it since the snapshot (`discard_volume_changes` in
  `VM.SnapshotRestore`; read-only volumes are never overwritten). Restoring a VM
  with volumes needs Spark 0.2.0 or later, which this release ships; creating and
  restoring take longer, and snapshots take more space, with large volumes.
- **Jerboa Desktop on Windows runs the engine natively.** The installer
  carries `jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel
  beside `jerboa.exe`, turns on the Windows Hypervisor Platform, and the app
  starts and stops the daemon with `jerboa daemon start|stop|restart`, as the
  CLI does. No WSL is involved.
- `jerboa daemon dial-stdio` (hidden) relays its standard input and output to
  the daemon's socket, for clients that cannot open a Unix socket on Windows,
  such as Jerboa Desktop. It never starts the daemon.
- On Windows each VM boots a copy of the kernel in its own temporary
  directory, not the installed file. Spark gives a VM access to the kernel
  by changing the file's access list, which a standard user cannot do to a
  kernel installed under Program Files, so the VMs of a standard user failed
  to boot with `jkernel: access list: Access is denied`. The installed
  kernel is no longer changed.
- **Images of the Rust kernel.** `jerboa build` makes them with `burrow
  mkfs` (manifest `schemaVersion` 2, `"kernel": "jerboa"`) and warns of the
  system calls the program makes that the kernel does not have. `jerboa run`
  boots them with environment, published ports, volumes, logs and a clean
  `stop`.
- **Push and pull.** An image records a recipe that carries its disk in
  chunks of 1 MiB (toolset `jerboa-disk/1`): `jerboa push` uploads only the
  chunks with data, each once, and `jerboa pull` writes them in place and
  checks the disk against its digest without running any tool. See
  `docs/registry.md`.
- **Volumes on Burrow,** the Rust kernel's file system: `jerboa run -v`
  formats a new volume the first time an image mounts it.
- **Jerboa on Windows without WSL2 (preview).** `jerboad.exe` runs as a
  process of the user; no administrator is needed once the Windows
  Hypervisor Platform is on. `jerboa daemon start|stop|restart|status|logs`
  manage it, the first command that needs it starts it, and `jerboa doctor`
  says when the Windows feature is missing and how to turn it on. See
  `docs/windows.md`.
- **VMs give back the memory they free.** The kernel reports free blocks of
  2 MiB and more to Spark through a virtio-balloon about two seconds after
  they are freed, and Spark returns them to the host; `jerboad
  --memory-reclaim=false` turns it off.

### Removed

- **QEMU and Firecracker.** `jerboad --hypervisor`, `--qemu`, `--fc-bin`,
  `--fc-kernel`, `--fc-metrics-dir` and `--port-publish`, `jerboa daemon
  --hypervisor` and the `hypervisor` key of `jerboa config` are gone, with
  the nftables guard and kernel NAT they needed on Linux, and so are the
  installer's `HYPERVISOR`, `FIRECRACKER_VERSION`, `FIRECRACKER_SHA256` and
  `FC_ARCH` variables and the `hypervisor` input of the `setup-jerboa`
  action. Spark runs on Apple Silicon only, so macOS on Intel and x86
  emulation on Apple Silicon are not supported.
- **WSL2.** Windows runs `jerboad` natively only: the WSL2 distro (and the
  `distro` component of the release manifest), `jerboa daemon install`,
  `reinstall` and `uninstall`, and the `daemon.backend` key of `jerboa
  config` are gone. A configuration file that still sets `daemon.backend` is
  read without it.
- **The C kernel.** `jerboa build --kernel` and `--layout`, `jerboad
  --tools-dir` and `--spark-kernel`, `jerboa kernel`, TFS volumes and
  `jerboa volume convert` are gone, and `~/.jerboa/tools` is no longer read
  or written. An image of the C kernel (manifest schema 1) is refused with a
  message to rebuild it, and `jerboa pull` refuses a C-kernel recipe. The
  kernel source moved to
  [JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel).
- **Network bridges and drivers.** Every network is the daemon's own switch,
  so `jerboa network ls` no longer prints the `DRIVER` and `BRIDGE` columns,
  its JSON and that of `network create` and `network inspect` drop the
  `driver` and `bridge` fields, `jerboa network create --driver` is gone,
  and so is the `jerboa_bridge_count` metric. A network created by an
  earlier version is listed and used as before. A compose file's `driver:`
  is still accepted, and ignored.

### Fixed

- **Jerboa 0.1.0 refuses every release manifest signed before the restart.**
  The manifests of 0.64.0 and earlier carry the same signature, and 0.64.0 is
  a higher version than 0.1.0, so a client of the new line with no state of its
  own would have taken a replayed one for an update. The oldest manifest it
  accepts is now later than all of them. The release candidate also builds when
  no release is published yet, using that floor, instead of failing to download
  the stable channel.
- `scripts/rust-kernel.sh` fetches burrow on Windows: the release names it
  `burrow-VERSION-windows-x86_64.exe`, and the script asked for the name
  without `.exe`. On Windows it copies the files to their short names
  (`jkernel-x86_64.boot`, `burrow.exe`) instead of linking them.
  `scripts/spark.sh` takes `spark.exe` from the Windows archive, and Spark's
  `LICENSE` on every host.
- **A VM on a Jerboa network on macOS can resolve names.** Spark tells the
  kernel to ask the network's gateway for names, and the daemon answered
  only at its own resolver address, so lookups of other VMs and of public
  hosts timed out. The daemon now answers at the gateway too.
- **A VM that was booting when the daemon was killed no longer leaves its
  Spark process running.** The daemon recorded the process only once the VM
  was ready, so a daemon killed during the boot came back with no record of
  it, and the process outlived the VM. It is now recorded as soon as it is
  launched, and the restarted daemon adopts it like any other running VM.
- **A daemon killed just as it launched a VM's Spark process no longer leaves
  that process running.** Between the launch and the record of its process
  the VM was still recorded as created (or, for a snapshot restore, the
  restore journal named no process), so the restarted daemon knew of nothing
  to stop. A VM is now recorded as starting before its Spark process is
  launched, and the restarted daemon finds the process of a start or restore
  it did not finish by the VM's API socket, ends it and marks the VM stopped.
- **The daemon recovers when its runtime directory is removed from the temp
  directory.** A temp-dir cleaner (systemd-tmpfiles, macOS's periodic sweep)
  that removed `jerboa-run-<uid>` under a running daemon made every later
  VM start and snapshot restore fail with "bind: no such file or directory"
  until the daemon restarted. The daemon now makes the directory again.
- **`jerboa build`, `jerboa pkg load`, `jerboa volume seed` and
  `jerboa volume migrate` no longer wait forever on a daemon that dies while
  answering.** On Windows the
  daemon's close does not always reach the CLI, which kept waiting for the
  rest of a reply that had already begun. The CLI now gives up when a begun
  reply sends nothing more for 15 seconds; how long the daemon works before
  it answers is still not limited.
- **On macOS and Windows, publishing a port that is already taken fails
  `jerboa run`.** Spark 0.2.0 started the VM anyway, without that port, and
  only its log said why. Spark 0.2.1, which this release ships, does not
  start the guest until its network has opened every published port, and
  the daemon reports `spark boot failed: ... Address already in use`.

### Security

- **Built with Go 1.27.5 and `golang.org/x/net` 0.64.0**, which fix
  GO-2026-7052 (excessive CPU when an HTTP response carries many trailers).

[Unreleased]: https://github.com/JerboaVM/jerboa/commits/main
[0.1.0]: https://github.com/JerboaVM/jerboa/tree/main/docs/releases/v0.1.0
