---
layout: default
title: Windows
description: "Run jerboa natively on Windows: jerboad.exe as a process of yours, VMs on Spark over the Windows Hypervisor Platform."
nav_order: 9
---

# Windows (native, preview)
{: .no_toc }

1. TOC
{:toc}

---

On Windows, `jerboad.exe` runs as a process of the user who starts it, and
each VM is a [Spark](https://github.com/JerboaVM/Spark) process on the
**Windows Hypervisor Platform** (WHP) that boots Jerboa's Rust kernel. There
is no Linux virtual machine, no WSL and no service in between. Nothing runs
as an administrator; turning on the Windows feature once (which Jerboa
Desktop's installer does) is the only step that needs one.

Jerboa 0.64.0 and earlier ran the daemon inside a WSL2 distro. There is no
upgrade from them: uninstall the old Jerboa Desktop, install 0.1.0 and
rebuild your images.

## What runs natively

| | Windows |
|---|---|
| Kernel | the Rust kernel only |
| Image architecture | x86_64 |
| `build`, `run -d`, `-e`, `-p`, `--name` | yes |
| `logs`, `stop` (SIGTERM to the program), `rm` | yes |
| Volumes (`-v name:/path`) | yes: a sparse disk file, formatted by `burrow`, kept across runs |
| Published ports | yes: on `0.0.0.0` unless a bind address is given, served by Spark's user-mode network (a VM without `--network`) or the daemon's switch (a VM on a Jerboa network); a port already taken fails `jerboa run` |
| Outbound traffic | public addresses, through Spark's user-mode network and the daemon's resolver |
| The program's exit code | in `jerboa logs` (`jk: exit N`), and followed by `--restart on-failure` |
| `network create`, `--network`, VM-to-VM traffic | yes: through Spark's relay to the daemon's switch (`spark netrelay`); VMs reach each other by address and by name, and reach public addresses |
| Snapshots | yes, of a VM on a named network, volumes included, as on macOS and Linux: see [snapshots]({% link snapshots.md %}) |
| Memory the guest frees | returned to Windows (virtio-balloon) when Spark announces memory reclaim, unless `jerboad --memory-reclaim=false` |
| `--emulate-x86` | no |
| Host CPU and memory limits (`--cpu-shares`, `--memory-max`) | no: refused |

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

Jerboa Desktop's Windows installer
(`https://releases.jerboa.dev/desktop/jerboa-desktop-setup-VERSION.exe`, the
`desktop` component's `windows-amd64` asset in the signed release manifest)
carries the whole engine (the files below, in
`C:\Program Files\Jerboa Desktop\resources\bin`, which it puts on the
machine's `PATH`) and turns on the Windows Hypervisor Platform itself, asking
to restart Windows when that needs it. It installs for all users and so asks
for elevation once; it is not Authenticode-signed yet, so SmartScreen may
warn: check its SHA-256 against the signed manifest
([SECURITY.md](https://github.com/JerboaVM/jerboa/blob/main/SECURITY.md#verifying-a-download)).
The app starts and stops the daemon with `jerboa daemon start|stop|restart`
like the CLI, and reaches its socket
through `jerboa daemon dial-stdio`, since its Node runtime cannot open a Unix
socket on Windows. The app updates itself only to a version the signed
stable manifest names, after checking the downloaded installer's SHA-256.
Updating or uninstalling the app stops the daemon and its VMs first;
uninstalling also deletes `%USERPROFILE%\.jerboa` (images, VMs, volumes,
credentials, settings) of the user who runs the uninstaller.

### Without Desktop

The zip distribution, made with `scripts/windows/package.sh` (see
[Building the distribution](#building-the-distribution)), is one zip holding
`jerboa.exe`, `jerboad.exe`, `spark.exe`, `burrow.exe` (makes images and volumes for the Rust kernel), `jkernel` (the
Rust kernel) and `install.ps1`. Unpack it and run, as yourself:

```powershell
powershell -ExecutionPolicy Bypass -File .\jerboa\install.ps1
```

It checks the files against `SHA256SUMS`, copies them to
`%LOCALAPPDATA%\Programs\Jerboa` and adds that directory to your `PATH`.
The daemon finds Spark, burrow and the kernel beside itself.

The zip is a preview and is not signed: releases do not publish it.
`SHA256SUMS` travels inside it, so on its own it only catches a damaged
copy. `package.sh` prints the SHA-256 of `SHA256SUMS`; whoever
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
- Each VM boots a copy of the kernel in its own temporary directory, not the
  installed file: Spark gives a VM access to its kernel by changing the
  file's access list, which a standard user cannot do to a kernel installed
  under Program Files.
- A stored image is hashed once and then trusted while its disk file keeps
  the same NTFS update sequence number, which no process can set back (Linux
  and macOS use the file's change time). On a volume without a USN journal
  the image is hashed again every time a VM starts from it.

## Building the distribution

The zip takes the Spark, `burrow` and kernel this version pins: Spark from
`spark.lock` (`spark-x86_64-pc-windows-msvc.tar.gz`), `burrow` and the kernel
from `rust-kernel.lock` (`burrow-VERSION-windows-x86_64.exe`,
`jerboa-kernel-VERSION-x86_64.boot`). On Windows, from Git Bash in a checkout
with Go, the fetch scripts download them and refuse any other bytes:

```bash
scripts/spark.sh rt              # rt/spark.exe
scripts/rust-kernel.sh rt        # rt/burrow.exe, rt/jkernel-x86_64.boot
scripts/windows/package.sh jerboa-windows-amd64.zip \
  rt/spark.exe rt/burrow.exe rt/jkernel-x86_64.boot
```

On another host, download those three assets from the releases of
[JerboaVM/Spark](https://github.com/JerboaVM/Spark/releases) and
[JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel/releases),
check each against the SHA-256 in the lock file (extract `spark.exe` from
the Spark archive), and pass them to `package.sh` the same way.
`package.sh` builds `jerboa.exe` and `jerboad.exe` itself, and refuses a
kernel that is not an x86_64 ELF.
