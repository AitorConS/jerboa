---
layout: default
title: Using Jerboa on macOS
description: "Install and use jerboa on an Apple Silicon Mac: the CLI, the daemon and your VMs run natively through Apple's Hypervisor.framework."
nav_order: 9
---

# Using Jerboa on macOS
{: .no_toc }

Jerboa runs natively on Apple Silicon Macs. The CLI, the daemon and your VMs
run directly on macOS through Apple's Hypervisor.framework — there is no Linux
VM in between, no Docker Desktop and no Rosetta.

macOS support is a **development preview**. Most everyday workflows (build,
run, networks, volumes, Compose, logs and stats) work the same as on Linux, and
this page explains where the Mac behaves differently.

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## Requirements

- A Mac with Apple Silicon (M1 or newer).
- macOS 26 or newer.

Intel Macs are not supported, and there is no x86 emulation.

## Install

1. Download the Jerboa Desktop DMG for macOS from the release page
   (`jerboa-desktop-VERSION-macos-arm64.dmg`).
2. Open the DMG and drag **Jerboa Desktop** into **Applications**. If you open
   the app from anywhere else, it asks to move itself there, and it will not
   start the engine until it runs from Applications.
3. Open the app. Because the preview is not yet signed or notarized by Apple,
   macOS shows *"Jerboa Desktop" Not Opened*. Click **Done**, go to
   **System Settings → Privacy & Security**, scroll down and click
   **Open Anyway** next to the Jerboa Desktop message, confirm with your
   password, and open the app again. You only need to do this once per
   downloaded version.
4. When the engine starts for the first time, the app installs the `jerboa` and
   `jerboad` commands in `/usr/local/bin` so you can use Jerboa from the
   terminal. macOS asks for your administrator password. Existing commands that
   the app did not create (for example, from Homebrew) are left untouched.

Check the installation from a terminal:

```sh
jerboa status
jerboa version
```

The app is self-contained: it includes the CLI, the daemon, Spark, the Rust
kernel and `burrow`, the versions the release pins (`jerboa version` lists
them). You do not need Homebrew or Go to run images.

The `install.sh` script does not install on macOS yet (no release carries the
signed macOS package it needs) — use the DMG.

### Updating

When the app runs from Applications it can check the release channel and
install a newer version itself; otherwise download the newer DMG and replace
the app in Applications. The engine is updated together with the app. Stop
your running VMs first.

## The daemon

The Desktop app starts the daemon for you. From the terminal you can manage it
too:

```sh
jerboa daemon start
jerboa daemon status
jerboa daemon restart
jerboa daemon stop
```

- The daemon runs as your user (no `sudo`) and only while you are logged in.
- It does not start automatically at login yet; open the app or run
  `jerboa daemon start`. By default the app starts the engine when it opens
  (you can turn this off in **Settings**).
- Its log is at `~/.jerboa/jerboad.log`.
- Your data (images, volumes, snapshots and settings) lives in `~/.jerboa`.

## The engine: Spark

VMs run on Spark, Jerboa's own microVM monitor, on Apple's
Hypervisor.framework. It is the only engine, and it is included in the app.

- Boots ARM64 images of Jerboa's Rust kernel. Images built for the old C
  kernel (before 0.1.0) are refused: rebuild them.
