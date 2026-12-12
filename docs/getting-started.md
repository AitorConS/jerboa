---
layout: default
title: Getting Started
description: "Install jerboa on Linux, Windows or macOS, start the daemon, build an image, run a VM and use networks, DNS, volumes and compose."
nav_order: 2
---

# Getting Started
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## Platform Model

Every VM runs Jerboa's Rust kernel on [Spark](https://github.com/JerboaVM/Spark),
Jerboa's own microVM monitor, on each platform's hypervisor:

| Host | Hypervisor | How the daemon runs | Status |
|---|---|---|---|
| Linux x86_64 or ARM64 | KVM | `jerboad` as a systemd service of an unprivileged user (installer), or by hand | stable (x86_64 installer) |
| macOS 26+ on Apple Silicon | Hypervisor.framework | a launchd job of your user, started by Jerboa Desktop or `jerboa daemon start` | preview |
| Windows x86_64 | Windows Hypervisor Platform | `jerboad.exe` as a process of your user, started by the CLI or Jerboa Desktop | preview |

- `jerboa` talks to `jerboad` over a Unix socket (or, with the Linux
  installer, loopback TCP with a token).
- A release ships the runtime it was tested with: Spark 0.2.1 (`spark.lock`),
  and the Rust kernel and `burrow` 0.2.0 (`rust-kernel.lock`). The installer
  and the desktop apps put them beside `jerboad`.
- Images run the Rust kernel, the only kernel Jerboa builds and boots. There is
  no x86 emulation: an image runs on a host of its own architecture.

See [Windows]({% link windows.md %}) and
[Using Jerboa on macOS]({% link macos-guide.md %}) for what differs there.

## Coming from 0.64.0 or earlier

Jerboa restarted at 0.1.0 on Spark and the Rust kernel. The earlier line (up
to 0.64.0) ran a C kernel on QEMU or Firecracker, and on Windows inside a WSL2
distro; there is no upgrade from it:

- back up what you need, then remove the old installation with its own
  uninstaller (on Linux, `install.sh --uninstall` of that version, which also
  removes Firecracker and the `jerboa_guard` nftables tables the new one does
  not know about; on Windows, uninstall the old Jerboa Desktop);
- install 0.1.0 as below and rebuild your images: an image of the C kernel
  (manifest schema 1) is refused with a message to rebuild it, `jerboa pull`
  refuses a C-kernel recipe, and a volume of the C kernel's file system (TFS)
  is refused when a VM mounts it.

Gone with the old line: `jerboad --hypervisor`, `jerboa kernel`,
`jerboa daemon install|reinstall|uninstall`, `jerboa build --kernel`,
`jerboa network create --driver`, network bridges and `~/.jerboa/tools`.

## Prerequisites

### Linux

Required for native execution:

- Linux with `/dev/kvm`, readable and writable by the user that runs the
  daemon (usually through the `kvm` group). The daemon needs no root and no
  network capabilities
- for the installer: Debian or Ubuntu with systemd, on x86_64. Other
  distributions, and ARM64 hosts, run a daemon built from source
- for `--cpu-shares` and `--memory-max`: cgroup v2 with the `cpu` and `memory`
  controllers delegated to the daemon's cgroup (the installer's unit does it)
- Go `1.27+` only if you build the CLI and the daemon from source

### Windows

Required:

- Windows 10 1809 or later, Windows 11 or Windows Server 2022/2025, x86_64
- virtualization turned on in the firmware (nested virtualization in a VM)
- the **Windows Hypervisor Platform** feature. Jerboa Desktop's installer
  turns it on; without Desktop, turn it on once as administrator:
  `Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All`,
  then restart

See [Windows]({% link windows.md %}).

### macOS

Required:

- a Mac with Apple Silicon (Intel Macs are not supported)
- macOS 26 or newer

---

## Install

### macOS Apple Silicon

