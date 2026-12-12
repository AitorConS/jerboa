---
layout: default
title: Troubleshooting
description: "Real jerboa, jerboad, Spark and guest error messages, grouped by when they happen, with the cause and the fix for each."
nav_order: 8
---

# Troubleshooting — Common Errors
{: .no_toc }

Every error on this page is real: either Jerboa (`jerboa`, `jerboad` or the
Spark hypervisor it runs) prints it, or the guest prints it on the serial
console. Errors are grouped by *when* they happen — when the daemon starts,
during the build, at boot inside the guest, at run time, on snapshots, on
Windows, or on macOS.
If a concept below is unfamiliar (one-process model, packages, program path),
read [Build Concepts]({% link build-concepts.md %}) first.

`jerboa build` runs **preflight checks** that catch many of the boot-time
errors before the image exists, and `jerboa logs` / `jerboa run --attach`
print an explanation automatically when they recognize a known guest failure —
so in many cases the fix is already on your screen.

When something is wrong and no error on this page matches, start with
`jerboa doctor`: it checks the machine, the daemon and everything the daemon
stores, and prints what to do about each problem it finds (see
[Start here: `jerboa doctor`](#start-here-jerboa-doctor)).

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## Start here: `jerboa doctor`

```sh
jerboa doctor          # changes nothing; exits non-zero when it finds a problem
jerboa doctor --deep   # also re-reads every image disk against its digest
```

It reports on the CLI's config and credentials files, hardware virtualization,
whether the daemon answers and runs the same version as the CLI, free disk
space, and the consistency of images, VMs, volumes,
networks and snapshots. Each finding comes with the command that fixes it.
When the daemon does not answer, the local checks still run and the daemon is
reported as the problem, with the command that starts it on this platform.
See the [CLI reference]({% link cli-reference.md %}#jerboa-doctor).

### The host is running out of disk space

`jerboa doctor` warns when little space is left where the daemon keeps its
data. This is the host's disk, not the guest's (for the guest, see
[`no space left on device`](#no-space-left-on-device)).

```sh
jerboa system df                # what takes the space, and how much nothing uses
jerboa system prune --dry-run   # what a prune would remove
jerboa system prune             # remove what nothing refers to any more
```

A plain `prune` only removes what you can no longer name: images a rebuild
left without a name, boot disks of VMs that are gone, build cache no image
needs, and leftovers of interrupted operations. To go further, add `--vms`
(every stopped VM), `-a` (every image no VM uses) or `--volumes` (every volume
no VM mounts; **their data is lost**). It prints the exact list and asks
before removing anything.

---

## Daemon Start-Up Errors

`jerboad` checks the host before it serves anything, and stops with the reason
when it cannot run VMs. On Linux read it with `journalctl -u jerboad`; on
macOS and Windows in `~/.jerboa/jerboad.log` (`jerboa daemon logs`).

### `jerboad: Spark cannot run VMs on this host: ...`

Every VM runs on Spark, which needs the host's hypervisor. The message says
which part is missing:

- `this user may not use KVM (/dev/kvm: permission denied)` (Linux): the
  daemon's user cannot open `/dev/kvm`. Add it to the `kvm` group and log in
  again (`sudo usermod -aG kvm "$USER"`). The service `install.sh` writes
  runs as the `jerboa` user with `SupplementaryGroups=kvm`.
- `KVM is not available: ...` (Linux): `/dev/kvm` is missing. Turn on
  virtualization in the firmware, or nested virtualization if the host is
  itself a VM. `jerboa doctor` reports the same under `virtualization`.
- `Spark needs Apple Silicon` / `Spark needs macOS 26 (this is ...)` (macOS):
  Intel Macs are not supported, and Apple Silicon needs macOS 26 or later.
- `the Windows Hypervisor Platform ...` (Windows): see
  [Windows Errors](#windows-errors).

On Linux the daemon needs nothing else: no root and no network capabilities.

### `jerboad: no kernel to boot: put jkernel beside jerboad or pass --jerboa-kernel PATH`

The daemon did not find the Rust kernel. Installations put `jkernel` beside
`jerboad` (`/usr/local/libexec/jerboa` on Linux, the app bundle on macOS, the
install directory on Windows). A VM whose kernel went missing later fails with
`kernel missing at ...; start jerboad with --jerboa-kernel PATH`, and a kernel
for the other architecture with `the kernel at ... is for ...`.

**Fix**: reinstall, or pass `--jerboa-kernel PATH` to a kernel for the host's
architecture.

### `jerboad: no spark executable was found on the PATH or beside jerboad`

**Fix**: reinstall, which puts Spark beside `jerboad`, or pass
`--spark-bin PATH`.

### `jerboad: unknown flag --tools-dir: it served the C kernel, which Jerboa no longer runs`

A unit or script from before 0.1.0 still passes a flag of the C kernel
(`--tools-dir`, `--spark-kernel`). `--hypervisor`, `--qemu`, `--fc-bin`,
`--fc-kernel`, `--fc-metrics-dir` and `--port-publish` are gone too and fail as
unknown flags.

**Fix**: remove them from the daemon's command line. There is no upgrade from
releases before 0.1.0: install 0.1.0 afresh with its own `install.sh`.

---

## Build-Time Errors

These come from `jerboa build` itself, before any VM exists.

### `no language detected in ...: specify --lang explicitly`

Jerboa looks for marker files: `go.mod` (go), `Cargo.toml` (rust),
`package.json` (node), `pyproject.toml` / `requirements.txt` (python). None
was found — or the path points at something that is neither a source project
nor an ELF binary. `ambiguous language detected (...)` means more than one
was found.

**Fix**: pass `--lang <go|node|python|rust|raw>`, or set `lang` in
`unikernel.toml` (`jerboa init` writes one for you). If you meant to build a
prebuilt binary, point `jerboa build` directly at the ELF file.

### `raw build needs a program`

`lang = "raw"` means "don't compile anything — run a binary from a package",
but Jerboa could not figure out *which* binary. Raw builds resolve the program
from, in order: `[program] path` in `unikernel.toml`, then the `Program`/`Args`
declared by the ops package's own `package.manifest`.

**Fix**: add a `[program]` section with the full in-image path:

```toml
[program]
path = "/usr/local/pgsql/bin/postgres"
```

or use an ops package that declares its program (most do), and make sure the
package is actually listed (`pkgs = [...]` or `--pkg`).

### `program "..." not found in resolved packages (--pkg)`

`[program] path` did not match any file shipped by the declared packages.
Matching tries the exact path, then a path suffix, then the basename.

**Fix**: list the package contents to find the real path:

```sh
jerboa pkg get eyberg/postgresql:11.3.0
# the package tree is extracted under the local package store; check the
# build's verbose output (-V) for the resolved file list
```

Then set `[program] path` to the full path as it exists **inside the image**.

### `not an ELF binary` (preflight)

The program you pointed at is not a Linux ELF — commonly a Windows `.exe`, a
macOS Mach-O binary, or a shell script. Only Linux ELF binaries run on the
Rust kernel, and there is no shell in the guest to run scripts.

**Fix**: cross-compile for Linux (`GOOS=linux GOARCH=amd64`, or
`cargo build --target x86_64-unknown-linux-musl`; on a Mac use
`GOOS=linux GOARCH=arm64`), or use a package that ships a Linux build.
On macOS this error reads
[`is a macOS Mach-O executable, not a Linux ELF binary`](#is-a-macos-mach-o-executable-not-a-linux-elf-binary). If it is a launcher script, find the real binary it eventually
starts and use that.

### `program is a 32-bit ELF binary` / `unsupported architecture` (preflight)

The Rust kernel runs 64-bit Linux programs only, for x86_64 or arm64.

**Fix**: rebuild the program for 64-bit Linux — `x86_64`, or `arm64` on a Mac
or an ARM64 Linux host.

### `its interpreter ... is not in the image` / `shared library ... is not in the image` (preflight)

The program is **dynamically linked**: it needs its dynamic loader (e.g.
`/lib64/ld-linux-x86-64.so.2`) and every shared library in its dependency
closure to be inside the image, at the paths the binary expects. Preflight
walked the binary's `DT_NEEDED` entries and could not resolve some of them
against the files being packed.

**Fix**, one of:

- add the package that ships the missing libraries (`--pkg` / `[build] pkgs`)
- build a **static** binary instead (Go with `CGO_ENABLED=0`, Rust with the
  musl target) — static binaries need nothing else
- if importing from Docker, `jerboa pkg from-docker` bundles the library
  closure automatically — prefer it over hand-copying `.so` files

Preflight errors abort the build on purpose: the same problem at boot time
produces a much more cryptic message inside the guest. If you are certain the
check is wrong, `--no-preflight` skips it.

### `pip install` fails or wheels are missing (python builds)

Python builds install dependencies as **manylinux wheels** for the image's
architecture (`x86_64` or `aarch64`), regardless of your host OS (the guest is
Linux even when you build from Windows or macOS).
Packages that only ship source distributions (no manylinux wheel) cannot be
compiled for the guest.

**Fix**: pin a version of the dependency that publishes manylinux wheels, or
vendor a pure-Python alternative. Delete `packages/` (or
`packages/.jerboa-deps-stamp`) to force a clean dependency reinstall.

### `can't find crate` / linker errors mentioning `musl` (rust builds)

The Rust driver targets `x86_64-unknown-linux-musl` (or
`aarch64-unknown-linux-musl` for an arm64 image) to produce a static binary,
and that target is not installed.

**Fix**:

```sh
rustup target add x86_64-unknown-linux-musl    # or aarch64-unknown-linux-musl
```

### `different content collides at /<path>`

Two files that end up at the same path inside the image have different content —
for example, two packages that both ship a `README.md` at the image root.

Files from your own project always take priority over package files at the
same path, so this error only appears when two packages, or two files of your
project, claim the same path.

**Fix**: remove one of the conflicting packages, or move one of your own files
to a different path (for example with `--map source=destination` on
`pkg create`).

### `package "..." not found in ops manifest`

The package reference does not exist in the selected source, or the source is
wrong. The default source is `ops` (`repo.ops.city`); ops refs always have a
namespace: `eyberg/postgresql:11.3.0`, not `postgresql:11.3.0`.

**Fix**: search first, then copy the exact ref:

```sh
jerboa pkg search postgres
jerboa pkg get eyberg/postgresql:11.3.0
```

Locally created packages (`pkg create`, `pkg from-docker`) live in the
`jerboa` source — build with `--pkg-source jerboa` (or `pkg_source = "jerboa"`)
to use them.

### `sets [build] sandbox = false` / `sets [build] network = true`

```
build: unikernel.toml sets [build] network = true, which lets the project's [build] run commands reach the network; rerun with --allow-build-network to allow it
```

`unikernel.toml` comes with the project, and so do the commands the build
sandbox confines, so the file cannot relax the sandbox on its own. The build
stops before running anything.

**Fix**: read the project's `[build] run` commands, then pass the flag the
message names if you trust them:

```sh
jerboa build . --allow-build-network     # for [build] network = true
jerboa build . --allow-unsandboxed       # for [build] sandbox = false
```

`examples/nextapp` needs `--allow-build-network`. See
[build-concepts.md](build-concepts.md).

### `method not found: Image.Build (image build disabled)`

The daemon has no `burrow`, the tool that makes images of the Rust kernel.
`jerboa volume seed` fails the same way (`method not found: Volume.Seed
(seeding disabled)`), and a run that needs a new volume formatted says
`this daemon cannot format volumes for the jerboa kernel`. At start the
daemon logs `jerboad: no burrow tool; images cannot be built and new volumes
cannot be formatted`.

**Fix**: put `burrow` beside `jerboad` or on its `PATH`, or start it with
`--burrow PATH`. The Linux installer, the macOS app and the Windows installer
all put it beside `jerboad`; reinstalling restores it.

### `a build step changed the build's policy files`

A confined build step wrote or created `unikernel.toml` or `.unignore`, the
files that decide how the build runs. The build fails, and a file the step
created is removed.

**Fix**: check what the project's build commands do before building it again.
A project that has to generate those files must do so before `jerboa build`.

### `ops package "<name>" not found in the eyberg namespace`

A runtime named without a namespace (`node:20`, `python:3.12`, or the one a
language build picks for you) is looked up in the `eyberg` namespace only. When
`eyberg` has no package for that version or architecture the build fails
instead of taking another publisher's package of the same name.

**Fix**: pick a version `eyberg` publishes (`jerboa pkg search node`), or name
the publisher you want:

```sh
jerboa build . --pkg <namespace>/node:20
```

### `package index serial N is older than one already accepted`

The signed package index carries a serial that grows with every publication,
and `jerboa` remembers the newest one it accepted from each index URL. An
older index, even with a valid signature, is refused and the cached copy is
kept. `package index has no serial, but serial N was already accepted` is the
same refusal for an index in the format before serials.

**Fix**: retry later; a mirror or cache may be serving a superseded index. If
the record itself is damaged (`package index state ... is corrupt`), delete
`index-state.json` beside the cached `index.json`.

---

## Boot-Time Errors (Guest Serial Output)

These appear in `jerboa logs <id>` or `jerboa run --attach` output. The CLI
recognizes all of them and prints the explanation inline — this section is the
long form.

### `popen failure: Cannot allocate memory`

Despite the wording, this is **not** an out-of-memory condition. The program
tried to launch a child process (`fork`/`exec`), and the Rust kernel runs one
program: it has no `execve` and no shell, and `fork` gets `ENOSYS`. Anything that
shells out — `initdb`, Docker-style entrypoint scripts, process managers,
"worker pool via fork" designs — cannot run in a unikernel.

**Fix**: do the work at build time instead. For PostgreSQL, use the
`eyberg/postgresql` package, which ships a **pre-initialized data directory**
baked into the image, so `initdb` never needs to run. In general: use a
package that ships the pre-computed result, or configure the program to work
in-process (threads are fine; processes are not).

### `unimplemented system call N`

The program used a Linux system call the Rust kernel does not have — most
often process management (`fork`, `execve`) or an exotic `ioctl`. The kernel
logs the number once and returns `ENOSYS`. `jerboa build` already warns of
the system calls a program makes that the kernel does not have.

**Fix**: check whether the program can be configured not to spawn helpers or
daemonize (e.g. run "in foreground" modes, disable worker processes). If the
syscall is essential to the program's design, it is not unikernel-compatible.

### `could not locate my own executable path`

The program looks up its own path (`/proc/self/exe`) to find its install
prefix (`../share`, `../lib`) — PostgreSQL and MySQL both do this — but it was
executed from a different path than its install tree expects. The usual cause:
`[program] path` was a bare name (`postgres`) that matched a same-named
**launcher stub at the image root** instead of the real binary.

**Fix**: set the **full in-image path** in `unikernel.toml`:

```toml
[program]
path = "/usr/local/pgsql/bin/postgres"   # not just "postgres"
```

### `error loading shared library ...` / `cannot open shared object file`

A shared library the program needs is missing from the image (or present at
the wrong path). This is the boot-time version of the preflight "missing
shared libraries" error — if you skipped preflight with `--no-preflight`,
this is what it was protecting you from.

**Fix**: add the package that ships the library, or switch to a statically
linked binary. Rebuild and let preflight verify the closure resolves.

### `no space left on device`

The root image filesystem is full. By default the image is sized to its
contents — **there is zero free space** for logs, temp files, or database
writes.

**Fix**: reserve room at build time:

```toml
[build]
disk_size = "1G"
```

For data that must also *persist*, use a volume instead of (or in addition to)
free image space.

### `read-only file system` / writes to a missing directory fail

The program wrote to a path that does not exist in the image.

**Fix**: declare every directory the program writes to:

```toml
[build]
dirs = ["/data", "/tmp"]
```

A volume's mount point does not need to be in `dirs`: the kernel makes a
missing mount point, with the directories above it, when the VM boots.

### `out of memory` / `failed to allocate`

The guest genuinely ran out of RAM (unlike `popen failure`, which only
mentions memory). The default VM memory is 256M.

**Fix**: raise it per run or bake a default into the image:

```sh
jerboa run app:latest --memory 512M
```

```toml
[run]
memory = "512M"
```

### The VM exits immediately with no output

The program started and exited before printing anything — commonly: it
expected a config file or environment variable that is missing, it was a
launcher stub that failed silently, or it daemonized (which needs a `fork`
the kernel does not give it).

**Fix**: build with `--smoke` to catch this class at build time; run with
`--attach` to see everything from the first byte; check `[env]` against what
the program requires; make sure the program runs in **foreground** mode
(e.g. `nginx -g "daemon off;"` style flags — daemonizing forks).

---

## Run-Time Errors

### `the daemon is not answering; it may be stuck`

A command was waiting for the daemon and the daemon stopped answering at all,
as opposed to taking long over the command: the CLI checks after 10 seconds
without an answer and every 30 seconds from then on.

**Fix**: `jerboa daemon restart` on Windows and macOS,
`sudo systemctl restart jerboad` on Linux. Running VMs are recovered when the
daemon comes back. If it happens again, keep the daemon's log
(`jerboa daemon logs`, or `journalctl -u jerboad` on Linux).

### `the daemon did not answer the handshake within 15s`

Something accepted the connection and never spoke the protocol: a daemon that
is hung, or another program listening on the daemon's address.

**Fix**: check what is behind the endpoint (`jerboa daemon status` prints it)
and restart the daemon.

### `daemon busy: too many connections waiting to authenticate; retry shortly`

The daemon holds a limited number of connections that have not yet proved
they have the token: 64 in total and 8 from one peer, each with 5 seconds to
finish. A new connection from a peer that already has 8 closes the oldest of
them instead, so this message means all 64 are taken. Many commands started
at the same moment from different peers, or clients with the wrong token
retrying, fill it. `jerboa` retries a few times within about two seconds
before showing the message.

**Fix**: retry. If it persists, look for the process that keeps connecting
with a wrong or missing token (`[daemon] token` in `~/.jerboa/config.toml`, or
`JERBOA_AUTH_TOKEN`).

### `a daemon is already listening on ...`

`jerboad` was started on an endpoint that another daemon is serving. It
refuses rather than take the socket from under it.

**Fix**: use the running daemon, or stop it first. On an installed Linux
machine the service owns the endpoint: `sudo systemctl restart jerboad`.

### `record running state: ...` when starting a VM

The daemon could not save the VM's state, almost always because the disk that
holds its data is full. The VM is not left running without a record.

**Fix**: free space (`jerboa system df`, `jerboa system prune`) and start it
again.

### `image paths are accepted only from local clients`

`jerboa run /path/to/disk.img`, or a compose `image:` that is a file path,
reached a daemon over TCP. That is the normal connection on Windows and on a
Linux machine set up with the installer. The daemon boots a disk file only
for a caller it can identify, through its Unix socket, and only a file that
caller owns.

**Fix**: build or pull the image and run it by name
(`jerboa build . --name app`, then `jerboa run app:latest`).

### `spark boot failed: ... Address already in use` / `publish ports: listen on published tcp address ...`

A port given with `-p` (or an image's `[run] ports`) is already taken on the
host, by another VM or another program. The VM does not start. A VM on a
named network has its ports opened by the daemon, which fails with
`publish ports: listen on published tcp address 0.0.0.0:8080: ...`; a VM
with its own network on macOS and Windows has them opened by Spark, which
does not start the guest until it has every one, so the daemon reports
`spark boot failed: ... Address already in use`.

**Fix**: publish another host port (`-p 8081:80`), or stop what holds it
(`jerboa ps`, then `jerboa stop`; `ss -ltnp` on Linux, `lsof -iTCP:8080
-sTCP:LISTEN` on macOS, `netstat -ano` on Windows). On Linux, ports below
1024 need the `CAP_NET_BIND_SERVICE` that the installed service has.

### `publishing ports without --network uses the "default" network, which cannot be used`

`jerboa run -p` without `--network` puts the VM on the `default` network, and
the daemon could neither use nor create it. The error ends with the reason:
most often the network's record cannot be read (for example after a disk
failure), which the daemon does not repair on its own since VMs may still use
the network, or no free /24 is left in 10.100.0.0/16.

**Fix**: pass `--network <name>` to use another network. For a damaged
record, stop the VMs on the network and remove it; the next `jerboa run -p`
creates it again.

```sh
jerboa network rm default
```

### UDP port mapping does not forward

The daemon's userspace forwarder publishes UDP as it does TCP. It keeps one
flow per client address and ends it 30 seconds after the guest last replied;
the next datagram from that client opens a new one. The guest sees the host's
gateway as the source, not the client's own address. Publish UDP ports that
only local clients need on `127.0.0.1`, and firewall the others to the
clients that use them. See
[Published ports on Linux]({% link cli-reference.md %}#published-ports-on-linux).

### Guest DNS fails while connections by IP work

Guests send DNS queries to `10.53.0.53:53`, which the daemon's network switch
answers itself: no host socket, capability or firewall rule is involved. It
answers the names of VMs on the network and forwards other names to
`JERBOA_DNS_UPSTREAM` (default `1.1.1.1:53`), or to the `dns` entry of a
`jerboad --spark-security` policy, which replaces it. A policy without a
`dns` entry leaves guests without external DNS.

**Fix**: check that the upstream is reachable from the host, and that a
policy given to the daemon has the `dns` entry it needs. The daemon log
(`journalctl -u jerboad` on an installed Linux machine) shows a policy it
refused.

### `pre-existing shared memory block ... is still in use` (PostgreSQL)

PostgreSQL found a stale `postmaster.pid` on its volume, left by a postmaster
that was not shut down, and refuses to start.

The lock is left behind whenever the guest is not told to shut down:

- Spark delivers a shutdown to the guest as a power button, so `jerboa stop`
  lets PostgreSQL checkpoint and clear its lock.
- A `stop --force`, a `kill` or a host reboot still leaves the lock behind.

**Your data is safe.** Volumes forward the guest's flushes to host storage, so
PostgreSQL's crash recovery replays the write-ahead log on the next start,
including transactions committed after the last checkpoint.

**Fix**: remove `postmaster.pid` from the volume, then start the VM again. Do
this only when no other VM has that volume mounted — deleting the lock of a
live cluster is how a cluster gets corrupted. Re-seeding the volume also
clears it, but `jerboa volume seed` resets the data to the seed state, so
reach for it only when you want to discard the database.

### The database is empty after mounting a volume

A fresh volume is empty, and mounting an empty volume over a path that has
baked data (e.g. the pre-initialized database at `/db`) **shadows** that data.

**Fix**: seed the volume before first use — or create and seed in one step:

```sh
jerboa volume create pgdata --size 1G \
  --seed-pkg eyberg/postgresql:11.3.0 --src /db
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

### `volume at "..." did not mount (...)`

The kernel could not mount a volume at the path you gave with `-v`, and said
why on the console (`jerboa logs` shows the line, `mount <path>: <reason>`).
The VM runs anyway, with this warning in `jerboa inspect`: what the program
writes to that path goes to the VM's copy of the root disk and is lost when
the VM stops. A mount point that does not exist in the image is not a cause:
the kernel makes it.

**Fix**: act on the reason in the parentheses.

- `a name on the way there is not a directory`: the path, or a directory
  above it, is a file in the image. Mount the volume somewhere else.
- `holds no file system this kernel reads` or `the file system of disk N does
  not mount`: the volume's disk is not a Jerboa volume or is damaged. Create
  it with `jerboa volume create` and seed it again.
- `the path is not there and what it would be made in is read-only`: the
  mount point is missing and the directory above it is on a read-only volume.
  Create the directory in that volume, or mount the volume read-write.
- `no disk in slot ... or with the label ...`: the kernel found no disk for
  the volume. Report it as a bug with the output of `jerboa inspect`.

### `state file ... is not written by compose up for this project`

The daemon keeps a stack's state (in `~/.jerboa/compose-projects` of the user
running `jerboad`). A state an earlier CLI kept on the client, in
`~/.jerboa/compose/<hash>.json` or as a `.jerboa-compose-<hash>.json` next to
the compose file, is handed to the daemon only if it is yours, records this
compose file, and names only this project's VMs, networks and volumes. Any other such file is
refused, because it would tell `compose down` what to stop and remove, and
`up`, `down`, `ps` and `logs` do nothing until it is gone. The message ends
with the reason (owned by another user, writable by others, a VM that is not
one of the project's services, ...).

**Fix**: if the file came with a project you downloaded, delete it. If it is
your own stack from an earlier version, fix what the message names (usually
`chmod go-w` on the file) and run the command again. See
[compose.md](compose.md).

### Compose rejects a service name

Service names become VM names, so they follow the rules of network and volume
names: letters, digits and `_.-`, starting with a letter or digit.

**Fix**: rename the service in the compose file.

### jerboad says the observability token is too short

The daemon refuses an observability token shorter than 32 characters when
metrics or the dashboard listen off loopback, because anyone who reaches the
port can try tokens.

**Fix**: generate a token with `openssl rand -hex 32` and put it where the
daemon reads it: `--observability-token-file` / `JERBOA_OBSERVABILITY_TOKEN`.
For a daemon started by `jerboa daemon start`, set `observability_token` in
`~/.jerboa/config.toml`, or delete it and a new one is generated. Update your
Prometheus scrape configuration with the new token. Binding metrics and the
dashboard to `127.0.0.1` also lifts the observability check.

### The dashboard asks for the token again

The dashboard's cookie does not hold the observability token; it holds a
session that opens only that dashboard, for 12 hours or until the daemon
restarts.

**Fix**: open `/ui/login` and enter the token once. `/metrics` does not take
the cookie: send the token as `Authorization: Bearer <token>`.

The session is tied to the address the browser signed in from, so the
dashboard also asks again after your machine's address changes (another
network, a VPN). A request from an address inside a jerboa network's subnet
gets 403: open the dashboard from the host or from another machine, not from
a guest.

### Console or log output loses colours or cursor movement

`jerboa logs`, `compose logs`, `pkg load` and attach output remove terminal
control sequences from guest output, so a guest cannot move the cursor, retitle
the window or write to the clipboard of your terminal.

**Fix**: pass `--raw` to print the output unfiltered when you trust the guest.

### `cgroup v2 controllers cpu,memory are not delegated to jerboad's cgroup` (Linux)

`jerboa run --cpu-shares` or `--memory-max` on Linux starts the VM's Spark in
a cgroup below the daemon's own, which systemd must have delegated to the
daemon. A daemon started by hand, or by a unit without `Delegate=`, refuses
the run rather than start the VM without its limits. `jerboad runs in the
top-level cgroup` and `the host uses cgroup v1 only` are the same refusal
for a daemon outside any service, and for a host without cgroup v2.

**Fix**: run the service `install.sh` writes, which has `Delegate=cpu
memory`, or start a daemon by hand under
`systemd-run --user -p Delegate=yes jerboad ...`. Or run without
`--cpu-shares` and `--memory-max`.

### `host CPU weight and memory limits are not supported on Windows`

`--cpu-shares` and `--memory-max` have no counterpart for Spark on Windows.

**Fix**: run without them.

### `an image for amd64 does not run on this arm64 host` / `x86 emulation is not available`

Spark runs only images of the host's own architecture: arm64 on Apple Silicon
and ARM64 Linux, x86_64 on Intel and AMD. There is no x86 emulation, so
`--emulate-x86` is refused too.

**Fix**: rebuild the image with `--platform linux/arm64` or
`--platform linux/amd64` to match the host, or run it on a host of its
architecture.

### `the image is for the C kernel, which Jerboa no longer runs`

The image was built by a `jerboa` before 0.1.0 for the C kernel, which Jerboa
no longer builds or boots. A store that holds such images does not list them
(the daemon logs `images built for the C kernel are kept on disk but no
longer listed or run` at start, and `jerboa doctor` names them), and a pull
of one is refused (`recipe: the image was built for the C kernel`). There is
no upgrade from releases before 0.1.0.

**Fix**: rebuild it with this version of `jerboa build`, and remove the old
one with `jerboa rmi`. A volume the C kernel wrote is refused when a VM
mounts it (`holds the C kernel's file system (TFS) ... which Jerboa no longer
mounts`): copy its data out with an earlier release, then create the volume
again.

### `the image is for the jerboa kernel, which needs a Spark that boots the v1 profile; update Spark`

The daemon runs a Spark older than the one this release ships.

**Fix**: reinstall Jerboa, which installs the Spark it pins, or point
`jerboad --spark-bin` at that Spark.

### A guest cannot reach a service on the host or the LAN

Connections time out from inside the guest to an address of the host (its
gateway included), to the LAN, a VPN, a Docker network or `169.254.169.254`,
while public addresses and other guests of its network answer. That is the
default: guests reach public addresses only (see
[Network isolation]({% link getting-started.md %}#network-isolation)).

**Fix**: reach other guests by their address or name on a shared network
instead of through a port published on the host. If the guest must reach the
host or private networks, start the daemon with a `--spark-security` policy
that allows those exact destinations; see
[Restricting or widening outbound access]({% link macos-guide.md %}#restricting-or-widening-outbound-access).

### `release: stable manifest generated at ... is older than ... allows`

Every client has a floor for the stable channel: the generation time of the
newest manifest it accepted, the one `install.sh` recorded in
`/etc/jerboa/release-state.json`, and a date compiled into the binary. A
manifest older than that is refused, so an old release cannot be served again
as the current one.

**Fix**: retry later; a mirror or cache may be serving a superseded manifest.
If you run a mirror, sync `channels/stable.json` and its signature.

### `config: ... is not a private directory owned by this user`

Without `HOME`, `jerboa` keeps its settings in a per-user fallback directory
and uses it only if the directory, and the files in it, belong to you and
nobody else can write them. It never falls back to the working directory.

**Fix**: set `HOME`, or remove the directory the message names if you did not
create it.

---

## Windows Errors

See [Windows]({% link windows.md %}) for how Windows differs from Linux.

### `this Windows cannot run VMs: the Windows Hypervisor Platform feature is not installed`

`jerboa doctor` reports it, and `jerboa daemon start` (or the first command
that starts the daemon) refuses to start a daemon that could run nothing:
Spark runs guests on the Windows Hypervisor Platform. `Spark on Windows needs
an x86_64 machine` is the same refusal on an ARM64 Windows.

**Fix**: as administrator, run

```powershell
Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All
```

then restart Windows. The *Hyper-V* feature itself is not needed. In a cloud
instance or a VM, nested virtualization must also be turned on. The Jerboa
Desktop installer turns the feature on for you.

### `the Windows Hypervisor Platform is installed but the hypervisor is not running`

The feature is on, but the hypervisor did not start: virtualization (VT-x or
AMD-V) is off in the firmware, or Windows is itself a VM without nested
virtualization.

**Fix**: turn it on, then restart Windows.

### `native jerboad missing at ...: reinstall jerboa, or set daemon.jerboad_path`

The CLI starts the `jerboad.exe` beside `jerboa.exe` unless
`daemon.jerboad_path` names another.

**Fix**: reinstall, or `jerboa config set daemon.jerboad_path <path>`.

### `native daemon exited at start; see ...` / `native daemon did not answer within ... and was ended`

The daemon failed during start-up. The message names its log,
`%USERPROFILE%\.jerboa\jerboad.log` (`jerboa daemon logs`), whose last lines
say why: most often a [start-up error](#daemon-start-up-errors).

### `another jerboa command has been starting or stopping the daemon for ...`

Two commands raced to start or stop the daemon; the second waited and gave up.

**Fix**: try again when the other one is done.

---

## Snapshot Errors

### `UNSUPPORTED_CAPABILITY` on `jerboa snapshot`

Snapshots work for VMs of the Rust kernel on Apple Silicon, on Linux with KVM
and on Windows with the Windows Hypervisor Platform. The message names the
reason for a refusal, the first that applies:

- `a VM of the C kernel, which Jerboa no longer runs`: rebuild its image and
  create the VM again.
- `require a VM attached to a named Jerboa network`: run the VM with
  `--network NAME`.
- `this host gives VMs a GICv2 interrupt controller`: a Raspberry Pi 4 or 5;
  Spark snapshots only a GICv3.
- `this Spark build does not offer snapshots on this host`: the Spark that
  runs the VM does not say it can; install the Spark of this Jerboa release.
- `cannot restore a VM's volumes in place`: the restore of a VM with volumes
  needs Spark 0.2.0 or later; install the Spark of this Jerboa release.

See [snapshots](snapshots.md).

### `a volume changed since the snapshot` on `jerboa snapshot restore`

```text
snapshot restore 3f2a…: load: a volume changed since the snapshot: volume "data" (mounted at /data) was written after the snapshot was taken …
```

A snapshot of a VM with volumes restores only onto volumes that hold exactly
what it copied: the restored guest's memory has them mounted as they were.
Something wrote to the named volume after the snapshot: the VM itself before
it stopped, another VM run on the volume, or a graceful `jerboa stop`, during
which the guest unmounts the volume and so writes to it. The VM stays stopped
and the volume is left as it is.

**Fix**: to go back to the snapshot anyway, restore with
`--discard-volume-changes`. It puts the snapshot's copy back in each writable
volume first, so **everything written to the volume since the snapshot is
lost**, by this VM or any other:

```sh
jerboa snapshot restore web s1 --discard-volume-changes
```

To keep what is on the volume, start the VM normally instead, or take a new
snapshot. Next time, stop a VM you mean to restore with `jerboa stop --force`
(the guest does not unmount the volume, so it is left as the snapshot copied
it), and run no other VM on its volumes in between. A read-only volume that
changed is never overwritten, even with the flag. See
[snapshots: volumes](snapshots.md#volumes).

### `volume "NAME" is in use by running VM` on `jerboa snapshot restore`

A restore opens the VM's volumes in place, and another running VM has one of
them. **Fix**: stop that VM, then restore again. Two VMs may share a volume
only when both mount it read-only (`:ro`).

### `vm lifecycle operation in progress`

Another operation (start, stop, restart, snapshot or restore) is still running
on the same VM.

**Fix**: wait for it to finish and try again.

---

## macOS Errors

See [Using Jerboa on macOS]({% link macos-guide.md %}) for how the Mac differs
from Linux.

### `"Jerboa Desktop" Not Opened`

The Jerboa Desktop preview is not signed with a Developer ID or notarized by
Apple yet (the release signs it ad hoc), so Gatekeeper blocks its first launch.

**Fix**: click **Done**, open **System Settings → Privacy & Security**, click
**Open Anyway** next to the Jerboa Desktop message, confirm with your password
and open the app again.

### `Move Jerboa Desktop to the Applications folder and reopen it before starting the engine`

The engine runs from inside the app bundle, so the app refuses to start it from
the DMG or from a temporary location.

**Fix**: quit the app, drag **Jerboa Desktop** into **Applications** (or accept
**Move to Applications** when the app asks) and open it from there.

### `is a macOS Mach-O executable, not a Linux ELF binary`

You passed a program compiled for macOS. Unikernels run Linux programs only.

**Fix**: point `jerboa build` at the source directory so Jerboa cross-compiles
it, or build a Linux ARM64 binary yourself:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o myapp .
jerboa build ./myapp --name myapp
```

### `native macOS requires an ARM64 image`

The image is x86_64, and Spark runs only images of the host's own
architecture: ARM64 on the Mac. There is no x86 emulation.

**Fix**: rebuild the image with `--platform linux/arm64`, or run the x86
version on a Linux x86_64 machine.

### `native Spark executable missing at ...`

`jerboa daemon start` did not find Spark beside `jerboad` (in the app bundle),
on `PATH` or in `/opt/homebrew/bin`.

**Fix**: reinstall the Jerboa Desktop app, which ships Spark, or point
`JERBOA_SPARK_BIN` at a Spark executable.

### `native daemon did not start`

The daemon failed during start-up.

**Fix**: read `~/.jerboa/jerboad.log`. The daemon runs in your user session, so
start it from a logged-in desktop session (not from a plain SSH login).

### `native daemon lifecycle requires the default local socket`

`jerboa daemon start/stop/restart` on macOS and Windows only manages the local daemon, but
`JERBOA_HOST` or `daemon.endpoint` points somewhere else.

**Fix**: `unset JERBOA_HOST` (and remove `daemon.endpoint` from the config) to
manage the local daemon. To talk to a remote daemon, use regular commands with
`--host` instead.

### A VM cannot reach the Mac, the local network or the internet

By default a VM reaches the public internet and resolves external
DNS names, but not the Mac itself nor private, shared and link-local
addresses: a connection to your router, to another machine of your network or
to a service on the Mac through the VM's gateway is refused. If the internet
is unreachable too, the daemon was started with a policy file
(`JERBOA_SPARK_SECURITY` or `jerboad --spark-security`), which replaces
the default entirely. Traffic between VMs on a network and published ports
always work.

**Fix**: allow the exact destinations in a policy file and restart the daemon
with it, or start it without one to go back to the default. See
[Restricting or widening outbound access]({% link macos-guide.md %}#restricting-or-widening-outbound-access).

### Cannot connect to the VM's IP from the Mac

On macOS, VM addresses live inside Jerboa's own network stack and are not
routable from the Mac.

**Fix**: publish the port and connect to `localhost`:

```sh
jerboa run web:latest -p 127.0.0.1:8080:80
curl http://127.0.0.1:8080
```

---

## Still Stuck?

- `jerboa doctor` checks the installation and the daemon's data, and
  `jerboa doctor --output json` gives the same findings in a form to attach to
  a report.
- Re-run the build with `-V/--verbose` to see the raw driver and packaging
  output, and read the preflight report.
- `jerboa build . --name app --smoke` boots the image once right after
  building and reports known failure signatures automatically.
- `jerboa inspect <id>` dumps the full VM state as JSON.
- [Build Concepts]({% link build-concepts.md %}) explains the model behind
  most of these errors.
