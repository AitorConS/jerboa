---
layout: default
title: Windows
description: "Run jerboa natively on Windows: jerboad.exe as a process of yours, VMs on Spark over the Windows Hypervisor Platform, no WSL2."
nav_order: 9
---

# Windows (native, preview)
{: .no_toc }

1. TOC
{:toc}

---

On Windows, `jerboad.exe` runs as a process of the user who starts it, and
each VM is a [Spark](https://github.com/AitorConS/spark) process on the
**Windows Hypervisor Platform** (WHP). There is no WSL2 distribution, no
Hyper-V virtual machine and no service in between. Nothing runs as an
administrator; turning on the Windows feature once is the only step that
needs one.

This is the default backend on Windows. The WSL2 distro of earlier releases
is still available as an alternative (see [The WSL2 backend](#the-wsl2-backend)).

## What runs natively

| | Native Windows |
|---|---|
| Kernel | the Rust kernel (`jerboa build --kernel jerboa`) only |
| Image architecture | x86_64 |
| `build`, `run -d`, `-e`, `-p`, `--name` | yes |
| `logs`, `stop` (SIGTERM to the program), `rm` | yes |
| Volumes (`-v name:/path`) | yes: a sparse disk file, formatted by `burrow`, kept across runs |
| Published ports | yes: served by Spark's user-mode network, on `0.0.0.0` unless a bind address is given |
| Outbound traffic | public addresses, through Spark's user-mode network and the daemon's resolver |
| The program's exit code | in `jerboa logs` (`jk: exit N`), and followed by `--restart on-failure` with a Spark that reports it (`program_exit_code` in its capabilities) |
| `network create`, `--network`, VM-to-VM traffic | yes: through Spark's relay to the daemon's switch (`spark netrelay`); VMs reach each other by address and by name, and reach public addresses |
| Snapshots | not verified on Windows |
| QEMU, `--emulate-x86`, C kernel images | no |
| Host CPU and memory limits | no |

The C kernel does not boot on WHP (Spark offers only the `v1` machine profile
there). On native Windows `jerboa build` therefore builds for the jerboa
kernel unless `--kernel` is given, and running an image of the C kernel fails
with the command that rebuilds it.

## Requirements

- Windows 10 1809 or later, Windows 11, or Windows Server 2022/2025, x86_64.
- Virtualization (Intel VT-x with EPT, or AMD-V) turned on in the firmware;
  in a cloud instance or a VM, nested virtualization.
- The **Windows Hypervisor Platform** feature. As administrator, once:

  ```powershell
  Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All
  ```

  then restart Windows. The *Hyper-V* feature itself is not needed.

`jerboa doctor` checks the last two and says what to do:

```text
[FAIL] virtualization  the Windows Hypervisor Platform feature is not installed: ...
       -> Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All (as administrator), then restart Windows
```

## Install

The distribution is one zip holding `jerboa.exe`, `jerboad.exe`, `spark.exe`,
`burrow.exe` (makes images and volumes for the Rust kernel), `jkernel` (the
Rust kernel) and `install.ps1`. Unpack it and run, as yourself:

```powershell
powershell -ExecutionPolicy Bypass -File .\jerboa\install.ps1
```

It checks the files against `SHA256SUMS`, copies them to
`%LOCALAPPDATA%\Programs\Jerboa` and adds that directory to your `PATH`.
The daemon finds Spark, burrow and the kernel beside itself.

The zip is a preview and is not signed: it is not part of the signed
release. `SHA256SUMS` travels inside it, so on its own it only catches a
damaged copy. `package.sh` prints the SHA-256 of `SHA256SUMS`; whoever
built the zip gives you that digest through a channel you trust, and you
pass it to the installer, which then refuses files that do not match:

```powershell
powershell -ExecutionPolicy Bypass -File .\jerboa\install.ps1 -SumsSha256 <digest>
```

## Use

```powershell
jerboa doctor
jerboa build .\server --name web          # an x86_64 Linux static binary
jerboa volume create data
jerboa run -d --name web -p 8080:8080 -e GREETING=hi -v data:/data web
curl http://localhost:8080/
jerboa logs web
jerboa stop web
```

The first command that needs the daemon starts it. `jerboa daemon
start|stop|restart|status|logs` manage it explicitly:

- it listens on `%USERPROFILE%\.jerboa\jerboad.sock`, a Unix socket whose
  access comes from the ACL of your profile directory, and authenticates
  clients with the token in `%USERPROFILE%\.jerboa\daemon.json`;
- its log is `%USERPROFILE%\.jerboa\jerboad.log`;
- its data (images, volumes, VM state) is under `%USERPROFILE%\.jerboa`;
- `%USERPROFILE%\.jerboa` and the socket get an ACL of their own that
  admits only you, SYSTEM and Administrators, wherever the profile is;
- it runs detached from the terminal that started it, and outside that
  terminal's job, so closing the terminal, an IDE or an SSH session leaves it
  running, until `jerboa daemon stop` or logoff.

`jerboa daemon stop` asks the daemon to shut down through its API and ends
it if it has not within 15 seconds; its VMs end with it, as on the other
platforms. VMs are separate Spark processes: if the daemon itself dies, they
keep running, and the next daemon adopts them.

## Differences from macOS and Linux

- Windows has no SIGTERM between processes. `jerboa stop` asks Spark, through
  its API, to shut the guest down: the program receives SIGTERM over the
  control channel and the VM ends when it exits (or after the grace period).
  Once the guest has gone, the daemon asks the Spark supervisor to quit
  (`Quit` action), and ends it with `TerminateProcess` if it does not.
- Disk space reported by `jerboa system df` counts volumes and VM disks at
  their full length: Windows does not report the allocated size of a sparse
  file through what the daemon reads.
- `jerboad` closes every directory it keeps state in (`--store`,
  `--snapshot-dir`, `--vm-disk-dir` and those beside the store) to you,
  SYSTEM and Administrators when it starts, since Windows has no file modes
  for its stores to check. A directory closed already is left as it is. One
  outside `%USERPROFILE%\.jerboa` that is open to others and already holds
  files is refused rather than closed, because closing it would change the
  access of every file in it, and those may not be jerboa's. Give jerboad a
  new or empty directory: it closes that one itself. A file another user put
  in a directory before it was closed stays theirs.
- A token file given to `jerboad` with `--auth-token-file` (or
  `--observability-token-file`) is refused when its ACL admits anyone but
  you, SYSTEM and Administrators, as a readable mode is on Unix. A file in
  your profile passes; one in a shared directory does not, and the error
  gives the `icacls` command that closes it.
- A stored image is hashed once and then trusted while its disk file keeps
  the same NTFS update sequence number, which no process can set back (Linux
  and macOS use the file's change time). On a volume without a USN journal
  the image is hashed again every time a VM starts from it.

## The WSL2 backend

```powershell
jerboa config set daemon.backend wsl
jerboa daemon install
jerboa daemon start
```

runs `jerboad` inside the dedicated `jerboa` WSL2 distro as earlier releases
did, with QEMU and Firecracker, the C kernel and every Linux feature
(networks, cgroup limits). `JERBOA_DAEMON_BACKEND=wsl|native` overrides the
setting for one command. `jerboa config unset daemon.backend` goes back to the
native daemon.

## Building the distribution

From any host with Go, Rust and [`cargo-xwin`](https://github.com/rust-cross/cargo-xwin):

```bash
# Spark (its repository)
cargo xwin build --release -p spark --target x86_64-pc-windows-msvc
# burrow and the kernel (the kernel repository)
cargo xwin build --release -p burrow --target x86_64-pc-windows-msvc
cargo xtask build --release --arch x86_64
# the zip (this repository)
scripts/windows/package.sh jerboa-windows-amd64.zip \
  path/to/spark.exe path/to/burrow.exe path/to/x86_64-unknown-none/release/jkernel
```