On macOS 26+, download the release's Jerboa Desktop DMG
(`https://releases.jerboa.dev/desktop/vVERSION/jerboa-desktop-VERSION-macos-arm64.dmg`),
move the app to Applications and open it. It bundles the CLI, the daemon,
Spark, the Rust kernel and `burrow`, starts the daemon and offers to add
`jerboa` to `/usr/local/bin`.

The DMG is not signed or notarized by Apple yet, so macOS blocks the first
launch: allow it in **System Settings → Privacy & Security → Open Anyway**.

`install.sh` does not install on macOS yet: its macOS path needs a signed
installer package, which releases do not publish. For step-by-step
instructions and the differences from Linux, see
[Using Jerboa on macOS]({% link macos-guide.md %}). To build from source, see
[Spark on macOS]({% link macos-spark.md %}).

### Linux

For a native Linux host, the repo ships a one-shot installer:

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo bash
jerboa status
```

From a checkout, `sudo scripts/install.sh` is the same script. It takes
`--version latest|X.Y.Z` (default `latest`) and needs Debian or Ubuntu with
systemd on x86_64, and `/dev/kvm`: without it the installer stops before
changing anything, because Spark runs guests on KVM only. A pinned version
is passed after `-s --` when the script is piped:

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo bash -s -- --version 0.1.0
```

What it sets up:

- the packages it uses itself, with `apt` (`curl`, `jq`, `minisign`, `kmod`,
  `ca-certificates`), and `/etc/modules-load.d/jerboa-kvm.conf` so the `kvm`
  module loads at boot
- `jerboa` and `jerboad` in `/usr/local/bin`, checked against the release's
  signed manifest (which must be signed for the stable channel, also with
  `--version X.Y.Z`)
- Spark, the Rust kernel (`jkernel`) and `burrow` in
  `/usr/local/libexec/jerboa`, each refused unless its SHA-256 is the one the
  installer pins for that release
- jerboa's `LICENSE` and `NOTICE` and the license texts of the Go modules in
  `jerboa` and `jerboad` (`THIRD_PARTY_LICENSES-go.txt`), in
  `/usr/local/share/doc/jerboa`, checked against the release's signed
  inventory
- a system user `jerboa` (home `/var/lib/jerboa`, in the `kvm` group) that
  the daemon runs as. It is not root, and its only capability is
  `CAP_NET_BIND_SERVICE`, so that a port below 1024 can be published: guest
  networks run on a switch in user space and change nothing on the host.
  The unit delegates the `cpu` and `memory` cgroup controllers to the service
  (`Delegate=cpu memory`): `--cpu-shares` and `--memory-max` put each VM's
  Spark in a cgroup below the service's own
- the service `jerboad.service`, listening on `tcp://127.0.0.1:7890`. Because
  every local process can reach loopback, the daemon requires a token, kept in
  `/etc/jerboa/daemon.env` (`0640`, `root:jerboa`). The daemon's data
  (images, VMs, volumes, snapshots) is under `/var/lib/jerboa/.jerboa`
- `~/.jerboa/config.toml` for the user who ran `sudo`, with that endpoint and
  token, so `jerboa` works at once. An existing config file is left untouched:
  set `[daemon] endpoint` and `token` in it yourself. Other users of the
  machine need the same two lines

Environment variables change the defaults:

| Variable | Default | Meaning |
|---|---|---|
| `JERBOA_PORT` | `7890` | The daemon's loopback TCP port |
| `RELEASE_BASE` | `https://releases.jerboa.dev` | The release origin |

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo JERBOA_PORT=7900 bash
```

Read the daemon's log with `journalctl -u jerboad`, and restart it with
`sudo systemctl restart jerboad`. The service starts `jerboad` with
`--host`, `--spark-bin`, `--jerboa-kernel` and `--burrow`; to give it other
flags (metrics, the dashboard, `--memory-reclaim=false`, ...), override its
`ExecStart` with `sudo systemctl edit jerboad`, keeping those four.

If you are building from source instead:

```bash
git clone https://github.com/JerboaVM/jerboa.git
cd jerboa
make build
```

Artifacts are written to `dist/`. `make build` builds both binaries; use
`make build-cli` or `make build-daemon` for one side, or `make -j2 build` to
build both in parallel. Source builds use `-trimpath`. See
[Running the daemon by hand](#running-the-daemon-by-hand) for the runtime a
daemon built from source needs.

### Windows

Download the release's Jerboa Desktop installer
(`https://releases.jerboa.dev/desktop/jerboa-desktop-setup-VERSION.exe`)
and run it. It installs for every user of the machine, in
`C:\Program Files\Jerboa Desktop`, carries `jerboa.exe`, `jerboad.exe`,
`spark.exe`, `burrow.exe` and the Rust kernel in its `resources\bin`
directory, puts that directory on the `PATH`, and turns on the Windows
Hypervisor Platform, asking to restart Windows when that needs it. The
installer is not Authenticode-signed yet, so SmartScreen may warn before it
runs; check its SHA-256 against the signed release manifest first (see
[Verifying a download](https://github.com/JerboaVM/jerboa/blob/main/SECURITY.md#verifying-a-download)).
Open a new terminal and check the machine:

```powershell
jerboa doctor
```

Without Desktop, a zip distribution with `install.ps1` installs the same
files for your user only; it is not part of the signed release. See
[Windows]({% link windows.md %}#install).

---

## First Start

### Linux daemon

A machine set up with the installer already runs the daemon as a service (see
[Install](#linux-1)); nothing below is needed there.

#### Running the daemon by hand

A daemon built from source, or one on a distribution the installer does not
support (ARM64 included), needs the runtime the release pins: Spark, the Rust
kernel and `burrow`. From the checkout, fetch them for this host; each is
refused unless its SHA-256 is the one in `spark.lock` or `rust-kernel.lock`:

```bash
scripts/spark.sh ~/.jerboa-runtime         # ~/.jerboa-runtime/spark
scripts/rust-kernel.sh ~/.jerboa-runtime   # jkernel-x86_64.boot, jkernel-aarch64.boot, burrow
```

Then run the daemon as your user, and point the CLI at it:

```bash
R=~/.jerboa-runtime
dist/jerboad --host unix://$HOME/.jerboa/jerboad.sock \
  --spark-bin $R/spark --jerboa-kernel $R/jkernel-$(uname -m).boot --burrow $R/burrow
dist/jerboa config set daemon.endpoint unix://$HOME/.jerboa/jerboad.sock
```

Without those flags, `jerboad` looks for `spark` on the `PATH` (else beside
itself), for the kernel as `jkernel` beside itself, and for `burrow` beside
itself (else on the `PATH`). It refuses to start, saying why, on a host where
Spark cannot run (no `/dev/kvm`, or no permission to open it). Its default
endpoint, `/var/run/jerboad.sock`, is writable only by root, so a daemon run
by hand listens in your home directory and the CLI is pointed at it.

A daemon run from a login shell has no delegated cgroup: it runs VMs, but
refuses `--cpu-shares` and `--memory-max` and says how to delegate one
(a systemd unit with `Delegate=cpu memory`, or `systemd-run -p Delegate=yes`).

A second daemon pointed at an endpoint that another one is serving refuses to
start (`a daemon is already listening on ...`).

Useful daemon flags:

```bash
(umask 077; mkdir -p ~/.jerboa; openssl rand -hex 32 > ~/.jerboa/observability-token)
jerboad \
  --host unix://$HOME/.jerboa/jerboad.sock \
  --metrics-addr 127.0.0.1:9090 \
  --ui-addr 127.0.0.1:8080 \
  --observability-token-file ~/.jerboa/observability-token \
  --vm-store sqlite
```

The dashboard needs that token even on `127.0.0.1`, because every local user
can reach loopback: open `http://127.0.0.1:8080/ui` and sign in with the
contents of the file. Prometheus sends it as `Authorization: Bearer <token>`.
Other flags: `--memory-reclaim=false` keeps the memory guests free instead of
returning it to the host, `--spark-security POLICY.json` replaces the default
outbound policy, and `--snapshot-max-count`/`--snapshot-max-bytes` bound the
snapshot store. `jerboad --help` lists them all.

### Windows daemon

The native daemon runs as your user, detached from the terminal, and logs to
`%USERPROFILE%\.jerboa\jerboad.log`:

```powershell
jerboa daemon start
jerboa daemon status
jerboa daemon logs -f
```

The Windows client also starts the daemon for daemon-backed commands when
nothing answers on the default endpoint, and Jerboa Desktop starts it when it
opens.

### macOS daemon

The Jerboa Desktop app starts the daemon when it opens. From the terminal:

```bash
jerboa daemon start
jerboa daemon status
```

The daemon is a launchd job of your user (`dev.jerboa.daemon`, no `sudo`)
that runs while you are logged in and logs to `~/.jerboa/jerboad.log`. It does
not start automatically at login yet.

On macOS and Windows, `jerboa daemon start` takes `--metrics-addr`,
`--ui-addr`, `--trace-addr` and `--log-format` and remembers them in
`~/.jerboa/config.toml` (see `jerboa config --help`); `jerboa daemon restart`
applies a change.

---

## Build An Image

`jerboa build` requires a reachable daemon, which writes the image's file
system with `burrow mkfs` (an image of the Rust kernel: manifest
`schemaVersion` 2, `"kernel": "jerboa"`) and warns of the system calls the
program makes that the kernel does not have. If unikernels are new to you, read
[Build Concepts]({% link build-concepts.md %}) first — it explains the
one-process model, packages, and everything `unikernel.toml` can do.

### Scaffold a project

```bash
jerboa init
```

`jerboa init` detects the project language and writes a fully commented
`unikernel.toml` documenting every field and its pitfalls. Use `--lang raw`
for package-driven builds (databases, prebuilt binaries).

### From a Go project

```bash
jerboa build examples/hello --name hello --lang go
```

Go source builds use size-oriented defaults (`-trimpath` and stripped linker
flags) unless later custom build args override them.

### From a source directory with auto-detection

```bash
jerboa build examples/flaskapp --name flaskapp --port 8080
jerboa build examples/nextapp --name nextapp --port 3000 --allow-build-network
```

Supported build modes:

- `go`
- `node`
- `python`
- `rust`
- `raw`

Runtime packages (the Node/Python runtimes, database servers, shared
libraries) come from the **ops ecosystem by default** (`--pkg-source ops`);
`unikernel.toml` can override build/run defaults, declare packages
(`pkgs = [...]`), and run pre-build steps.

Before assembling the image, the build runs **preflight checks** (is the
program a bootable Linux ELF? are all its shared libraries in the image?) and
aborts with an explanation and a fix hint when something would fail at boot.
Add `--smoke` to also boot the image once right after building and scan its
output for known failure signatures:

```bash
jerboa build examples/flaskapp --name flaskapp --port 8080 --smoke
```

### From a prebuilt static ELF

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o hello ./examples/hello
jerboa build ./hello --name hello
```

The binary is a Linux ELF of the host's architecture (`GOARCH=arm64` on an
Apple Silicon Mac or an ARM64 Linux host), even on macOS and Windows.
`--platform linux/amd64` or `linux/arm64` builds for another one, to push.

If a build or a boot fails, check [Troubleshooting]({% link troubleshooting.md %})
— it decodes every common error message.

---

## Run A VM

```bash
jerboa run hello:latest
jerboa ps
jerboa logs <vm-id>
```

Attach to serial output:

```bash
jerboa run hello:latest --attach
```

Follow buffered logs:

```bash
jerboa logs <vm-id> -f
```

---

## Networking And Ports

Publishing a port is one flag, as with `docker run`:

```bash
jerboa run myapp:latest -p 8080:80 --name web
```

On Linux the published port reaches the VM through a managed network.
Without `--network`, the VM joins the `default` network, which the daemon
creates the first time it is needed (see
[The default network]({% link cli-reference.md %}#the-default-network)). Create
a network of your own to keep a group of VMs together and apart from the rest:

```bash
jerboa network create app
jerboa run myapp:latest --network app -p 8080:80 --name web
jerboa dns list --network app
```

Joining a network assigns the VM a guest IP automatically: the daemon's IPAM
hands out the next free address from the network's subnet. Pass `--ip` only
when you need a fixed address. Set the subnet yourself, then choose an address
inside it:

```bash
jerboa network create pinned --subnet 192.168.77.0/24
jerboa run myapp:latest --network pinned --ip 192.168.77.10 -p 8080:80
```

Without `--subnet`, a network gets the next `/24` of `10.100.0.0/16` that
neither another Jerboa network nor one of the host's own networks uses. An
explicit `--subnet` is refused when it overlaps another Jerboa network. Guest
networks live inside the daemon and add no address or route to the host.

Important (Linux):

- `-p/--port` without `--network` uses the `default` network
- `--network none` runs a VM without any network, even when its image has
  `[run] ports` (they are then not published); macOS and Windows refuse it,
  since every VM there has a user-mode network of its own
- the daemon's userspace forwarder publishes TCP and UDP ports
  (see [Published ports on Linux]({% link cli-reference.md %}#published-ports-on-linux))

**macOS and Windows:** every VM has a user-mode network of its own, so `-p`
works without `--network`, for TCP and UDP; `--network NAME` puts it on a
Jerboa network as on Linux. A port that is already taken fails `jerboa run`
(`spark boot failed: ... Address already in use`). See
[Networking on macOS]({% link macos-guide.md %}#networking-and-ports).

### Publish bind address

By default a published port listens on **all interfaces** (`0.0.0.0`), so it is
reachable from the LAN. To restrict a port to the local host, prefix the mapping
with a bind address, Docker-style:

```bash
jerboa run myapp:latest --network app -p 127.0.0.1:8080:80   # localhost only
jerboa run myapp:latest --network app -p 8080:80             # all interfaces
```

Ports baked into an image (`[run] ports` in `unikernel.toml`) always publish on
`127.0.0.1`, whatever bind address the manifest gives; pass `-p` to publish them
elsewhere.

### Network isolation

A network is a switch inside the daemon, on every platform, and each VM
connects to it through Spark's user-mode networking. The daemon needs no root
and changes nothing on the host: no bridge, no TAP device, no firewall rules
and no routes. Guests are IPv4 only.

VMs join only networks created with `jerboa network create`, or the
`default` network the daemon creates. Guests on the same network reach each
other by address or name; a guest reaches another guest by its address or
name on a shared network, not through a port published on the host. Hosts
outside reach guests only through published ports.

By default a guest opens connections to public addresses only: the host, its
gateway included, and private, shared and link-local addresses are refused, so
the LAN, VPNs, Docker networks and cloud metadata endpoints are out of reach.
Start the daemon with `--spark-security POLICY.json` to replace that default;
the policy format is described in
[Restricting or widening outbound access]({% link macos-guide.md %}#restricting-or-widening-outbound-access).

**macOS and Windows:** a VM run without `--network` has a user-mode network
of its own in Spark, which serves its published ports on the host itself, on
`0.0.0.0` unless a bind address is given, so `http://localhost:8080` reaches a
VM run with `-p 8080:80`.

---

## Service Discovery (Guest DNS)

VMs on the same network resolve each other by name. The daemon runs a small DNS
server that answers from live VM state, so an app can connect to a peer by its
VM/service name instead of a hardcoded IP:

```bash
jerboa network create app
jerboa run mysql:latest   --network app --name db -p 3306:3306
jerboa run myapp:latest   --network app --name web -p 8080:8080 -e DB_HOST=db
# inside `web`, the hostname `db` resolves to the db VM's IP
```

How it works:

- each image bakes an `/etc/resolv.conf` pointing at a fixed resolver address the
  daemon owns; guests reach it through their default gateway
- queries are scoped by source IP, so `db` resolves to the `db` VM **on the
  caller's own network**
- names match in any letter case (`DB`, `db.APP`), as DNS names do; a name of
  the caller's network (VM name, ID or alias, shared aliases included) is
  answered by the daemon for every record type and never forwarded: a type
  the VM has no record of gets an empty answer
- a name that several running VMs share, such as an alias given to every
  replica of a service, is answered with all their addresses, in an order
  that rotates between questions and with at most 16 per answer
- a name can carry the caller's own network: from a VM on `app`, `db.app` is
  `db`, with the network name as you wrote it (in a compose file too). The
  suffix never reaches into another network
- names the daemon does not own are forwarded to an upstream resolver
  (`1.1.1.1:53`), so ordinary internet lookups still work. Start the daemon
  with `JERBOA_DNS_UPSTREAM=<host:port>` to use another resolver, or with the
  variable set empty to forward nothing, for a host without internet access. A guest can have a limited number of
  forwarded questions outstanding; beyond that its further forwarded questions
  are dropped (DNS clients retry), while names of its network are still
  answered
- the same mechanism powers `compose` — services connect to each other by
  service name (see [Compose]({% link compose.md %}))

Inspect the records the resolver would return:

```bash
jerboa dns list --network app
jerboa dns resolve db --network app
```

---

## Volumes

```bash
jerboa volume create data --size 1G
jerboa run myapp:latest -v data:/var/data
jerboa volume inspect data
```

A fresh volume is empty — mounting it over a path that has baked data (e.g. a
pre-initialized database) shadows that data. Create and seed in one step:

```bash
jerboa volume create pgdata --size 1G --seed-pkg eyberg/postgresql:11.3.0 --src /db
jerboa network create pgnet
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

See [Build Concepts → Volumes And Seeding]({% link build-concepts.md %}#volumes-and-seeding) for
why seeding is needed.

---

## Snapshots

A running VM on a named network can be snapshotted and later restored in
place, volumes included, on Linux, macOS and Windows:

```bash
jerboa network create app
jerboa volume create data
jerboa run myapp:latest --network app --name web -v data:/data
jerboa snapshot create web before-upgrade
jerboa stop --force web
jerboa snapshot restore web before-upgrade
```

A graceful `jerboa stop` writes to the volumes as the guest unmounts them, so
a later restore is refused (`a volume changed since the snapshot`): stop a VM
you mean to restore with `--force`, or restore with
`--discard-volume-changes`, which puts the snapshot's copy of each writable
volume back first. Snapshots are refused on ARM64 hosts whose VMs get a GICv2
(Raspberry Pi 4 and 5). See [Snapshots]({% link snapshots.md %}).

---

## Registry

Images are pushed to and pulled from a registry (`registry.jerboa.dev` by
default) as a recipe: the disk in chunks of 1 MiB, of which `push` uploads
only those with data that the registry lacks, and `pull` writes them in place
and checks the disk against its digest. A signed image is pulled only if its
Sigstore signatures verify, before anything is downloaded:

```bash
jerboa login
jerboa tag myapp:latest <namespace>/myapp:latest
jerboa push <namespace>/myapp:latest
jerboa pull <namespace>/myapp:latest
jerboa run <namespace>/myapp:latest   # pulls it first when it is not stored here
```

See [Image registry]({% link registry.md %}).

---

## Compose

Compose stack:

```bash
jerboa compose up stack.yaml
jerboa compose ps stack.yaml
jerboa compose logs stack.yaml api
jerboa compose down stack.yaml --volumes
```

---

## Checking and cleaning up

```bash
jerboa doctor                   # is this machine, the daemon and its data in order?
jerboa system df                # disk space by kind, and how much nothing uses
jerboa system prune --dry-run   # what a cleanup would remove
jerboa system prune             # remove what nothing refers to any more
```

`doctor` changes nothing and says what to do about each problem. `system
prune` removes only what you can no longer name unless you add `--vms`, `-a`
or `--volumes`; it lists what it will remove and asks first. See
[Maintenance commands]({% link cli-reference.md %}#maintenance-commands).

---

## Updating

Update the CLI and the daemon together: they must speak the same wire protocol
(3 today), and the CLI reports a mismatch instead of sending commands the
daemon would misread. Spark, the Rust kernel and `burrow` update with them:
each release pins the ones it was tested with. There is no upgrade from 0.64.0
or earlier (see [Coming from 0.64.0 or earlier](#coming-from-0640-or-earlier)).

The CLI has no self-update command. How you update depends on the platform:

- **Linux** — run the installer again (`curl -fsSL https://jerboa.dev/install.sh | sudo bash`);
  it keeps the daemon's token, its data and your config. A daemon built from
  source is rebuilt, and its runtime fetched again with `scripts/spark.sh`
  and `scripts/rust-kernel.sh`.
- **macOS** — Jerboa Desktop offers the update of the signed stable channel
  and updates itself; or download the newer DMG and replace the app in
  Applications. The CLI and daemon update with it.
- **Windows** — Jerboa Desktop downloads an update the signed stable manifest
  names, checks its SHA-256, and installs it when you restart the app; or
  run the newer installer. Without Desktop, unpack the newer zip and run its
  `install.ps1` again; it stops the running daemon before it replaces the
  files.

Check what you have against the latest published release with `jerboa version`:

```bash
jerboa version          # installed CLI and daemon vs the latest release of every component
```

---

## Uninstalling

Uninstalling removes Jerboa and everything it stored: images, VMs, volumes,
snapshots, registry credentials and settings. Back up what you need first.

- **Windows** — uninstall Jerboa Desktop from **Settings → Apps**: it stops
  the daemon and its VMs, removes the engine and its `PATH` entry, and
  deletes `%USERPROFILE%\.jerboa` of the user who runs the uninstaller.
  Without Desktop, run `jerboa daemon stop`, then delete
  `%LOCALAPPDATA%\Programs\Jerboa` and `%USERPROFILE%\.jerboa`, and remove
  `%LOCALAPPDATA%\Programs\Jerboa` from your user `PATH`. `install.ps1` has no
  uninstall mode.
- **macOS** — in Jerboa Desktop, open **Settings → Uninstall**. Moving the app
  to the Trash instead leaves the engine's service, `~/.jerboa` and the
  commands in `/usr/local/bin` behind.
- **Linux** — run the installer with `--uninstall`:

  ```sh
  curl -fsSL https://jerboa.dev/install.sh | sudo bash -s -- --uninstall
  ```

  It stops and removes the `jerboad` service, the binaries,
  `/usr/local/libexec/jerboa` (Spark, the kernel and burrow), the `jerboa`
  system user, `/var/lib/jerboa`, `/etc/jerboa` and your `~/.jerboa`. Add
  `--keep-data` to remove only the programs and the service. Packages the
  installer added with `apt` (curl, jq, minisign…) are left in place.

---

## Next

- [Build Concepts]({% link build-concepts.md %})
- [Using Jerboa on macOS]({% link macos-guide.md %})
- [Windows]({% link windows.md %})
- [Image registry]({% link registry.md %})
- [Snapshots]({% link snapshots.md %})
- [CLI Reference]({% link cli-reference.md %})
- [Compose]({% link compose.md %})
- [Architecture]({% link architecture.md %})
- [Observability]({% link observability.md %})
- [Troubleshooting]({% link troubleshooting.md %})
