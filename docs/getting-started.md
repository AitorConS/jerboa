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

Jerboa currently runs in three ways:

- **Linux host**: `jerboa` talks to a native `jerboad` process over a Unix socket.
- **Windows host** (preview): `jerboa.exe` and `jerboad.exe` run natively, and VMs run on Spark over the Windows Hypervisor Platform. See [Windows]({% link windows.md %}). The dedicated WSL2 distro of earlier releases remains available with `jerboa config set daemon.backend wsl`.
- **macOS on Apple Silicon** (development preview): `jerboa` and `jerboad` run natively on the Mac, and VMs use Apple's Hypervisor.framework. See [Using Jerboa on macOS]({% link macos-guide.md %}).

Notes:

- Every platform runs VMs on Spark, Jerboa's own Firecracker-compatible VMM: KVM on Linux, Hypervisor.framework on macOS (bundled), the Windows Hypervisor Platform on Windows.
- Linux runs images of the Rust kernel only (`jerboa build --kernel jerboa`, the default there); the C kernel boots on macOS only.
- Native Windows runs images of the Rust kernel only (`jerboa build --kernel jerboa`, the default there); the WSL2 backend runs both kernels.

## Prerequisites

### Linux

Required for native execution:

- Linux with `/dev/kvm`, readable and writable by the user that runs the
  daemon (usually through the `kvm` group). The daemon needs no root and no
  network capabilities
- Spark (`spark` on `PATH` or beside `jerboad`), the Rust kernel (`jkernel`
  beside `jerboad`) and `burrow` (on `PATH`), which makes Rust-kernel images
- Go `1.25+` only if you build the CLI from source

### Windows

Required for the native daemon (the default):

- Windows 10 1809 or later, Windows 11 or Windows Server 2022/2025, x86_64
- virtualization turned on in the firmware (nested virtualization in a VM)
- the **Windows Hypervisor Platform** feature, turned on once as administrator:
  `Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All`,
  then a restart

For the WSL2 backend instead: WSL2, with nested virtualization for
KVM. See [Windows]({% link windows.md %}).

### macOS

Required:

- a Mac with Apple Silicon
- macOS 26 or newer

---

## Install

### macOS Apple Silicon

On macOS 26+, download the release's Jerboa Desktop DMG
(`https://releases.jerboa.dev/desktop/vVERSION/jerboa-desktop-VERSION-macos-arm64.dmg`),
move the app to Applications and open it. It bundles the CLI, the daemon and
the Spark runtime, starts the daemon and offers to add `jerboa` to
`/usr/local/bin`.

The DMG is not signed or notarized by Apple yet, so macOS blocks the first
launch: allow it in **System Settings → Privacy & Security → Open Anyway**.

`install.sh` does not support macOS yet. For step-by-step instructions and the
differences from Linux, see [Using Jerboa on macOS]({% link macos-guide.md %}).
To build from source, see [Spark on macOS]({% link macos-spark.md %}).

### Linux

For a native Linux host, the repo ships a one-shot installer:

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo bash
jerboa status
```

From a checkout, `sudo scripts/install.sh` is the same script. It takes
`--version latest|X.Y.Z` (default `latest`) and needs Debian or Ubuntu with
systemd on x86_64.

What it sets up:

- `jerboa` and `jerboad`, checked against the release's signed manifest (which
  must be signed for the stable channel, also with `--version X.Y.Z`), plus
  QEMU and Firecracker
- jerboa's `LICENSE` and `NOTICE` and the license texts of the Go modules in
  `jerboa` and `jerboad` (`THIRD_PARTY_LICENSES-go.txt`), in
  `/usr/local/share/doc/jerboa`, checked against the release's signed
  inventory. The kernel's third-party license texts land as
  `THIRD_PARTY_LICENSES` next to the kernel files when Jerboa downloads them
- a system user `jerboa` (home `/var/lib/jerboa`, in the `kvm` group when the
  host has `/dev/kvm`) that the daemon runs as: it is not root, and it holds
  only the network capabilities it needs (`CAP_NET_ADMIN`, `CAP_NET_RAW`,
  `CAP_NET_BIND_SERVICE`)
- the service `jerboad.service`, listening on `tcp://127.0.0.1:7890`. Because
  every local process can reach loopback, the daemon requires a token, kept in
  `/etc/jerboa/daemon.env` (`0640`, `root:jerboa`)