- A VM has 1–8 vCPUs and 64–8192 MiB of RAM (what Spark declares).
- Outbound traffic reaches the public internet, not the Mac nor the local
  network; a policy file changes it (see
  [below](#restricting-or-widening-outbound-access)).
- Snapshots work for VMs on a named network, with or without volumes.
- Memory the program frees goes back to macOS about two seconds later
  (a `jerboad` started by hand with `--memory-reclaim=false` keeps it).

## Building images for the Mac

Your Mac runs **ARM64 Linux** unikernels. `jerboa build` targets ARM64
automatically on macOS, and packages such as the Node and Python runtimes are
downloaded in their ARM64 variant.

```sh
jerboa init
jerboa build . --name hello
jerboa run hello:latest -p 127.0.0.1:8080:8080
```

### Use Linux binaries, not macOS binaries

A unikernel runs a **Linux** program. A binary you compiled for macOS will not
boot, and Jerboa stops the build with an error such as:

```text
myapp is a macOS Mach-O executable, not a Linux ELF binary
```

Either point `jerboa build` at the source directory (Jerboa cross-compiles Go,
Rust, Node and Python projects for you), or build a Linux ARM64 binary yourself:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o myapp .
jerboa build ./myapp --name myapp
```

Node native addons and Python extensions without ARM64 Linux wheels also need to
be built for Linux; macOS builds of them cannot be copied into the image.

### When a package has no ARM64 version

Not every package in the catalog is available for ARM64. For example, the
PostgreSQL packages in the ops catalog are x86_64 only. You have three options:

- **Create your own ARM64 package** from a Linux ARM64 binary, with no Docker
  needed:

  ```sh
  jerboa pkg create myservice:1.0.0 ./myservice --platform linux/arm64
  ```

  You can also import one from an ARM64 Docker image with
  `jerboa pkg from-docker ... --platform linux/arm64`. See
  [Linux ARM64 packages]({% link packages-arm64.md %}).
- **Run it on a Linux machine** and connect your Mac to it (see
  [Using a Linux daemon from your Mac](#using-a-linux-daemon-from-your-mac)).

### x86_64 images

The Mac runs ARM64 images only: there is no x86 emulation. `jerboa run
--emulate-x86` fails with `x86 emulation is not available`. Rebuild the image
for `linux/arm64`, or run it on a Linux x86_64 machine.

## Networking and ports

Networking on the Mac is simpler than on Linux:

- **`-p` works without `--network`.** Every VM gets a private network by
  default, so you can publish ports straight away.
- **TCP and UDP** ports can both be published.
- A published port listens on **all interfaces** by default. Use
  `127.0.0.1:HOST:GUEST` to keep it local to your Mac.

```sh
jerboa run web:latest -p 127.0.0.1:8080:80
jerboa run dns:latest -p 5353:53/udp
```

Create a named network when VMs need to talk to each other. VMs on the same
network reach each other by name, and each VM gets an IP from the network's
subnet:

```sh
jerboa network create app --subnet 192.168.77.0/24
jerboa run postgres-arm64:latest --name db --network app --health-check tcp:5432
jerboa run backend:latest --network app -e DATABASE_HOST=db -p 127.0.0.1:8080:8080
```

Things to know:

- **Your Mac cannot reach a VM's IP directly.** Publish a port and use
  `localhost` instead. VMs reach each other by IP or name without restrictions.
- **A VM cannot reach services running on your Mac by default.** The network
  gateway address (the first address of a named network's subnet, or
  `10.0.2.2` on the default private network) maps to your Mac's `localhost`,
  but the default policy refuses it; the policy file below can allow it.
- A VM can join one network at a time.
- Health checks on a VM without `--network` need a published TCP port. On a named network, health checks work on any port.

### Restricting or widening outbound access

By default a VM reaches the **public internet** and resolves
external DNS names, but **not your Mac nor your local network**: private,
shared and link-local addresses are refused, and so is the Mac itself through
the VM's gateway. Traffic inside a named network and published ports always
work.

To decide yourself, write a policy file. It replaces the default entirely, so
it must list everything your VMs need:

```json
{
  "version": 1,
  "egress": [{"protocol": "tcp", "address": "203.0.113.10", "port": 443}],
  "dns": {"address": "1.1.1.1", "port": 53}
}
```

- `{"version": 1}` alone closes every outbound connection and external DNS.
- `"public_egress": true` keeps the public internet reachable beside the
  `egress` rules, for instance to also open one address of your local network.

Then restart the daemon with it:

```sh
JERBOA_SPARK_SECURITY=~/jerboa-policy.json jerboa daemon restart
```

Each rule allows one exact IPv4 address, protocol and port. Without
`public_egress`, allowing DNS does not allow connections to the addresses it
returns — add those as `egress` rules too. To let a VM reach a service on your Mac through the gateway, allow
`127.0.0.1` and that port. The policy applies to all VMs of the daemon, and you
need to pass the variable again each time you start the daemon from the terminal.

## Volumes and disks

Volumes work as on Linux and keep their data between runs. Everything a VM
writes outside a volume is lost when it stops.

```sh
jerboa volume create service-data --size 64M
jerboa run service:latest -v service-data:/data -p 127.0.0.1:8080:8080
```

A VM can mount up to seven volumes (what Spark declares). Disk IOPS and
throughput limits are supported.

`jerboa system df` shows how much disk the daemon's images, VMs, volumes and
build cache take, and `jerboa system prune` removes what nothing uses any
more. `jerboa doctor` checks the installation and the stored data. See
[Maintenance commands]({% link cli-reference.md %}#maintenance-commands).

## Stopping VMs

`jerboa stop` asks the guest to shut down, like pressing a power button. Your
application receives `SIGTERM`, and the kernel flushes its file systems before
powering off. If the VM has not stopped within about 35 seconds, it is forced
off. See [Spark shutdown on macOS]({% link macos-shutdown.md %}).

- Handle `SIGTERM` in your application if it keeps data in its own memory
  buffers (for example, a database that needs to checkpoint).
- `jerboa stop --force` stops the VM immediately and does not guarantee that
  recent writes reach the disk.
- A graceful stop writes to the VM's volumes as the guest unmounts them, which
  matters if you mean to restore a snapshot (see below).

## Resource limits

The Mac has no Linux cgroups, so CPU and memory limits are approximations
applied to the Spark process:

| Flag | Behaviour |
| --- | --- |
| `--cpus`, `--memory` | 1–8 vCPUs, 64–8192 MiB (what the VMM declares) |
| `--cpu-shares` | Lower or higher process priority; not a hard share |
| `--memory-max` | The VM is stopped if its resident memory exceeds the limit (checked every 100 ms) |
| Disk IOPS/BPS limits | 1–1000000 IOPS, 1 MiB/s–1 TiB/s |

`jerboa inspect` shows a warning when a limit is only approximate.

## Snapshots

You can save a running VM and later resume it exactly where it
was — memory, running processes, root disk and volumes included. This is handy for
skipping a slow start-up during local development.

```sh
jerboa snapshot create web warm-cache     # pause, save, resume
jerboa stop web
jerboa snapshot restore web warm-cache    # resume the stopped VM from the snapshot
jerboa snapshot ls
jerboa snapshot inspect warm-cache
jerboa snapshot rm warm-cache
```

Requirements and limits:

- The VM must be on a **named network** (`--network`).
- A VM with **volumes** is restored only while each volume still holds what
  the snapshot copied of it. A graceful `jerboa stop` writes to the volumes,
  so stop a VM you mean to restore with `jerboa stop --force`, or restore with
  `jerboa snapshot restore web warm-cache --discard-volume-changes`, which
  puts the snapshot's copy back in each writable volume and **discards
  everything written to it since**.
- A snapshot restores **the same VM** it was taken from, while that VM is
  stopped. It is not a way to clone VMs or move them to another Mac.
- The VM keeps its name, IP and published ports. Open TCP connections are
  dropped, so clients must reconnect.
- The VM is paused while the snapshot is taken.
- A snapshot is about as large as the VM's RAM plus its root disk plus its
  volumes. By default you can keep up to 16 snapshots and 32 GiB in total.
- Snapshots are stored in `~/.jerboa/snapshots` and contain the VM's memory,
  including environment variables and secrets. Treat them as sensitive.
- Snapshots are for local development, not backups.

More detail: [VM snapshots]({% link snapshots.md %}).

## Stats

`jerboa stats` and the Desktop app show CPU, memory, disk and network usage for
each VM. On the Mac these numbers are measured from the host:

- **CPU**: 100% equals one full core of your Mac.
- **Memory**: how much of your Mac's RAM the VM is actually using. It is not the
  `--memory` value you configured, nor the memory used inside the guest.
- **Network**: bytes sent and received by the VM, on both named networks and
  the default private network.

## Compose

Compose stacks work on the Mac, including networks, service discovery, health
checks, dependencies and volumes. Services can set a fixed IP and aliases:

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

Every image in the stack must be ARM64. Each
service can join one network.

## Using a Linux daemon from your Mac

If you need Linux behavior — cgroup resource limits or x86_64 images — run `jerboad` on a Linux machine and
use your Mac's CLI or Desktop app as the client. An SSH tunnel keeps the daemon
private:

```sh
ssh -N -L 17890:127.0.0.1:7890 linux-host
# In another terminal, with JERBOA_AUTH_TOKEN set to the Linux daemon's token:
jerboa --host tcp://127.0.0.1:17890 ps
```

To use the tunnel from the Desktop app, set **Settings → Endpoint override** to
`tcp://127.0.0.1:17890` and add the Linux daemon's token to
`~/.jerboa/config.toml`:

```toml
[daemon]
token = "<linux daemon token>"
```

Clear the endpoint override to return to the local engine.

## Known limitations

- Preview quality: tested on a limited set of Macs and macOS versions.
- The app is not signed with a Developer ID or notarized yet, and there is no
  `install.sh` or Homebrew install for macOS.
- The daemon does not start automatically at login.
- Your Mac cannot connect to VM IPs directly; use published ports.
- One network per VM.
- No x86 emulation. VMs reach the public internet but not the Mac nor the
  local network unless a policy file allows it.
- CPU and memory limits are approximate (process priority and a memory
  watchdog).
- After a daemon crash, running VMs are recovered, but their earlier console
  output is not, and their restart policy no longer applies.

For errors you may hit on the Mac, see
[Troubleshooting]({% link troubleshooting.md %}#macos-errors). To build Jerboa
for macOS from source, see [macOS Apple Silicon]({% link macos.md %}) and
[Spark on macOS]({% link macos-spark.md %}).
