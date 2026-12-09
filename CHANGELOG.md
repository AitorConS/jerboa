# Changelog

What changed in each version of Jerboa (the `jerboa` CLI, the `jerboad` daemon
and the Linux kernel toolset they ship with), written for people who use it.

The format follows
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). Each version
leads with the changes that can affect an existing setup and what to do about
them. Numbers such as (#275) are pull requests of
[AitorConS/jerboa](https://github.com/AitorConS/jerboa/pulls?q=is%3Apr+is%3Amerged).
Dates are the UTC day a version was published.

Which versions exist, and where:

- **Versions after 0.51.0** are published on the signed stable channel,
  `https://releases.jerboa.dev`. They have no git tag and no GitHub release.
  From 0.54.3 on, [`docs/releases/`](docs/releases/) holds the validation
  evidence of each one.
- **0.1.1 to 0.51.0** are the GitHub releases and tags of the same number.
  Their entries were reconstructed from the commits between tags, because
  those releases carry no notes. Until 0.47.0 the commands were called `uni`
  and `unid`.
- Version numbers skip wherever a number was assigned but never published.

## [Unreleased]

### Changed

- **Spark is the only hypervisor, on Linux too.** On Linux `jerboad`
  starts every VM with Spark on KVM and the Rust kernel, and runs as an
  ordinary user: it needs `/dev/kvm` (the `kvm` group), not root or
  `CAP_NET_ADMIN`. Guest networks on Linux are the daemon's own switch, as
  on macOS: no bridges, tap devices or nftables tables, and ports are
  published by the daemon. `jerboad` finds Spark
  with `--spark-bin` (default: `spark` on PATH, else beside `jerboad`), and
  `scripts/spark.sh` fetches the release `spark.lock` pins, checking its
  digest and provenance. Snapshots of Rust-kernel VMs are refused for now,
  so Linux has none until Spark supports them.

- **The Linux installer sets up Spark.** `install.sh` needs `/dev/kvm` and
  installs Spark, the Rust kernel and `burrow` in
  `/usr/local/libexec/jerboa`, each checked against the SHA-256 the
  installer pins, beside `jerboa` and `jerboad`. The `jerboad` service runs
  as the `jerboa` user in the `kvm` group with `CAP_NET_BIND_SERVICE` only,
  and the installer no longer adds QEMU, nftables or iptables. The
  `HYPERVISOR`, `FIRECRACKER_VERSION`, `FIRECRACKER_SHA256` and `FC_ARCH`
  variables are gone, and so is the `hypervisor` input of the
  `setup-jerboa` action.

### Removed

- **QEMU and Firecracker.** `jerboad --hypervisor`, `--qemu`, `--fc-bin`,
  `--fc-kernel`, `--fc-metrics-dir` and `--port-publish`, `jerboa daemon
  --hypervisor` and the `hypervisor` key of `jerboa config` are gone, with
  the nftables guard and kernel NAT they needed on Linux. There is no
  upgrade path from a QEMU or Firecracker setup: Jerboa restarts at 0.1.0.
  Without QEMU, macOS on Intel and x86 emulation on Apple Silicon
  (`jerboa run --emulate-x86`) are no longer supported: Spark runs on Apple
  Silicon only, and only images of the host's architecture.
- **WSL2.** Windows runs `jerboad` natively only: the WSL2 distro,
  `jerboa daemon install`, `reinstall` and `uninstall`, and the
  `daemon.backend` key of `jerboa config` are gone. A configuration file
  that still sets `daemon.backend` is read without it.
- **The C kernel.** Images, volumes and recipes are for the Rust kernel
  only, on every platform. `jerboa build --kernel` and `--layout`,
  `jerboad --tools-dir` and `--spark-kernel`, and `jerboa kernel` are gone,
  and `~/.jerboa/tools` is no longer read or written. An image of the C
  kernel (manifest schema 1) is no longer listed and is refused with a
  message to rebuild or remove it; its disk stays until `jerboa rmi`, and
  `jerboad` names such images in a warning when it starts and `jerboa
  system check` reports each one. `jerboa pull` refuses a C-kernel recipe. Volumes are Burrow only: TFS
  volumes and `jerboa volume convert` are gone. The kernel source moved out
  of this repository; `rust-kernel.lock` at the root pins the Rust kernel.

### Added

- **Push and pull images of the Rust kernel.** A build with `--kernel
  jerboa` now records a recipe, so `jerboa push` publishes the image and
  `jerboa pull` brings it back as an image of the Rust kernel, ready to run.
  The recipe carries the disk in chunks of 1 MiB (toolset `jerboa-disk/1`):
  only chunks with data are uploaded, each once, and a pull writes them in
  place and checks the disk against its digest without running any tool.
  The registry takes them as it is. Images of the Rust kernel built before
  this change have no recipe: rebuild them to push them. Older clients
  refuse these recipes. See `docs/registry.md`.

- **Jerboa on Windows without WSL2 (preview).** `jerboad.exe` runs as a
  process of the user and starts each VM with Spark on the Windows
  Hypervisor Platform; no administrator is needed once that Windows feature
  is on. `jerboa daemon start|stop|restart|status|logs` manage it, and the
  first command that needs it starts it. It runs images of the Rust kernel
  (`jerboa build` defaults to `--kernel jerboa` there; an image of the C
  kernel is refused with the command that rebuilds it) with environment,
  published ports, volumes, logs and `stop` as SIGTERM. Jerboa networks go
  through Spark's relay to the daemon's switch. `jerboa
  doctor` says when the Windows feature is missing and how to turn it on.
  See `docs/windows.md`.

- **Images for the new Rust kernel, on Spark (preview).** `jerboa build
  --kernel jerboa` makes an image for Jerboa's new kernel with `burrow mkfs`;
  its manifest says so (`schemaVersion` 2, `"kernel": "jerboa"`), and on macOS
  `jerboa run` boots that kernel for it on Spark, with environment, published
  ports and a clean stop. `jerboad` takes the kernel with `--jerboa-kernel`
  and the tool with `--burrow` (default: `burrow` on PATH). Images built
  without `--kernel` are unchanged, and every existing image keeps booting the
  C kernel. Snapshots refuse these images with a reason for now. Older
  daemons do not read schema version 2.

- **A pinned release of the Rust kernel.** `rust-kernel.lock` names
  the release of `AitorConS/jerboa-kernel` this version runs (0.1.0) and the
  SHA-256 of every file taken from it; `scripts/rust-kernel.sh DIR` fetches
  the kernels and `burrow`, refuses any other bytes and, with `gh` and a
  token, checks that the kernel repository's release workflow built them.
  CI boots that kernel under `jerboad` on Spark on every change. The C
  kernel and its build are unchanged.

- **VMs of the Rust kernel give back the memory they free, on macOS too.**
  The kernel reports free blocks of 2 MiB and more to Spark through a
  virtio-balloon about two seconds after they are freed, and Spark returns
  them to macOS; `jerboad --memory-reclaim=false` turns it off. It needs a
  Spark that lists `memory_reclaim` in `spark --capabilities`; with an older
  one the VM boots without it. VMs of the C kernel on Spark are unchanged.

- **Volumes for images of the Rust kernel, and `jerboa volume convert`.**
  `jerboa run -v` formats a new volume with Burrow, the new kernel's file
  system, the first time an image built with `--kernel jerboa` mounts it,
  and mounts a Burrow volume as it is. A volume of the C kernel's file
  system is refused for these images with the way across: `jerboa volume
  convert NAME` copies it into Burrow, verifies the copy and keeps the TFS
  disk beside it (`disk-tfs.img`) until the volume is removed. Volumes of
  images for the C kernel are unchanged.

- **`jerboa build --kernel jerboa` warns of the system calls the program
  makes that the new kernel does not have.** `burrow` reads them from the
  program's code (including Go's, stripped or not), and the CLI prints
  them as `warning:` lines; the image is built all the same. Calls the
  kernel lacks by design (those Go's `os/exec` links) or that programs do
  without are not warned of. A failure of `burrow` now says why instead
  of only its exit status.

### Fixed

- **A VM of the Rust kernel on a Jerboa network on macOS can resolve names.**
  Spark tells that kernel to ask the network's gateway for names, and the
  daemon answered only at its own resolver address, so lookups of other VMs
  and of public hosts timed out. The daemon now answers at the gateway too.
- **A VM that was booting when the daemon was killed no longer leaves its
  Spark process running.** The daemon recorded the process only once the VM
  was ready, so a daemon killed during the boot came back with no record of
  it, and the process outlived the VM. It is now recorded as soon as it is
  launched, and the restarted daemon adopts it like any other running VM.

## [0.64.0] - 2026-12-04

Kernel toolset 0.2.6.

### Added

- **The kernel's third-party license texts ship with it.** The macOS
  distribution (`tools/THIRD_PARTY_LICENSES`, also inside Jerboa Desktop) and
  the Windows (WSL) root filesystem (`/root/.jerboa/tools/THIRD_PARTY_LICENSES`)
  now carry the licenses of lwIP, ACPICA, Mbed TLS and the FreeBSD-derived code
  in the kernel, and `NOTICE` describes the kernel as a modified fork of Nanos.
  (#362)

- **The Windows (WSL) root filesystem carries the licenses of what it ships.**
  Each Ubuntu package's `/usr/share/doc/<package>/copyright` (QEMU, iptables,
  nftables and the rest) is no longer deleted, and Firecracker's and Jerboa's
  license and notice files are in `/usr/local/share/doc/firecracker/` and
  `/usr/local/share/doc/jerboa/`. (#364)

- **The license texts of the Go modules in `jerboa` and `jerboad` ship with
  them.** `THIRD_PARTY_LICENSES-go.txt` (gRPC, OpenTelemetry, sigstore, gVisor
  and the rest, plus the Go runtime) is in the macOS distribution, in
  `/usr/local/share/doc/jerboa/` of the Windows (WSL) root filesystem, next to
  `jerboa.exe` in Jerboa Desktop, and is published with `LICENSE` and `NOTICE`
  at `https://releases.jerboa.dev/releases/<version>/` for the Linux and
  Windows downloads. (#367)

- **Linux installs carry the license texts too.** `install.sh` installs
  `LICENSE`, `NOTICE` and `THIRD_PARTY_LICENSES-go.txt` in
  `/usr/local/share/doc/jerboa`, each checked against the release's signed
  inventory, and when Jerboa downloads the kernel files it puts the kernel's
  third-party license texts next to them as `THIRD_PARTY_LICENSES`. An installed
  toolset gets them at its next `jerboa kernel update`. (#370)

- **`jerboa compose ls`** lists every stack the daemon keeps, by compose file,
  with how many of its services are running. (#360)

- **`jerboa config` manages every setting of `~/.jerboa/config.toml`**, not
  only `hypervisor`: `daemon.endpoint`, `daemon.token`,
  `daemon.jerboad_path`, `daemon.metrics_addr`, `daemon.ui_addr`,
  `daemon.trace_addr`, `daemon.log_format` and
  `daemon.observability_token`, each checked before it is written. New
  `jerboa config unset <key>` and `jerboa config list`. The tokens are read
  from standard input (`jerboa config set daemon.token -`) and shown masked.
  `jerboa config get daemon.token` now prints the masked token instead of
  failing with an unknown key. (#354)

- **`jerboa snapshot` works on Linux with Firecracker**, with the same
  commands, store, quotas and crash recovery as on macOS: `jerboa snapshot
  create web warm` pauses a VM on a named network, captures its memory,
  device state and root disk, and resumes it; `jerboa snapshot restore web
  warm` resumes the stopped VM in place, with its IP, name and published
  ports. A snapshot restores only on the Firecracker version, CPU and host
  kernel series it was taken on, and the error says which differs. VMs with
  volumes or with huge-page memory are refused. Snapshots are stored in
  `~/.jerboa/snapshots` of the user `jerboad` runs as. (#357)

- **The guest kernel reports the memory it frees to the hypervisor** through
  virtio-balloon free page reporting. Whenever a balloon device offers the
  feature, the kernel negotiates it and, a few seconds after memory is freed,
  hands free 2 MiB pages to the device, which can release them on the host.
  Low-memory guests, whose largest kernel page is 1 MiB, do not negotiate it.
  This is the kernel side of returning freed memory to the host: VMs that
  `jerboad` runs only get such a device with #359. For kernel development,
  `make run ENABLE_BALLOON=1` now starts QEMU's balloon with
  `free-page-reporting=on,vectors=5`; without `vectors=5` the device never
  attached, because QEMU gives it fewer interrupt vectors than the kernel
  needs. (#358)

- **Memory a guest frees goes back to the host** on Linux, with Firecracker
  and QEMU. A VM used to keep the host memory of its peak use for its whole
  life. Now the guest kernel reports free 2 MiB pages through a virtio-balloon
  device and the hypervisor releases them, so `jerboa stats` shows the memory
  going down a few seconds after the program frees it. It is on by default.
  `jerboad --memory-reclaim=false` turns it off. The guest kernel has to
  support it. Firecracker boots the daemon's kernel, so its VMs get it with
  this release's kernel toolset. An image that carries its own kernel
  (standard layout, run by QEMU) gets it when rebuilt with that toolset. An
  older kernel leaves the device unused, and its VM keeps its peak memory as
  before. A QEMU whose balloon device lacks free page reporting or the
  `vectors` property gets no balloon device: the daemon logs a warning and
  its VMs keep their peak memory. (#359)

### Changed

- **The daemon now runs compose stacks and keeps their state**, instead of
  the CLI. `compose up` sends the compose file to `jerboad`, which creates the
  volumes and networks, starts the services and records each step under its
  own `~/.jerboa/compose-projects`; `down`, `ps` and `logs` ask it. Any client
  now sees the same stacks, including the CLI on the Windows side of a WSL
  daemon. A stack the previous version brought up is handed to the daemon by
  the first compose command for its file; nothing has to be restarted. The
  CLI then keeps the file in `~/.jerboa/compose` as a copy of the daemon's
  project, brought up to date by every compose command, so that after a
  downgrade the previous version still manages the stack, and what it does to
  the stack is handed back to the daemon after the next upgrade. Upgrade the
  CLI and the daemon together: a daemon older than the CLI is reported, and
  the state is kept. `compose down` of a stack that is not up still does
  nothing, but now needs the daemon to say so. (#360)

- **`jerboad` refuses an ELF binary given as an image file**, from any
  client: Jerboa Desktop and other API clients now get the error `jerboa run`
  already gave, which says to build the binary with `jerboa build` first.
  (#353)

- **UDP ports published on all interfaces are reachable from other hosts with
  `jerboad --port-publish auto` or `nat`**, as TCP ports already were: the
  userspace proxy now serves the clients kernel NAT does not translate. To
  keep a UDP port local, publish it on a loopback address
  (`-p 127.0.0.1:5353:53/udp`). (#349)

- **`jerboa run --network none`** runs a VM with no network, as in Docker,
  even when its image has `[run] ports`: they are not published, and the run
  prints a notice saying so. Linux and Windows only. `none` is now reserved:
  `jerboa network create none` is refused; a network called `none` made by
  an earlier version can no longer be joined by name, so remove it and
  create it under another name. (#351)

- **`jerboa run -p 8080:80 app` works on Linux and Windows without
  `--network`**, as `docker run -p` does. A VM that publishes ports, with
  `-p` or with ports baked into its image, and names no network joins the
  `default` network, which the daemon creates the first time it is needed
  with a free subnet. Images with `[run] ports` used to run without a
  network and leave their ports unpublished; they now publish them, so on a
  host without nftables such a run fails with the `guest network isolation
  is not available` error until nftables is installed. VMs that publish no
  ports still get no network. `jerboa network rm default` removes the
  network like any other, `--network default` creates it when it does not
  exist yet, and a run that creates it and then fails removes it again.
  (#351)

- **On Linux, `jerboad` names the process holding the guest DNS address**
  when it cannot bind `10.53.0.53:53` (`held_by` in its error line, for
  example a second `jerboad`). It then runs without guest DNS, as before:
  stop that process and restart the daemon. (#373)

- **Random writes into large sparse files allocate storage in 1 MiB
  windows.** Once a file has 1024 extents, a write into one of its holes
  allocates the aligned 1 MiB around it (within the hole and the file
  length); the rest of the window reads as zeros and later writes there reuse
  it. Such a file can take up to 1 MiB of the volume, and report that much
  in `st_blocks`, for each MiB it was written in, even where only one block
  was. Files with fewer extents, appends and preallocated files are mapped
  as before.

### Removed

- **Cluster membership is removed.** `jerboa node ls`, the `jerboad` flags
  `--cluster-addr`, `--cluster-token-file`, `--cluster-token`,
  `--insecure-cluster` and `--join`, the `JERBOA_CLUSTER_TOKEN` variable, the
  `Node.List` RPC and the agent's `GET /v1/nodes` are gone. It only gossiped
  membership between daemons; nothing scheduled VMs across them. A daemon
  started with one of those flags now refuses to start and says cluster
  support was removed: drop the flags from its command line or service unit.
  Single-node daemons are unaffected. (#368)

### Fixed

- **UDP port mappings work on Windows (WSL2), with `jerboad --port-publish
  proxy`, and wherever kernel NAT is unavailable.** The userspace proxy used
  to skip them with the warning `UDP needs kernel NAT`, so `-p 53:53/udp`
  published nothing. It now forwards datagrams per client address, ending a
  flow after 90 seconds without traffic and serving at most 1024 clients per
  VM at a time. (#349)

- **A Firecracker VM run with `--attach --rm` is removed when it is
  stopped** after its attached `jerboa run` was killed. The removal could
  find the VM still owned by the stop and give up, leaving it listed as
  `stopped` until removed by hand. It is now tried again once the stop
  has finished. (#377)

- **Removing a Firecracker VM never removes its automatic restart instead.**
  A restart replaces a crashed VM with a new one that keeps its name. A
  removal running at that moment, such as the cleanup of a `--rm` VM, looked
  the VM up again by ID and could land on the replacement and delete it once
  stopped. Removal now acts only on the VM it checked.

- **A guest no longer halts with `assertion remain-- > 0 failed` when the
  host is busy.** A CPU waiting to resume a kernel context gave up after a
  fixed number of spins, under a second, while the vCPU holding it could be
  descheduled by the host for longer. It now waits up to 30 seconds, then
  halts naming the context and the CPU that still holds it.

- **A malformed entry in an image's `[run] ports` is reported**: the daemon
  logs a warning naming the image and the entry, and publishes the other
  entries, instead of silently publishing none of them. (#351)

- **`jerboa version` shows the kernel the daemon boots** instead of
  `kernel: (unknown)` on Windows, where the toolset lives inside the WSL2
  distro, and with Jerboa Desktop for macOS, which bundles its own. It also
  shows the daemon's version when one is running, never starts one, and
  gives up on the latest-release lookup after 5 seconds instead of 15 on a
  machine that is offline. The Windows distro now carries the kernel version
  marker; an older daemon or distro still shows the local toolset's version,
  or `(unknown)`. (#352)

- **A compose service's VM is no longer lost after `jerboa stop` and
  `jerboa start`.** `start` boots a stopped VM as a new one with a new ID,
  and the stack kept the old ID: `compose ps` showed the service as unknown
  and `compose down` left the VM running. The daemon now records the new VM,
  and `compose down` also takes away any VM it started for the stack but had
  not recorded. A VM left behind this way by an earlier version is not
  found; stop and remove it with `jerboa stop` and `jerboa rm`. (#353)

- **`fsync()` and `sync()` no longer fail with an I/O error when the guest is
  short of memory.** Writing back a file with many small dirty ranges needed
  one large allocation, which fails once memory is short or fragmented, and
  a sync that ran out of memory failed (`EIO`) instead of freeing some; data
  publication that ran out of memory even made every later sync of the
  volume fail. Writeback now takes the ranges a page at a time, a sync that
  runs out of memory reclaims some (writing back dirty data if needed) and
  tries again, reclaiming twice as much each time so that memory fragmented
  by the page cache yields whole blocks, and publication retries in the next
  cycle. Memory freed by that writeback is now also returned to the
  allocation that waited for it, and a retried `fsync()` also writes the
  file metadata the failed attempt skipped. (#374)

- **Concurrent appends no longer crash the guest once the page cache fills
  memory.** The log kept the lengths of its staged records in one buffer
  that needed megabytes of contiguous memory while a flush or compaction was
  in flight; it now lives in virtual memory like the records. That memory
  is also given back when its buffers are freed, which it never was. (#374)

- **A guest whose memory the page cache has filled no longer halts when the
  kernel needs more memory.** The memory kept back for the kernel's own
  allocations counted free bytes, which the page cache and programs leave
  scattered in 4 KiB pages, while the kernel grows by 2 MiB blocks: with
  megabytes free a table could not grow and the guest stopped with
  `resize_table: allocate fail`. The reserve is now kept in whole blocks,
  and a table that cannot grow keeps working with the buckets it has. (#374)

- **Random 4 KiB writes into sparse files no longer crash the guest.** fio
  `--rw=randwrite --fallocate=none` over 4 GiB of files gave every write an
  extent of its own; a few hundred thousand of them exhausted the kernel's
  memory and the guest failed. The windows above bound the extents to about
  one per MiB written.

- **Data written just before a guest exits, or before `sync()`, is on disk
  when it returns.** The shutdown sync and `sync()` waited only for the
  writes already in flight, while a file with many small dirty ranges (random
  writes) is written back in several rounds: the guest could power off before
  the later rounds, and the blocks at the end of such files read back as zeros
  after the next boot. They now wait for all of it.

- **A guest whose kernel fails now stops instead of hanging.** After a fatal
  kernel error (an assertion, or memory running out) the kernel no longer
  tries to sync its volumes, which could wait forever on a lock the failing
  code held or fail again in a loop; it saves its log and exits with a
  failure, and the volumes recover on the next boot as after a power loss.
  Data the application had not synced is lost, as it already was when the
  guest hung. Running out of room to track written blocks now fails the write
  instead of the kernel. The shutdown handlers (syslog and trace log flush,
  core dumps, statistics) are skipped after such an error, and the log save
  is given 10 seconds before the guest exits without it.

- **`fsync()` no longer waits forever after a write fails inside the
  filesystem.** When the filesystem could not prepare a write (no memory for
  its bookkeeping, or damaged extent metadata), the write's completion was
  never delivered: the page cache kept waiting and `fsync()`, `sync()` and the
  guest's exit hung. The failure now reaches `fsync()` as `EIO`, and a later
  write of the same data succeeds.

- **`install.sh --uninstall` on Linux removes the `jerboa_guard` nftables
  tables** (`inet` and `bridge`). They used to stay loaded until the next
  firewall reload or reboot. They are left in place, with a note, while a
  `jerboad` is still running. (#343)

- **A program killed by a signal no longer crashes the kernel while the VM
  shuts down.** When a signal's default action ended a program (for example
  `SIGTERM`, `SIGUSR1` or `SIGPIPE` without a handler), a disk read finishing
  during shutdown could stop the VM with `assertion !ctx->fault_handler
  failed` instead of the signal's exit code, possibly before data was synced.
  (#372)

### Security

- **Closing a UDP socket while datagrams for it arrive no longer crashes a
  guest with more than one vCPU.** The kernel could use the socket after
  freeing it; any program that closes UDP sockets that receive traffic,
  such as a DNS client closing its socket after each query, could hit it,
  and a remote sender could make it likelier. Images pick this up with the
  next kernel toolset. (#365)

- **The kernel takes nine fixes from upstream Nanos.** A guest program could
  crash the kernel with a deep chain of symbolic links: a path now follows at
  most 40 links in total, nested ones included, as on Linux (it was 9 in a
  row, with no bound on nesting), and more fail with `ELOOP`. A file deleted
  while its pages were being unmapped could be freed too early. `PROT_NONE`
  memory is now really inaccessible, `utime*()` and `setxattr()` fail with
  `EROFS` on a read-only root, lwIP no longer zeroes a failed allocation, and
  on x86 the relocated `.got` is read-only after boot. Images pick these up
  with the next kernel toolset. (#363)

## [0.63.0] - 2026-11-22

### Added

- **`jerboa run` pulls an image it does not have**, as `docker run` does:
  `jerboa run jerboa/traefik` on a machine without the image pulls it first,
  with the same signature check and output as `jerboa pull`, then runs it.
  `--pull always` pulls the tag again before every run, and `--pull never`
  runs only an image the daemon already stores (the old behaviour). A local
  name that is not a registry reference, such as `web:latest`, is never
  pulled: the error says to build it. (#332)

### Changed

- **The macOS VMM is now called Spark** and lives at
  [AitorConS/Spark](https://github.com/AitorConS/Spark), formerly
  `AitorConS/firecracker-macos`. Source builds and scripts expect a sibling
  `Spark` checkout: rename an existing `firecracker-macos` directory. (#333)
- **On macOS the microVM engine is `spark` everywhere you see it**: in
  `jerboa config set hypervisor spark`, `jerboa daemon start --hypervisor
  spark`, `jerboa daemon status`, `jerboa doctor`, errors and logs. The
  bundled executable is `bin/spark`, the daemon flags are `--spark-bin`,
  `--spark-kernel` and `--spark-security`, and the environment variables
  `JERBOA_SPARK_BIN` and `JERBOA_SPARK_SECURITY`. Nothing needs changing:
  `hypervisor = "firecracker"` in an existing config, the `--fc-*` flags and
  the `JERBOA_FIRECRACKER_*` variables are still accepted. The macOS
  installer package is now `dev.jerboa.spark`; `install.sh --uninstall`
  forgets both it and the old `dev.jerboa.firecracker`. Linux and Windows
  keep Firecracker and its names. (#335)
- **`jerboa pull` shows each step on its own line**, with a spinner on a
  terminal: resolving the tag, checking its signatures (who signed it, in one
  line, such as `AitorConS/jerboa-images (publish.yml on main)`, then what
  was signed, the commit and the run), and downloading, with the time it
  took. The image and its full digest come last, on
  `Pulled <image> (<platform>)` and `Digest: sha256:…` lines; the digest was
  previously a line of its own. `jerboa registry verify` still prints every
  attestation in full. (#332)
- **A command given the wrong number of arguments says which ones it got**
  and the likely cause: an argument that is only whitespace (a space after
  the `\` that was meant to continue the line), an empty one (an unset
  variable), or a second value for a flag; then the command's usage line.
  (#332)

## [0.62.0] - 2026-11-22

Kernel toolset 0.2.5. Validation evidence:
[docs/releases/v0.62.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.62.0).

### Added

- **`jerboa registry repo edit --categories`** files a repository under up to
  three of the hub's categories (`--categories databases,monitoring`), so CI
  can set them along with the description and README. The list replaces the
  current one; `--categories ""` clears it.

### Fixed

- **A guest no longer crashes when several files grow at the same time.**
  Applications that append to more than one file at once in small writes
  (parallel downloads, log shippers, databases writing several files) gave
  each write a storage extent of its own, because the files took turns
  allocating the next free block. After roughly 600 MiB of such writes the
  guest kernel ran out of room for its bookkeeping and halted with
  `frame ... already full` (the VM then hung) or a failed `vector_push`
  assertion. A new extent that continues a file now reserves room to grow in
  place, up to 1 MiB, so four parallel writers of 1 GiB each finish in
  seconds. Unused room stays allocated to the file, at most 1 MiB per file.
  Random writes into sparse files are not affected by this change and can
  still exhaust the guest kernel's memory when they create several hundred
  thousand extents; preallocated files (`fallocate`) avoid that.
- `jerboa run --rm` left the VM behind, still holding its volumes, when the
  VMM failed during start (for example a missing library): the cleanup tried
  to remove the VM before it had stopped, and `jerboa volume rm` then failed
  with `volume is referenced by VM`. The failed VM is now removed.

## [0.61.0] - 2026-11-20

### Changed

- **On Linux, a VM on a network no longer starts without the guest network
  guard.** Hosts without `nft` (the `nftables` package) used to log a warning
  at daemon start and run guests with no isolation at all; `jerboa run` now
  fails with `guest network isolation is not available` instead. Install it
  with `sudo apt-get install nftables` (running the installer again does it
  too) and run the VM again: no daemon restart is needed. `jerboa doctor`
  shows the state under `network isolation`. To keep running guests without
  isolation, set `JERBOA_ALLOW_UNGUARDED_NETWORK=1` for the daemon
  (`sudo systemctl edit jerboad`, then `Environment=...` under `[Service]`).
  VMs that are already running keep running. The installer and the WSL2
  distro now install `nftables`. Inside WSL2, whose kernel has no nftables
  bridge family, the guard is loaded without its per-guest address binding
  and is not enforced.
- **On Linux, guests no longer reach the host or private networks.** By
  default a guest reaches the host only for guest DNS and with replies to
  connections the host opened (published ports, health checks), and opens no
  connection to private, shared or link-local addresses outside its own
  network (the LAN, VPNs, Docker networks, `169.254.169.254`), as on macOS.
  Guests on the same network, the internet and published ports work as
  before. A guest that used a service on the host or the LAN needs
  `JERBOA_GUEST_HOST_ACCESS=1` for the daemon
  (`sudo systemctl edit jerboad`, then `Environment=...` under `[Service]`,
  then `sudo systemctl restart jerboad`). The rules apply when the daemon
  starts with the new version.
- **Each project's confined build steps get tool caches of their own.** The
  npm, pip, Go and cargo caches under `<user cache dir>/jerboa/build-sandbox/`
  are now kept per project, so the first build of each project after
  upgrading downloads its dependencies again. A project created where a
  removed one was gets fresh caches, and caches not used for 30 days are
  removed by the next build, the old shared ones (`npm`, `node-gyp`, `pip`,
  `go-build`, `go-mod`, `cargo`, `xdg` directly under `build-sandbox/`)
  included.
- **Pulls have limits.** A pulled image may list at most 100000 files, adding
  up to at most 64 GiB, with a disk, and a VM disk it asks for, of at most
  64 GiB. Raise them with `JERBOA_PULL_MAX_BLOBS`, `JERBOA_PULL_MAX_BYTES`
  and `JERBOA_PULL_MAX_DISK_SIZE` in the daemon's environment. A pull whose
  files and disk do not fit in the free space now fails before downloading.
- **Build steps no longer get well-known tokens from the environment nor
  read the GitHub CLI's login.** `GITHUB_TOKEN`, `GH_TOKEN`, the AWS, Google
  Cloud and Azure credentials, `VAULT_TOKEN`, `CLOUDFLARE_API_TOKEN`,
  `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` and every `JERBOA_*TOKEN*` or
  `JERBOA_*SECRET*` variable are removed from the environment of `[build]
  run` commands and the language tools, and confined steps cannot read
  `~/.config/gh`, `~/.config/hub`, `~/.vault-token`, `~/.terraform.d` or
  `~/.pypirc`. A build that used one of these to fetch private dependencies
  passes the token under the name its package manager reads instead, for
  example `NODE_AUTH_TOKEN="$GITHUB_TOKEN" jerboa build .`, and fetches
  private git dependencies over SSH or with `~/.git-credentials` rather than
  through `gh auth git-credential`. The full list is in the CLI reference
  under `jerboa build`.

### Security

- The registry part of an image reference is now checked and read in one
  spelling. `registry.jerboa.dev:443/jerboa/web`, `REGISTRY.JERBOA.DEV/...`
  and `registry.jerboa.dev./...` reached the official registry without the
  rule that `jerboa/` images must be signed by the official workflow, and with
  a signer remembered apart from the one of `jerboa/web`. They are now the
  same reference as `jerboa/web`. A registry containing `@`, as in
  `registry.jerboa.dev@other.example/jerboa/web@sha256:…`, connected to
  `other.example` while the image was listed under a name starting with
  `registry.jerboa.dev`; such a reference is refused with `invalid registry
  (want host[:port])`.
- **`jerboad` refuses a cluster token shorter than 32 characters, and an
  observability token shorter than 32 characters when `--metrics-addr` or
  `--ui-addr` is off loopback.** A daemon configured with one stops at start
  and says so. Generate a token with `openssl rand -hex 32`, put it in the
  `--cluster-token-file` of every node (or `JERBOA_CLUSTER_TOKEN`) or in
  `--observability-token-file` / `JERBOA_OBSERVABILITY_TOKEN` (for a daemon
  that `jerboa daemon start` runs, `observability_token` in
  `~/.jerboa/config.toml`), and update your Prometheus scrape configuration.
  Wrong tokens are now limited too: an address that sends 10 wrong tokens to
  `/metrics`, the dashboard (sign-in form included) or cluster gossip gets
  `429` until it slows down to one try a second; IPv6 addresses count by
  their /56.
- The dashboard's sign-in cookie is bound to the address the browser signed
  in from (every loopback address counts as one), so a guest's web app that
  received the cookie on a published port cannot replay it. The dashboard and
  its `/ui/api/` routes refuse requests from inside a jerboa network's subnet
  with 403. A browser whose address changes is asked to sign in again.
- A cluster node no longer takes another node's claim that a member is dead.
  One false claim used to keep a live member dead for good, and a member
  declared dead after a network split never came back. Each node now declares
  death from its own timers, and a dead member comes back when it gossips
  again or a peer relays newer news of it.
- The daemon no longer answers the `Network.AllocateIP` and
  `Network.ReleaseIP` API methods. No jerboa client used them, and they let
  any API client give back an address a VM still held, so the next VM could
  be handed the same address. Addresses are leased and released only by
  running and removing VMs.
- Build and volume-seed contexts are limited to 1,000,000 entries, and every
  entry counts 512 bytes toward the 4 GiB size limit. Directories, empty files
  and links used to cost nothing, so a client could send them without end.
- Idle connections can no longer lock other clients out of the daemon. Every
  Windows program reaches the WSL daemon from one address, which had 8
  handshake slots, so any local process holding 8 idle connections made
  `jerboa` and Jerboa Desktop fail with `daemon busy`. A new connection from a
  peer whose slots are full now closes that peer's oldest pending connection
  instead, and `jerboa` retries a `daemon busy` answer a few times before
  reporting it.
- On Linux, guests were attached to their network with no isolation when
  `nft` was missing, as it was on hosts set up by the installer and in the
  WSL2 distro: a guest could send with another guest's MAC or IP address and
  reach guests of other Jerboa networks, and other hosts could route to
  guests directly. The guard is now required (see Changed above), and
  `nftables` is installed with Jerboa.
- On Linux, a guest could connect to every host service not bound to
  loopback (the daemon API inside WSL2, the dashboard, databases), to the
  LAN and to cloud metadata endpoints, and could fill the daemon's
  pre-authentication connection slots. The guard now drops new connections
  from guests to the host, other than guest DNS, and to non-public
  addresses outside their network.
- `install.sh --version X.Y.Z` now refuses a release manifest that is not
  signed for the stable channel, as it already did without `--version`.
  Release candidates are signed with the same key for their own channel, so
  a candidate's manifest could be served as that version's release manifest.
  Every published release manifest says stable: nothing changes for a real
  release.
- Released `jerboa` and `jerboad` for Linux and Windows are built with
  `-trimpath`, like `make build` and the macOS builds: they no longer carry
  the build machine's file paths.
- QEMU, Firecracker and `mkfs` now start with a minimal environment
  (`PATH`, `HOME`, `USER`, `LOGNAME`, `TMPDIR`, `TMP`, `TEMP`, `LANG`,
  `LANGUAGE`, `LC_*`, `TZ`) instead of the daemon's whole environment, which
  held `JERBOA_AUTH_TOKEN` and, when set, the observability and cluster
  tokens: a guest that took over its VMM, or a package that took over `mkfs`,
  could read them. If you set a variable in the daemon's environment for QEMU
  or Firecracker to use, it no longer reaches them. The daemon's other
  programs (`ip`, `nft`, `iptables`, `sysctl`) no longer get Jerboa's tokens,
  and on Linux `mkfs` no longer keeps the daemon's network capabilities.
- With the QEMU hypervisor (Linux, and macOS with `hypervisor qemu`), the
  environment variables given with `-e`, often secrets, were on QEMU's
  command line, where any local user could read them with `ps`. QEMU now
  reads them from a file only the daemon's user can read, deleted when the
  VM exits. The guest sees the same variables as before.
- One project's build scripts could alter the Go modules or cargo crates that
  the confined build steps of every other project read from the shared tool
  cache, and so change what a later build of another project compiled. The
  caches are now per project.
- A build step, or a process it left running, could replace a project file
  after the build had checked it, for example with a link to
  `~/.jerboa/credentials.json`, and the build then packed that file into the
  image. Project files and build outputs are now streamed only if they are
  still the files that were checked, without following a link put in their
  place, and confined steps run in their own process group, which is killed
  when the step ends.
- A registry could make a pull download and assemble without bound: nothing
  limited the number or size of a recipe's files or the size of its disk.
  These are now checked against the daemon's limits, and against the free
  space, before anything is downloaded.
- Build steps, which run the project's code with network access, received
  the caller's whole environment apart from Jerboa's own tokens, and could
  read the GitHub CLI's, Vault's and Terraform's tokens. Well-known secret
  variables are now removed and those files hidden.
- An ops package could keep a symlink that leads out of its directory: a
  link whose `..` followed a path the archive created as a link only later
  was checked as written. Such links are now refused, and after extraction
  every link is resolved again and removed if it leads outside the package
  or nowhere.
- A pulled image's run defaults (memory, CPUs, VM disk size) were handed to
  the hypervisor as the registry wrote them; QEMU took the memory string as
  is. They are now checked when the recipe is read and again when the image
  runs: a memory size from 1 MiB to 1 TiB, at most 256 CPUs, a VM disk of at
  most 16 TiB. The check covers local images too: `jerboa build` now refuses
  a `--memory`, `--cpus` or `[run]` value outside these before building (a
  memory in MiB, or with a k, m, g or t suffix such as `512M` or `2G`; not
  `2048MB` or `1.5G`), and an image built earlier with such a value must be
  rebuilt with a valid one to run.
- The CDN a registry names in its discovery document must be HTTPS, unless
  it is on loopback, as the registry's own host must; tags read from it are
  not covered by any digest. Registry reads whose body stops arriving for
  60 seconds fail and are retried instead of hanging the pull.
- `jerboa login --token-stdin` reads a personal access token from standard
  input. `--token <pat>`, which put the token in the process list and the
  shell history, still works but is deprecated and prints a warning.
- `jerboa pkg push` showed a package index's whole error answer, of any
  size and over several lines. It now shows at most 1 KiB of it, on one
  line, without control characters.

### Deprecated

- `jerboa login --token <pat>`: pipe the token to `jerboa login
  --token-stdin`, or set `JERBOA_REGISTRY_TOKEN`.

### Fixed

- A health check with a negative interval, sent to the daemon's API, stopped
  `jerboad`, and it stopped again at every start because it adopted the same
  VM. The CLI never sends one. The daemon now refuses an interval, timeout or
  retry count below zero (or above 24 hours, 1 hour and 1000), and uses the
  defaults for a VM already recorded with such a value.
- A package file rewritten twice within a few milliseconds to the same size
  could keep the digest of its first contents, so a build could miss the
  change. Digests are now remembered only for files left alone for at least
  100 ms.
- On Linux, `jerboa daemon logs` said there was no log yet and to run
  `jerboa daemon start`, which does not exist there. It now says the daemon
  is a systemd service and names `journalctl -u jerboad` (#306).
- On Windows, a `.wslconfig` that began with two byte-order marks gained
  another `[wsl2]` section on every install (#303).
- On macOS, `jerboa exec --signal SIGUSR1` (or `SIGUSR2`) sent the VMM
  SIGBUS (or SIGSYS) whenever it fell back to a host signal, because the
  daemon used the Linux numbers 10 and 12. It now uses the host's.

## [0.60.0] - 2026-11-18

### Changed

- **`jerboa build` no longer lets a project relax its own build sandbox.** A
  `unikernel.toml` that sets `[build] sandbox = false` or
  `[build] network = true` makes the build fail before it runs anything. Read
  the project's `[build] run` commands and, if you trust them, pass
  `--allow-unsandboxed` or `--allow-build-network`. `examples/nextapp` needs
  `--allow-build-network`. (#275)
- **Runtime names without a namespace resolve only in `eyberg`.** `node:20` or
  `python:3.12` used to fall through to another publisher's package when
  `eyberg` lacked that version or architecture. Name the namespace to use
  another one, for example `--pkg nanovms/node:20`. (#275)
- **Compose state moves to `~/.jerboa/compose/`.** It used to sit next to the
  compose file. A state file found there is taken over only if `compose up`
  wrote it for that project and you own it; otherwise the command stops and
  names the file. (#276)
- **A compose project still up from 0.55.1 or earlier is refused.** Its state
  names its network and volumes without the project prefix that `compose up`
  has given them since 0.56.0, which is what a foreign state file looks like:
  `compose ps`, `down` and `up` stop and name the file. Take such a project
  down before upgrading, or afterwards remove its VMs, volumes and network
  with `jerboa rm`, `jerboa volume rm` and `jerboa network rm` and delete the
  `.jerboa-compose-*.json` file next to the compose file.
- **Compose service names are restricted** to letters, digits and `_.-`, the
  rule networks and volumes already follow. Rename services that use anything
  else. (#276)
- **Guest console output is filtered.** `jerboa run --attach`, `jerboa logs`
  and `jerboa compose logs` remove terminal control sequences from what a
  guest prints. `--raw` prints it as is. (#276)
- **The dashboard asks you to sign in once more after upgrading.** Its cookie
  is now a 12-hour session and no longer holds the observability token. (#277)
- **A VM whose running state cannot be saved does not start.** On a disk too
  full to record it, `jerboa run` fails instead of starting a VM the daemon
  would lose track of after a restart. (#266, #272)
- **A second `jerboad` on the same socket refuses to start**
  (`a daemon is already listening on …`). It used to take the socket over and
  leave the first daemon running and unreachable. A path that is not a socket
  is no longer deleted. (#273)
- **Package and release metadata older than what was already accepted is
  refused**, also on a machine with no saved state: the signed package index
  carries a serial, and the stable manifest a minimum generation time. (#281)

### Added

- **`jerboa doctor`** checks this machine, the daemon and what the daemon
  stores, and prints the command that fixes each problem. It changes nothing
  and exits non-zero when it finds one. `--deep` re-hashes every image disk.
  (#262)
- **`jerboa system df`** shows the space taken by images, VMs, volumes,
  snapshots, the build cache and the kernel tools, and how much of it nothing
  uses. (#262)
- **`jerboa system prune`** removes what nothing refers to: unnamed image
  disks, names of missing disks, orphan boot disks, unused build cache and
  leftovers of interrupted operations. `--vms`, `--all` and `--volumes` add
  stopped VMs, unused images and unmounted volumes. It lists what it will
  remove and asks first; `--dry-run` only lists. (#262)
- **`install.sh --uninstall`** removes a Linux or macOS installation: the
  service, the programs, the `jerboa` user and **all Jerboa data** (images,
  VMs, volumes, snapshots, credentials and settings). `--keep-data` removes
  only the programs and the service. On macOS, data is left alone while Jerboa
  Desktop is installed, since it uses the same data. (#260)

### Fixed

- **State survives power cuts, full disks and damaged files.** State files are
  written atomically and flushed. A damaged file no longer takes more down
  with it: an unreadable network lease file kept the daemon from starting, a
  damaged `refs.json` made every image disappear, and a disk copy cut short
  was recorded as the image. Stores now rebuild what they can and verify a
  disk before trusting it. (#259, #261)
- `jerboa images` lists the remaining images when one image's directory was
  deleted by hand, and the daemon drops such entries at start. (#259)
- A pull re-fetches a blob that went bad on disk instead of failing every
  time. (#267)
- With the SQLite VM store, migrated VMs are saved, and a removed VM no longer
  comes back at each daemon start. A VM removed before this version comes back
  one last time. (#263, #265)
- A CLI command no longer hangs forever on a daemon that accepted the
  connection and stopped answering: it ends with a hint to restart the daemon.
  Connecting and the handshake are bounded to 15 seconds. (#264, #273)
- When the daemon refuses a build, a volume seed or a volume import, the CLI
  reports the daemon's reason instead of `broken pipe`. (#268)
- Names inside a network: an alias shared by several running VMs is answered
  with all their addresses instead of being forwarded to the external
  resolver; the last VM of a full network no longer gets the broadcast
  address; the gateway's address can no longer be handed out or reserved with
  `--ip`; DNS answers over 512 bytes carry the truncation flag. (#263, #271)
- Builds resolving the same package for the first time at once no longer fail,
  and a package archive cut between two entries is reported instead of
  extracting with files missing. (#274)
- A VM removed during its restart backoff is not recreated, a VM whose network
  was removed can be removed, and an attached VM is reaped whether or not
  anyone reads its console. (#263, #283)
- Sizes that overflowed silently in `volume create`, `--memory-max` and
  `--disk-bps` are rejected. `volume ls` no longer panics on a null entry, and
  `registry pat create` no longer reports success with an empty token. (#263)
- **A Firecracker VM started again after a daemon restart has its network.**
  On Linux the tap device of a VM that was running when the daemon stopped
  (a restart, an upgrade) stayed behind, and the VM started in its place
  failed to set its network up and ran unreachable, with only a warning in
  the daemon log. The tap is now taken over.
- `jerboa compose down` also removes the copy of a project's state that an
  interrupted takeover left next to the compose file, which brought the
  project back after it was taken down; and a compose state file that does
  not parse is named in the error.

- **On Linux, VMs that keep running across a daemon restart are fully taken
  back.** A Firecracker VM whose daemon was killed or restarted outside
  systemd was recorded as stopped while its VMM went on running, with its
  volume open and its boot disk deleted under it; it is now re-adopted like a
  QEMU VM, and `jerboa stop` and `jerboa rm` work on it.
  The published ports of a re-adopted VM, which refused connections after
  the restart, answer again. (#293)
- `jerboa compose down --volumes` removes the stack's volume also after a
  `down` without `--volumes` and a second `up`. The second `up` used to stop
  recording the volume it reused, and nothing in compose removed it again.
  (#293)
- `jerboa volume rm` removes a volume whose disk is gone, which `jerboa
  doctor` tells you to do; it used to fail with `volume stat`. It still
  refuses while a VM mounts the volume. (#293)
- A `jerboa volume rm` interrupted by a daemon crash no longer leaves a volume
  that is listed but has no disk: the volume is gone, and
  `jerboa system prune` removes what is left of its files. (#293)
- On macOS, VMs start when `~/.jerboa` is on a filesystem that does not report
  holes in files (HFS+, some network mounts). `jerboa run` used to fail with
  `diskclone: seek data: inappropriate ioctl for device`. (#293)
- On Linux, an empty `JERBOA_DNS_UPSTREAM` turns off forwarding of guest DNS
  questions, as it does on macOS. It used to be read as unset, and questions
  went to `1.1.1.1`. (#293)

### Security

- `jerboa sign` and `jerboa verify` accepted an empty digest from the daemon,
  so an image without a digest verified. A digest containing a path separator
  could make the signature store read or write outside its directory. (#263)
- Confined build steps cannot reach host IPC brokers, and a build fails if a
  step changed `unikernel.toml` or `.unignore`. (#275)
- Terminal control sequences are stripped from untrusted text the CLI prints,
  such as names and messages that come from a registry or a guest. (#276)
- Attestations are bound to the repository being pulled and to its source.
  (#281)
- Guest DNS and the macOS shared network have per-VM budgets, so one guest
  cannot hold every DNS worker, forwarder attempt or relay slot. (#279, #280)
- Cluster gossip replies are bounded, a peer cannot rewrite other members by
  claiming their ID, and the target policy is enforced when dialing. (#278)
- The SQLite VM store is readable by its owner only, the VM runtime directory
  is never replaced by one that failed its privacy check, and the daemon's
  secret file is not written to the working directory when `HOME` is unset.
  (#277, #283)

## [0.59.0] - 2026-11-13

Kernel toolset 0.2.4, unchanged. Validation evidence:
[docs/releases/v0.59.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.59.0).

### Changed

- **Firecracker is the default hypervisor wherever the machine can run it**,
  and QEMU otherwise: on Linux and inside WSL2 when KVM is available, the
  `firecracker` binary is installed and the daemon may create network devices;
  on Apple Silicon with macOS 26 or later. `jerboa daemon status` prints the
  hypervisor and what decided it. (#247, #249)
- **Existing installations keep QEMU until told otherwise.** Earlier releases
  wrote `hypervisor = "qemu"` into `~/.jerboa/config.toml`, which cannot be
  told apart from a choice. Run `jerboa config set hypervisor auto`, or answer
  the question Jerboa Desktop asks once. (#247)
- **Firecracker VMs on macOS reach the public Internet by default** (public
  IPv4 addresses and external names), as QEMU VMs do. The Mac itself and
  private, shared and link-local networks stay out of reach. To keep the old
  behavior, start the daemon with a policy file holding `{"version": 1}`:
  `JERBOA_FIRECRACKER_SECURITY=/path/policy.json jerboa daemon restart`. A
  policy you already use is unaffected. (#254)
- **Windows needs nested virtualization for Firecracker.** It is on by default
  on Windows 11; Jerboa Desktop and `jerboa daemon install` set it if it was
  turned off, and a running WSL2 VM keeps its setting until `wsl --shutdown`.
  Windows 10 stays on QEMU. (#247)
- A Linux daemon without `CAP_NET_ADMIN` picks QEMU and says why in its log.
  The systemd unit the installer writes grants the capability. Without KVM the
  installer installs QEMU instead of refusing. (#247)
- x86 images on macOS still need QEMU (`jerboa config set hypervisor qemu`).
- A question about a name of the network (an `AAAA` or `MX` record for a
  service, for instance) is answered locally and no longer forwarded to the
  external resolver. (#248)
- `jerboa push` uploads packs while it compresses the next ones, at most 24
  MiB at a time. (#251)

### Added

- `jerboa config set hypervisor auto` returns a machine to the automatic
  choice. (#247)
- Jerboa Desktop on macOS updates from inside the app, starting with the
  update after this one.

### Fixed

- `service.network` and `alias.network` resolve again on a compose network.
  They had stopped resolving in 0.56.0, when compose networks became scoped to
  their compose file. (#248)
- A snapshot restore interrupted by a daemon crash left one socket file behind
  after it was rolled back. (#248)

## [0.58.0] - 2026-11-12

Kernel toolset 0.2.4. Validation evidence:
[docs/releases/v0.58.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.58.0).

### Changed

- **Which kernel an image runs.** With Firecracker every image boots the
  kernel of the installed release, so existing images get the faster kernel
  without a rebuild. With QEMU on Linux x86-64 an image boots the kernel it
  was built with: rebuild it to get the new one. Existing images and volumes
  need no change.
- **macOS VMs outside a network use an MTU of 9000** on their link, like
  Jerboa networks. Nothing to change in images. Through a published TCP port,
  iperf3 measured 9.7 Gbit/s into the guest (4.9 before) and 9.0 Gbit/s out of
  it (2.1 before). (#242)
- **A power cut right after a VM starts on macOS** may leave that VM's
  temporary VMM directory behind: start-up no longer flushes temporary files
  to the drive. No image, volume or VM state is involved. `jerboa run --rm` of
  a guest that prints one line takes 42 ms on an M5, down from 92 ms. (#238)
- `jerboa stop` under Firecracker on Linux shuts the guest down gracefully
  over vsock, as it already did on macOS and under QEMU. (#223)
- `jerboa pull` checks an image's signatures before it downloads the image,
  not after. Pulling an image whose disk is already stored rebuilds nothing.
  (#228, #229)
- Guest kernel networking is faster: TCP checksums are left to virtio devices
  that offload them, receive buffers are 16 KiB where the device merges
  buffers, and the device is notified once per pass. VM-to-VM TCP on Linux/KVM
  measured 2.5 Gbit/s, from 1.4, on a nested-KVM host. (#230, #234, #237)
- Guest kernel disk I/O: virtio-blk negotiates `EVENT_IDX`, and a sequential
  buffered writer starts writeback once it has dirtied 32 MiB. (#226, #227)
- The installer waits for `jerboad` to accept connections before it reports it
  running. (#224)
- Built with Go 1.27.4, which fixes GO-2026-6859. (#231)

### Added

- **Larger guests on macOS:** up to 8 vCPUs and 8192 MiB of memory, from 4 and
  2048. `--cpus` above 4 and `--memory` above 2G need the VMM of this release;
  an older one keeps the old limits and says so. (#240)
- **Registries behind Cloudflare Access:** `JERBOA_REGISTRY_ACCESS_HOST`,
  `JERBOA_REGISTRY_ACCESS_CLIENT_ID` and
  `JERBOA_REGISTRY_ACCESS_CLIENT_SECRET` send a service token to that registry
  only. (#235)
- Official image packages built from upstream release binaries, and Go
  programs built from source with a pinned toolchain. Packages are published
  separately from releases. (#222, #225)

### Fixed

- A registry read cut by the network is retried, a push whose 15-minute token
  expires asks for a new one and carries on, and the file that maps image
  names to digests is replaced atomically. (#239)
- `jerboa registry pat create` rejects an `--expires-in` out of range. (#221)

## [0.57.0] - 2026-11-08

Kernel toolset 0.2.3, unchanged. Validation evidence:
[docs/releases/v0.57.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.57.0).

### Changed

- **Pulls verify signed images.** An image that has signatures is kept only if
  they verify, and the first verified pull remembers the signer: later pulls
  refuse another signer or an unsigned image. If a repository's publisher
  changes on purpose, run `jerboa registry signers forget <repo>`. `--verify`
  also refuses unsigned images. (#210)
- **`jerboa/` images must be signed by the official workflow.** An unsigned
  image, or one signed by anyone else, under `jerboa/` is refused. (#210)
- **Pushes from GitHub Actions sign by default** when they push with the job's
  OIDC token. `--sign=false` skips signing. (#210, #215)
- Clients up to 0.56.0 that pull a tag published for several platforms get the
  `linux/amd64` image. (#208)

### Added

- **Signed images.** A push from GitHub Actions by a trusted publisher is
  signed keyless with Sigstore and carries its SLSA provenance and its SBOM.
  `jerboa registry verify` checks an image without pulling it, and
  `jerboa registry signers` lists the remembered signers. (#210)
- **Official images** under `jerboa/`, built by
  [AitorConS/jerboa-images](https://github.com/AitorConS/jerboa-images),
  starting with `jerboa/redis` and `jerboa/nginx`.
- **Several platforms under one tag.** `jerboa push --index <target> <image>…`
  tags an image index of images already pushed; `jerboa pull` picks this
  host's platform, or the one `--platform` names. (#208)
- **SBOMs.** Every build records a CycloneDX SBOM. `jerboa images sbom <ref>`
  prints it and `jerboa build --sbom <file>` writes it to a file. (#209)
- **Publishing from CI without a stored token.** In a GitHub Actions job with
  `permissions: id-token: write`, `jerboa push` exchanges the job's OIDC token
  for a push token. The `setup-jerboa` action installs a pinned, verified
  release in a workflow. (#202)
- `jerboa registry repo rm ns/repo:tag` deletes a tag, and
  `jerboa registry repo rm ns/repo` a repository with all its tags, after
  asking. (#200)

### Security

- go-jose 4.1.6, which fixes a denial of service when parsing JWKs. (#217)

## [0.56.0] - 2026-10-30

Kernel toolset 0.2.3. Validation evidence:
[docs/releases/v0.56.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.56.0).

### Changed

- **Restart the daemon after upgrading** (`jerboa daemon restart`). This CLI
  refuses a daemon from an earlier version. (#162, #185)
- **Observability and cluster tokens.** `jerboad` needs a token to serve the
  dashboard (on loopback too), metrics off loopback, or cluster gossip.
  `jerboa daemon start` sets one up. Otherwise use
  `--observability-token-file` / `--cluster-token-file`, or `--insecure` /
  `--insecure-cluster`. A token on a TCP endpoint must be at least 32
  characters. (#163, #188)
- **Image ports publish on `127.0.0.1`.** Ports from an image's `[run] ports`
  are no longer reachable from other hosts; use `-p` to publish elsewhere.
  (#187)
- **Networks.** A VM runs only on a network created with
  `jerboa network create`. Subnets must be private IPv4 ranges (/16 to /29)
  that do not overlap the host's addresses or routes. Guests are IPv4 only and
  cannot reach the host's loopback. (#165, #177, #180)
- **macOS QEMU guests reach public addresses only.**
  `JERBOA_GUEST_HOST_ACCESS=1 jerboa daemon restart` restores access to the
  Mac's localhost and private ranges. (#165)
- **`jerboa run <path>` works only over the daemon's Unix socket.** A disk
  image given as a file path must be a regular file owned by the user who
  runs the command (root and the daemon's own user are exempt). Over TCP,
  which is what `install.sh` sets up on Linux and what Windows uses, it is
  refused with `image paths are accepted only from local clients`; build or
  pull the image instead. (#160)
- **`JERBOA_REGISTRY_TOKEN` is sent to one registry only:**
  `registry.jerboa.dev`, or the host named in `JERBOA_REGISTRY_HOST`. (#164)
- **HTTP health checks do not follow redirects.** The answer of the checked
  URL itself decides the result. (#165)
- **Guest console output is filtered.** `jerboa logs` and
  `jerboa run --attach` remove terminal control sequences from what a guest
  prints. `--raw` prints it as is. (#168)
- **Compose `image:` file paths resolve relative to the compose file**, not
  to the directory the command runs in. (#168)
- **Compose volumes and networks are scoped to their compose file.** After
  upgrading, `compose up` creates new, empty volumes; mark a volume
  `external: true` to keep using the old one. (#183)
- **Build steps run in a sandbox** (bubblewrap on Linux, `sandbox-exec` on
  macOS) and without Jerboa's tokens. (#172, #189)
  - `[build] run` commands have no network unless `[build] network = true`.
  - Steps that write outside the project, the caches and `TMPDIR` fail.
  - npm runs with `--ignore-scripts` unless `[build] install_scripts = true`.
  - Credential files (`.env*`, `.npmrc`, `*.pem`, `*.key`, SSH keys…) are left
    out of the build context; re-include one in `.unignore`.
  - The first confined build downloads dependencies again into Jerboa's own
    caches.
  - `[build] sandbox = false` turns confinement off.
- **Image signatures made by earlier versions no longer verify.** Run
  `jerboa sign` again.
- **Legacy client-side volumes** must be moved with `jerboa volume migrate`.
- **Installing an older version** with `install.sh --version` needs that
  version's signed release manifest. (#191)
- Images are reproducible and host-independent, and compact by default.
  `disk_size` is applied when the VM starts. (#136, #137, #141)
- Downloads resume after an interruption, and the kernel toolset is downloaded
  once, in parallel. (#138)

### Added

- **Registry.** `jerboa login`, `logout`, `tag`, `push` and `pull` work
  against the Jerboa registry (`registry.jerboa.dev`). `jerboa login` signs in
  with GitHub through the registry. `jerboa registry pat` manages personal
  access tokens, and `jerboa registry repo edit` sets a repository's
  description and README. (#145, #147, #156, #164, #192)
  - `jerboa registry pat create` takes `--expires-in <days>`, `--namespace`
    (repeatable) and `--delete`, and `pat ls` shows each token's expiry and
    scope. (#164)
  - A pull by digest (`ns/repo@sha256:…`) is refused unless that repository
    published the digest. (#164)
  - After a successful pull the daemon tells the registry that the repository
    was pulled, without credentials, for the hub's pull count. Set
    `DO_NOT_TRACK=1` to skip it. (#157, #164)
- Every build is recorded as a recipe (`jerboa images recipe`). (#144)
- Runtime packages are reproducible archives identified by a content digest.
  The package index is signed, and the client verifies it before use. (#139,
  #170)
- Kernel toolset 0.2.3: `mkfs` produces byte-identical images on every host,
  accepts host paths longer than 255 bytes and is published for every host
  platform. (#141, #143)
- Native macOS runtime: block requests run on worker threads, network frames
  keep backpressure, and links between VMs on the same Mac go direct.

### Deprecated

- The `--auth-token`, `--cluster-token` and `--observability-token` value
  flags, in favour of their `-file` variants.

### Security

- The daemon API uses a mutual challenge handshake, so the token never crosses
  the connection, and limits what an unauthenticated client can hold: 64
  connections may wait to authenticate at once, 8 of them from the same peer.
  One more is answered `daemon busy: too many connections waiting to
  authenticate; retry shortly`. (#162, #185, #186)
- VMMs run without the daemon's capabilities, in a private runtime directory,
  with QEMU's seccomp sandbox on Linux. (#167, #187)
- Release manifests older than one already accepted are refused, by the CLI
  and by `install.sh`. (#171, #191)
- Host file access through manifests and the daemon API is restricted, and
  registry responses are validated on push and pull. (#160, #161)
- On the native macOS runtime, guest-driven logs are bounded and oversized
  network frames are dropped instead of stopping the VM.

## [0.55.1] - 2026-10-18

Kernel toolset 0.2.2, unchanged. Validation evidence:
[docs/releases/v0.55.1](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.55.1).

### Changed

- Ships the redesigned Jerboa Desktop. The engine is the same as 0.55.0 apart
  from documentation page descriptions. (#133)

## [0.55.0] - 2026-10-17

Kernel toolset 0.2.2. Validation evidence:
[docs/releases/v0.55.0](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.55.0).
The Windows installer test did not run for this release (#130).

### Changed

- **Jerboa networks use an MTU of 9000** on macOS and Linux, and the guest
  kernel sizes its buffers and TCP windows for it. VM-to-VM TCP measured
  3.9–4.1 Gbit/s on macOS (from 2.1–2.3) and 1.0 Gbit/s on a nested-KVM Linux
  host (from 0.47). (#119, #120)
- **Linux installs Firecracker 1.17.0** instead of 1.10.1. It boots the kernel
  through PVH, so it needs the kernel of this release: `jerboa kernel update`
  now also refreshes the cached Firecracker kernel. (#125, #127)
- Firecracker drives on Linux use the async (io_uring) block engine when the
  host supports it, and 2 MiB huge pages when enough are free.
  `jerboa run --disk-io-engine sync` keeps the old engine. (#115)
- On Linux, published ports reached from the host itself go through kernel NAT
  instead of the userspace proxy, and UDP published ports work. (#121)
- On macOS, VMs on the same network talk over direct links, with larger socket
  buffers and whole TSO frames to the gateway. (#122, #123, #124, #129)
- New volumes use TFS format v6, in which a sequential first fill writes only
  the pages it touches. Existing volumes are not migrated and keep working.
  (#114)

### Added

- `jerboad --port-publish nat-lan` (Linux) also uses kernel NAT for published
  ports reached from other hosts, and opens nftables and firewalld policies
  for them. (#126, #128)

### Fixed

- TFS durability: storage released by a delete or truncate is reused only once
  the release is durable, and written blocks become readable only after their
  data is flushed. Fixes for volumes that fill up. (#113, #114)
- TFS no longer flushes the device on every delete or truncate, which made a
  PostgreSQL guest time out under WSL2. (#131)
- VMs left in `stopping` when the daemon exited are recovered when it starts
  again. (#121)

## [0.54.3] - 2026-09-24

Kernel toolset 0.2.1. Validation evidence:
[docs/releases/v0.54.3](https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.54.3).

### Changed

- **Update the CLI and the daemon together** (wire protocol 3). Existing Linux
  installations also need the updated service unit, which the installer
  writes. (#100)
- **Named volumes are owned by the daemon.** Volumes created by earlier
  clients are moved with `jerboa volume migrate`. (#100, #104)
- Rebuild guest images to get the kernel fixes below.

### Fixed

- Guest kernel: memory corruption when pages were discarded under load,
  stalled disk I/O, incomplete TCP transfers and a TFS failure after a file
  was shrunk and grown again. These were found with the 0.54.2 benchmark
  workloads on Linux and macOS. (#100)
- Empty arguments in an image's command line are preserved, glibc runtime
  libraries a program needs are included, and released IP leases are
  recovered. (#100)
- The x86 kernel no longer faults at boot under Firecracker 1.16. (#102)
- On Windows, `jerboa volume` commands reach the daemon in WSL2 instead of the
  default local endpoint. (#104)

## [0.54.2] - 2026-09-22

Kernel toolset 0.2.0. No validation evidence was recorded for this version;
this entry comes from its pull request.

### Changed

- **Volumes under Firecracker are durable.** Firecracker drives used a cache
  mode that silently dropped the guest's flush requests, so a database `fsync`
  on a volume was not durable. Volumes now default to `writeback`;
  `jerboa run --volume-cache unsafe` restores the old behavior. (#92)
- A VM starts from a clone of its image instead of a full copy. Start-up with
  a 1 GiB image measured 359 ms, from 635 ms. Boot disks live in
  `jerboad --vm-disk-dir` (default `~/.jerboa/vm-disks`). (#92)
- Images are smaller: the boot partition is sized from its contents. (#92)

### Added

- A compact image layout (`jerboa build --layout compact`, `[build] layout`)
  for hypervisors that load the kernel themselves. QEMU refuses compact images
  where it boots through BIOS. (#92)
- `jerboa run --disk-io-engine sync|async` and
  `--volume-cache writeback|unsafe`. (#92)
- `[build] include`, an allowlist for the build context, and
  `jerboa build --size-report[=json]`. (#92)

### Fixed

- Stopping a Firecracker VM on Linux no longer waits out the 30-second grace
  period. (#92)

## [0.54.1] - 2026-09-16

Kernel toolset 0.2.0. The first version with native macOS support. 0.52.0,
0.53.0 and 0.54.0 were assigned while it was being integrated and were never
published.

### Added

- **Native macOS on Apple Silicon.** Guests run through a Firecracker port to
  Hypervisor.framework (macOS 26 or later), with shared networks, scoped DNS,
  static addresses, TCP and UDP port publishing, an outbound policy, volumes,
  Compose, health checks and recovery after a daemon crash. QEMU remains
  available. (#82)
- **Snapshots** on macOS: create and restore in place. They are local
  development artifacts and refuse VMs with volumes attached. (#82)
- `install.sh` detects Linux x86-64 or macOS arm64, installs a signed release
  and starts the daemon (systemd on Linux, launchd on macOS). `--version`
  installs a pinned release. (#78, #82)
- A macOS user guide in the documentation. (#91)

### Fixed

- `jerboa build` on a macOS or Windows executable explains how to build a
  Linux binary instead of failing with `parse elf: bad magic number`. (#89)
- `jerboa stats` shows network counters for a macOS VM started without
  `--network`. (#89)
- Boot images are verified in one pass. (#78)

## [0.51.2] - 2026-09-06

Kernel toolset 0.2.0.

### Changed

- **Update the CLI and the daemon together** (wire protocol 2). (#73)
- `jerboa rmi` refuses to remove an image a VM still references. (#71)
- `jerboa stop` and `jerboa kill` on a VM that is already stopped do nothing
  instead of failing. (#71)
- `jerboa compose down` stops and removes the stack's VMs. Existing stacks
  follow the migration described in the Compose documentation. (#71, #73)
- A VM name already in use is refused, and a `run` whose port forwarder cannot
  start is aborted instead of leaving a VM with a dead port. (#61)
- `jerboa pkg list` without `--source` lists both package sources. (#71)

### Fixed

- Large downloads are no longer cut off after 30 seconds. (#61)
- Static addresses are validated and reserved, overlapping subnets are
  refused, and removing a network removes its bridge. (#61)
- `--restart on-failure` restarts a VM when QEMU itself fails, which was read
  as a clean guest exit. (#61, #65)
- `jerboa pkg from-docker` works on scratch and distroless images, and
  `volume seed`, `sign`, `verify` and `pkg load` reach the daemon on Windows.
  (#66, #71)
- `jerboa stats` reports real CPU, memory and network figures under
  Firecracker. (#66, #71)
- Image integrity is verified against the actual image contents, and replacing
  the WSL2 daemon exports a recovery backup first. (#73)

## [0.51.1] - 2026-08-10

Kernel toolset 0.2.0. The first version built for the signed stable channel.
Its files are no longer on the channel, so its publication could not be
confirmed; the date is the day the version was assigned (#59).

### Changed

- **Releases come from a signed channel.** The CLI, the daemon, the WSL2
  distro and the kernel toolset are downloaded from
  `https://releases.jerboa.dev`, described by a minisign-signed manifest, and
  each file is checked against the SHA-256 that manifest records. GitHub
  releases stop here. (#32, #34)
- **`jerboad` refuses to start on a TCP endpoint without a token** unless
  `--insecure` is passed. The Unix socket and the config file are readable by
  their owner only. (#24)
- The CLI and the daemon negotiate a protocol version and refuse a mismatch.
  (#34)
- `ops` is the default package source. (#23)

### Added

- `jerboa version` compares the installed CLI and kernel with the latest of
  every component. `jerboa kernel check` and `kernel update` follow the signed
  manifest. (#34)
- `jerboa daemon reinstall --keep-data` replaces the WSL2 distro and keeps
  images, VMs and networks. (#37, #39)
- **Volume seeding** for databases that need initial data
  (`jerboa volume seed`). (#14)
- A DNS server for guests on shared networks, and one TAP device per VM. (#16)
- Build: packages declared in `unikernel.toml` (`[build] pkgs`), checks before
  the image is assembled, hints for common guest boot errors, `jerboa init`
  and `jerboa build --smoke`. (#23)
- `jerboa pkg create --sysroot` resolves shared libraries against a root
  filesystem instead of the host, and warns about version mismatches. (#21)
- A VM that names a network without an address gets one from the daemon. (#26)
- Optional tokens for the dashboard, metrics and cluster gossip. (#28)

### Removed

- `jerboa service` and its manager. (#18)
- `jerboa kernel list` and `kernel use`, and the `jerboa self` update commands
  that existed between 0.51.0 and this version. (#34)

### Fixed

- Each Firecracker VM boots from a private copy of its root disk. (#20)
- VM lifecycle counters and the image count in the metrics reflect real
  events. (#19)

### Security

- Package archives cannot write outside their directory through symlinks or
  `..` paths, and package names, versions and namespaces from a remote index
  are validated before they become paths. (#28, #48, #53)
- Network and volume names are validated, and values that reach the
  Firecracker kernel command line cannot inject boot arguments. (#24)
- Cluster gossip input is validated. (#48)

## [0.51.0] - 2026-06-30

Kernel 0.2.0.

### Added

- `disk_size` in `unikernel.toml`, and a MySQL example. (#11)
- Persistent TFS volumes mounted when the VM starts.
- `[run]`, `[env]` and `dirs` in `unikernel.toml` are honored, and raw
  programs run from their real path. (#12)

### Fixed

- A successful build no longer ends with `broken pipe`. (#13)
- `jerboa run` uses default memory and CPU values when neither a flag nor the
  image gives them.

## [0.50.0] - 2026-06-29

### Changed

- Release files are checked with a `SHA256SUMS.txt` file instead of cosign
  signatures and an SBOM.

## [0.49.0] - 2026-06-29

### Changed

- **Networking is TAP only**, with a userspace port forwarder for published
  ports, under QEMU and Firecracker. Each VM gets a unique MAC address. (#3)
- `jerboa ps` shows the image reference instead of the disk path.

### Added

- A Windows installer.
- `jerboa logs -f` follows a VM's console.
- VM runtime hardening: bounded logs, a QMP socket, input validation and
  recovery after a daemon crash. (#2)

### Removed

- The self-update commands. Updates are manual from this version.

## [0.48.0] - 2026-06-26

The project, the commands and the binaries are renamed from `uni` / `unid` to
`jerboa` / `jerboad`.

### Changed

- **The CLI is a client of the daemon.** `build`, `run`, `images` and `rmi` go
  through it, over `unix://` or `tcp://` endpoints with token authentication.
  The daemon runs on Linux only.
- **On Windows the daemon runs inside a dedicated WSL2 distro** that starts on
  demand; `jerboa daemon` manages it.
- Image signatures are keyed by image digest and kept by the daemon.
- VMs are stopped through QMP instead of OS signals.

### Added

- **Firecracker** as a hypervisor on Linux and inside WSL2. (#1)
- A native Linux installer.
- `unikernel.toml`: `lang = "raw"` for prebuilt runtimes through `[program]`,
  `[build] run` for build steps, and environment variables carried into the
  image.
- `--verbose`, a progress spinner, and timing and size figures in `build` and
  `run`.
- Flask, Next.js and Ruby examples.

### Removed

- `uni cp`.

### Fixed

- Python builds download Linux wheels instead of the host's, and several
  package resolution errors with `ops` packages.

## [0.47.0] - 2026-05-28

### Security

- Kernel tool and upgrade downloads are checked against SHA-256 checksums.
- Package extraction rejects entries that escape the extraction directory.

### Changed

- The Windows upgrade replaces the binary by copying, and TLS keys are written
  in PKCS#8, to avoid antivirus false positives.

## [0.46.0] - 2026-05-27

### Added

- Packages from the nanovms/ops repository (`--source ops`).

## [0.45.0] - 2026-05-27

### Changed

- No user-facing change: tests for the package system only.

## [0.44.3] - 2026-05-27

### Removed

- The built-in registry: the registry server and the `push`, `pull` and
  registry commands of the CLI and the daemon. A registry returned in 0.56.0.

### Added

- `uni smoke`, a binary that checks the CLI's features against a daemon.

## [0.42.2] - 2026-05-25

### Fixed

- Builds on Windows pass manifest paths that `mkfs` inside WSL can read.

## [0.42.1] - 2026-05-17

### Added

- A health timeout for services, and `replicas` and an update strategy in
  compose files.

## [0.42.0] - 2026-05-17

### Added

- Service orchestration: `uni service`, rolling updates and round-robin DNS
  between replicas. It was removed again in 0.51.1.

## [0.41.1] - 2026-05-17

### Added

- `uni pkg from-docker` and `uni pkg push`, `--missing-files`, and multi-stage
  builds.

## [0.40.0] - 2026-05-16

### Added

- `uni pkg create` builds a package from a binary.

## [0.39.0] - 2026-05-16

### Changed

- No user-facing change: test coverage only.

## [0.38.0] - 2026-05-16

### Changed

- No user-facing change: documentation only.

## [0.37.3] - 2026-05-16

### Added

- Cluster membership between daemons (`unid --cluster-addr`, `--join`) and
  `uni node ls`.
- cgroup v2 resource quotas and disk I/O throttling for VMs.

## [0.33.1] - 2026-05-15

### Added

- `uni stats` shows live CPU, memory and network I/O per VM.
- A web dashboard (`unid --ui-addr`) with a page per VM, its logs and live
  statistics.
- A SQLite store for VM state (`unid --vm-store sqlite`), with migration from
  the file store. Health status survives a daemon restart.
- OpenTelemetry tracing (`unid --trace-addr`).

## [0.23.0] - 2026-05-12

### Added

- Structured JSON logs (`--log-format`).

## [0.22.0] - 2026-05-12

### Added

- A Prometheus metrics endpoint with VM state gauges and lifecycle counters.

## [0.21.1] - 2026-05-12

### Added

- `uni build --platform` builds for another architecture.

## [0.20.0] - 2026-05-12

### Added

- A build cache that skips a rebuild when the sources did not change.
- `.unignore` filters the build context.

## [0.19.1] - 2026-05-12

### Added

- Python and Rust builds.

## [0.19.0] - 2026-05-12

### Added

- Node builds: `npm install`, `engines.node` and entrypoint detection.

## [0.18.2] - 2026-05-12

### Added

- `unikernel.toml`, the project's build configuration file.

## [0.18.1] - 2026-05-12

### Added

- Language detection for Node, Python and Rust projects.

## [0.18.0] - 2026-05-12

### Added

- Build drivers: `uni build` compiles Go projects itself, and `--lang` picks
  the driver.

## [0.17.1] - 2026-05-12

### Added

- `unireg`, a standalone registry service, with chunked uploads, scoped
  authentication and a self-signed TLS certificate on first start.
- Ed25519 image signing and verification.

## [0.12.0] - 2026-05-11

### Added

- Registry: nested repository paths, TLS, blob garbage collection, a search
  command, and authentication and TLS options for `push` and `pull`.

## [0.6.0] - 2026-05-11

### Added

- Registry: scoped JWT authentication per repository action.

## [0.5.0] - 2026-05-11

### Added

- Registry: optional bearer authentication.

## [0.3.3] - 2026-05-10

### Changed

- `uni push` and `uni pull` use the OCI protocol by default.

### Added

- DNS commands and name resolution scoped to a network.

## [0.3.2] - 2026-05-08

### Added

- An internal DNS resolver for VMs.

## [0.3.1] - 2026-05-07

### Added

- Health checks and restart policies in compose files.

## [0.3.0] - 2026-05-07

### Added

- Networks: address management, `uni network` and compose integration.
- Health checks (TCP and HTTP probes), restart policies and `uni status`.
- VM state survives a daemon restart.
- Packages are checked against a SHA-256 on download.

## [0.2.0] - 2026-05-01

### Added

- Compose volumes, created on `up` and removed with `down --volumes`.
- Static guest addresses over bridge and TAP networking.
- `uni cp` copies files into a stopped VM.
- The package system: `uni pkg list`, `search`, `get` and `remove`, and
  `uni build --pkg`.

## [0.1.19] - 2026-04-29

### Fixed

- QEMU failed to start because the serial console was configured twice.

## [0.1.12] - 2026-04-29

### Fixed

- `uni upgrade` removes the backup files of earlier upgrades.

## [0.1.10] - 2026-04-29

### Changed

- `uni cp` downloads the tool it needs on first use.

## [0.1.9] - 2026-04-29

### Added

- `uni run --ip` and `--detach`, port forwarding over TAP, and `uni cp`.

## [0.1.8] - 2026-04-29

### Fixed

- `uni run --attach` failed before streaming any output.

## [0.1.7] - 2026-04-27

### Added

- `uni run --attach` streams the VM's console.

## [0.1.6] - 2026-04-26

### Fixed

- `uni upgrade` on Windows no longer fails when antivirus locks the downloaded
  file.

## [0.1.5] - 2026-04-26

### Added

- `uni upgrade` shows and checks the version of the running daemon.

## [0.1.4] - 2026-04-26

### Changed

- `uni upgrade` replaces the binaries atomically and stops and restarts the
  daemon.

## [0.1.3] - 2026-04-26

### Fixed

- `uni upgrade` downloads `unid` together with `uni`.

## [0.1.2] - 2026-04-26

### Changed

- VMs are addressed by name or by ID prefix, and IDs are 12 hexadecimal
  characters.

### Fixed

- `mkfs` is linked statically, so it runs on hosts with an older glibc.

## [0.1.1] - 2026-04-26

The first published release. A 0.1.0 tag exists from the same day, without a
release.

### Added

- `uni run` boots a unikernel image under QEMU through the `unid` daemon.
- `uni build`, `push` and `pull`, and an image store and registry.
- `uni ps`, `logs`, `stop`, `rm`, `inspect` and `exec`.
- Compose: `up`, `down`, `ps` and `logs` for several services.
- Port mapping, environment variables, volumes and named VMs.
- A kernel forked from Nanos, with environment variables injected at boot.
- Windows support through WSL2, and `uni upgrade`.

[Unreleased]: https://github.com/AitorConS/jerboa/commits/main
[0.64.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.64.0
[0.63.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.63.0
[0.62.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.62.0
[0.61.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.61.0
[0.60.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.60.0
[0.59.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.59.0
[0.58.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.58.0
[0.57.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.57.0
[0.56.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.56.0
[0.55.1]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.55.1
[0.55.0]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.55.0
[0.54.3]: https://github.com/AitorConS/jerboa/tree/main/docs/releases/v0.54.3
[0.54.2]: https://github.com/AitorConS/jerboa/commit/39d22b45d21e43e31544573d5aa65acbffd3cf3d
[0.54.1]: https://github.com/AitorConS/jerboa/commit/89d8d2841594af97428f7802c398f9612cc5da38
[0.51.2]: https://github.com/AitorConS/jerboa/commit/0ea8613f6be310601d68ab186adf6ed45bed122d
[0.51.1]: https://github.com/AitorConS/jerboa/commit/d34dae9179247b0d592683ffbbdf786e52acb03c
[0.51.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.51.0
[0.50.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.50.0
[0.49.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.49.0
[0.48.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.48.0
[0.47.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.47.0
[0.46.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.46.0
[0.45.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.45.0
[0.44.3]: https://github.com/AitorConS/jerboa/releases/tag/v0.44.3
[0.42.2]: https://github.com/AitorConS/jerboa/releases/tag/v0.42.2
[0.42.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.42.1
[0.42.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.42.0
[0.41.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.41.1
[0.40.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.40.0
[0.39.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.39.0
[0.38.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.38.0
[0.37.3]: https://github.com/AitorConS/jerboa/releases/tag/v0.37.3
[0.33.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.33.1
[0.23.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.23.0
[0.22.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.22.0
[0.21.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.21.1
[0.20.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.20.0
[0.19.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.19.1
[0.19.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.19.0
[0.18.2]: https://github.com/AitorConS/jerboa/releases/tag/v0.18.2
[0.18.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.18.1
[0.18.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.18.0
[0.17.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.17.1
[0.12.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.12.0
[0.6.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.6.0
[0.5.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.5.0
[0.3.3]: https://github.com/AitorConS/jerboa/releases/tag/v0.3.3
[0.3.2]: https://github.com/AitorConS/jerboa/releases/tag/v0.3.2
[0.3.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.3.1
[0.3.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.3.0
[0.2.0]: https://github.com/AitorConS/jerboa/releases/tag/v0.2.0
[0.1.19]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.19
[0.1.12]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.12
[0.1.10]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.10
[0.1.9]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.9
[0.1.8]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.8
[0.1.7]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.7
[0.1.6]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.6
[0.1.5]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.5
[0.1.4]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.4
[0.1.3]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.3
[0.1.2]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.2
[0.1.1]: https://github.com/AitorConS/jerboa/releases/tag/v0.1.1