- `~/.jerboa/config.toml` for the user who ran `sudo`, with that endpoint and
  token, so `jerboa` works at once. An existing config file is left untouched:
  set `[daemon] endpoint` and `token` in it yourself. Other users of the
  machine need the same two lines

Environment variables change the defaults:

| Variable | Default | Meaning |
|---|---|---|
| `HYPERVISOR` | `auto` | `auto` picks Firecracker where `/dev/kvm` exists and QEMU otherwise; `firecracker` fails without KVM; `qemu` |
| `JERBOA_PORT` | `7890` | The daemon's loopback TCP port |
| `FIRECRACKER_VERSION`, `FC_ARCH` | `v1.17.0`, `x86_64` | The Firecracker release to install. Anything other than the defaults also needs `FIRECRACKER_SHA256`, the SHA-256 of its archive |
| `RELEASE_BASE` | `https://releases.jerboa.dev` | The release origin |

```bash
curl -fsSL https://jerboa.dev/install.sh | sudo HYPERVISOR=qemu JERBOA_PORT=7900 bash
```

Read the daemon's log with `journalctl -u jerboad`, and restart it with
`sudo systemctl restart jerboad`.

If you are building from source instead:

```bash
git clone https://github.com/AitorConS/jerboa.git
cd jerboa
make build
```

Artifacts are written to `dist/`. `make build` builds both binaries; use
`make build-cli` or `make build-daemon` for one side, or `make -j2 build` to
build both in parallel. Source builds use `-trimpath`; `distro/build.sh` also
builds `jerboad` with `-s -w`, making the WSL rootfs artifact about 9 MiB
smaller.

### Windows

Unpack the native distribution and run its installer as yourself (no
administrator): it copies `jerboa.exe`, `jerboad.exe`, `spark.exe`,
`burrow.exe` and the Rust kernel to `%LOCALAPPDATA%\Programs\Jerboa` and puts
them on your PATH.

```powershell
powershell -ExecutionPolicy Bypass -File .\jerboa\install.ps1
jerboa doctor
```

The **Jerboa Desktop app** also installs the CLI. To use the WSL2 backend,
select it and import the dedicated distro that hosts the daemon:

```powershell
jerboa config set daemon.backend wsl
```


```powershell
jerboa daemon install
jerboa daemon start
jerboa daemon status
```

The desktop app can also manage this runtime for you from its GUI.
`jerboa daemon install --rootfs <tarball>` imports a locally built distro rootfs
instead of downloading the release artifact from the signed manifest.

---

## First Start

### Linux daemon

A machine set up with the installer already runs the daemon as a service (see
[Install](#linux)); nothing below is needed there. To run a daemon by hand,
for instance one built from source:

```bash
jerboad --host unix://$HOME/.jerboa/jerboad.sock
jerboa config set daemon.endpoint unix://$HOME/.jerboa/jerboad.sock
```

The daemon runs as your user: it only needs access to `/dev/kvm`. Its default
endpoint, `/var/run/jerboad.sock`, is writable only by root, so a daemon run
by hand listens in your home directory and the CLI is pointed at it.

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

### Windows daemon

The native daemon runs as your user, detached from the terminal, and logs to
`%USERPROFILE%\.jerboa\jerboad.log`:

```powershell
jerboa daemon start
jerboa daemon status
jerboa daemon logs -f
```

The Windows client starts the daemon for daemon-backed commands when needed,
with either backend. With `daemon.backend = wsl` the same commands manage the
daemon inside the WSL2 distro.

### macOS daemon

The Jerboa Desktop app starts the daemon when it opens. From the terminal:

```bash
jerboa daemon start
jerboa daemon status
```

The daemon runs as your user (no `sudo`) while you are logged in and logs to
`~/.jerboa/jerboad.log`. It does not start automatically at login yet.

---

## Build An Image

`jerboa build` requires a reachable daemon. If unikernels are new to you, read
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

On Linux and Windows the published port reaches the VM through a managed
network. Without `--network`, the VM joins the `default` network, which the
daemon creates the first time it is needed (see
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

On Linux, `network create` refuses a subnet that overlaps an address or route
the host already has. If your LAN uses `192.168.77.0/24`, pick another private
`/24`.

Important (Linux):

- `-p/--port` without `--network` uses the `default` network
- `--network none` runs a VM without any network, even when its image has
  `[run] ports` (they are then not published)
- the daemon's userspace forwarder publishes TCP and UDP ports
  (see [Published ports on Linux]({% link cli-reference.md %}#published-ports-on-linux))

**macOS:** `-p` works without `--network`, and both TCP and UDP ports are
forwarded. Spark VMs cannot reach the internet unless you allow it. See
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

### Network isolation (Linux)

A network on Linux is a switch inside the daemon, and each VM connects to it
through Spark's user-mode networking, as on macOS. The daemon needs no root and
changes nothing on the host: no bridge, no TAP device, no firewall rules and
no routes. Guests are IPv4 only.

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

**Windows / WSL2:** the daemon and the published port live inside the dedicated
`jerboa` WSL2 distro. With WSL2's default NAT networking the port is **not**
reachable at `localhost:<port>` on the Windows host — reach it at the distro IP
instead (the host shown by `jerboa daemon status`, e.g.
`http://<distro-ip>:8080`). To make `localhost` work like Docker Desktop, enable
mirrored networking by adding the following to `%USERPROFILE%\.wslconfig` and
running `wsl --shutdown`:

```ini
[wsl2]
networkingMode=mirrored
```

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
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

See [Build Concepts → Volumes And Seeding]({% link build-concepts.md %}) for
why seeding is needed.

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
daemon would misread.
Before upgrading existing Compose stacks, follow the [stack migration instructions]({% link compose.md %}#upgrading-existing-stacks).

The CLI has no self-update command. How you update depends on the platform:

- **Windows** — update through the **Jerboa Desktop app**, which bundles the CLI
  (on your PATH) and reconciles the WSL2 daemon/distro runtime for you.
- **Linux** — reinstall `jerboa`/`jerboad` yourself (rerun `scripts/install.sh`
  or rebuild from source).
- **macOS** — download the newer Jerboa Desktop DMG and replace the app in
  Applications; the CLI and daemon update with it.
- **kernel tooling** is managed separately through `jerboa kernel` and is also
  auto-downloaded on first VM boot when missing.

Check what you have against the latest published release with `jerboa version`:

```bash
jerboa version          # installed CLI/kernel vs latest of every component
jerboa kernel check     # is a newer kernel available?
jerboa kernel update    # install the latest kernel toolchain
```

---

## Uninstalling

Uninstalling removes Jerboa and everything it stored: images, VMs, volumes,
snapshots, registry credentials and settings. Back up what you need first.

- **Windows** — uninstall **Jerboa Desktop** from Windows Settings. It removes
  the app, the `jerboa` WSL distro, the `.jerboa` folder in your user profile
  and the CLI from your PATH.
- **macOS** — in Jerboa Desktop, open **Settings → Uninstall**. Moving the app
  to the Trash instead leaves the engine's service, `~/.jerboa` and the
  commands in `/usr/local/bin` behind.
- **Linux** — run the installer with `--uninstall`:

  ```sh
  curl -fsSL https://jerboa.dev/install.sh | sudo bash -s -- --uninstall
  ```

  It stops and removes the `jerboad` service, its `jerboa_guard` nftables
  tables, the binaries, the `jerboa` system user, `/var/lib/jerboa`,
  `/etc/jerboa` and your `~/.jerboa`. Add `--keep-data` to remove only the
  programs, the service and the guard tables. Packages the installer added
  with `apt` (QEMU, iptables, nftables…) are left in place.

---

## Next

- [Build Concepts]({% link build-concepts.md %})
- [Using Jerboa on macOS]({% link macos-guide.md %})
- [CLI Reference]({% link cli-reference.md %})
- [Compose]({% link compose.md %})
- [Architecture]({% link architecture.md %})
- [Observability]({% link observability.md %})
- [Troubleshooting]({% link troubleshooting.md %})
