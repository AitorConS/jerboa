# Kernel / Daemon Interface

The contract between the Nanos-derived kernel (`kernel/`) and the daemon,
`jerboad`, that boots it: what an image contains, how each backend loads the
kernel, how run-time settings reach the guest, where the console goes and how
a VM stops. The Go side lives in `internal/image`, `internal/tools`,
`internal/vm` and `internal/hypervisor`. A change on either side of a section
below needs the matching change on the other.

---

## Backends and platforms

| Host | Backend | Guest architecture | Kernel platform |
|---|---|---|---|
| Linux, and Windows inside the WSL2 distro | Firecracker | x86_64 | `pc` |
| Linux, and Windows inside the WSL2 distro | QEMU (`qemu-system-x86_64`, KVM when `/dev/kvm` opens, else TCG) | x86_64 | `pc` |
| macOS on Apple Silicon | Spark, the Hypervisor.framework fork of Firecracker | arm64 | `virt` |
| macOS on Apple Silicon | QEMU (`qemu-system-aarch64 -machine virt,gic-version=3,highmem=on -accel hvf`) | arm64 | `virt` |
| macOS on Apple Silicon | QEMU x86 emulation (`qemu-system-x86_64 -accel tcg`, `jerboa run --emulate-x86`) | x86_64 | `pc` |

Without a choice the daemon runs Firecracker (Spark on macOS) wherever the host
can, and QEMU otherwise; `jerboa config set hypervisor` or
`jerboad --hypervisor` overrides it (`internal/hypervisor`,
`cmd/jerboad/main.go`). Firecracker and Spark only run images of the host's
own architecture; QEMU is the only backend that emulates x86.

The kernel toolset lives in the daemon's tools directory (`--tools-dir`,
default `~/.jerboa/tools` of the daemon's user, `/root/.jerboa/tools` in the
WSL2 distro, the `tools` directory of the Jerboa Desktop bundle on macOS):

| File | Used for |
|---|---|
| `kernel.img` | The kernel mkfs places in standard images, and the kernel QEMU loads with `-kernel` (x86 PVH ELF on Linux, arm64 ELF on macOS) |
| `boot.img` | The boot code mkfs places in standard images |
| `kernel-fc.img` | Linux Firecracker's kernel: the `pc` `kernel.elf` stripped of debug info, a PVH ELF |
| `mkfs`, `dump` | Build and read image filesystems |
| `kernel-version.txt` | The toolset's version, pinned by image recipes |
| `x86/` | macOS only: `boot.img` and `kernel.img` of the `pc` platform, for x86 images run under emulation |

---

## Image format

An image is a raw disk built by `mkfs` (`internal/image/builder.go`,
`internal/tools/mkfs.go`) in one of two layouts (`internal/image/layout.go`):

- **compact**, the default of `jerboa build --layout`: a minimal MBR and the
  root TFS filesystem only. It boots only where the backend loads the kernel
  itself: Firecracker, Spark and QEMU direct kernel boot.
- **standard**: boot code, a boot filesystem holding `kernel.img`, and the
  root filesystem. It boots through its own boot code, so it carries the
  kernel it was built with. It is the default for x86 images built on macOS,
  and what QEMU needs for x86 emulation and on Linux without KVM.

The root filesystem holds the program and a boot manifest, a Nanos tuple
written by `buildManifest` in `internal/image/builder.go`:

```
(
    children:(...)                           # the file tree, host paths mkfs copies in
    program:/program                         # or the program's path in its package
    arguments:(0:/program 1:arg1 2:arg2)     # argv, only when there are arguments
    environment:(KEY:value)                  # build-time environment
    compact:true                             # compact layout only, read by mkfs
    uuid:...                                 # fixed root filesystem UUID, read by mkfs
)
```

The image carries no network configuration: the address is given at run
time (see below). What the store records about an image (digest, size,
layout, architecture) is the JSON `Manifest` in `internal/image/manifest.go`,
not this tuple.

---

## Boot

| Backend | What is loaded | How |
|---|---|---|
| QEMU on Linux, standard image | The image's own boot code and kernel | BIOS boot of the first `-drive` |
| QEMU on Linux, compact image | `kernel.img` from the tools directory | `-kernel`; the x86 PVH entry needs KVM, so without it compact images are refused |
| QEMU on macOS | `kernel.img` (arm64 ELF) from the tools directory | `-kernel`, the image as a `virtio-blk-pci` drive |
| QEMU x86 emulation on macOS | The image's own boot code and kernel | BIOS boot; compact images are refused |
| Firecracker | `kernel-fc.img` (fetched into the tools directory if missing), or `--fc-kernel` | `boot-source.kernel_image_path` in the `--config-file` JSON, with `boot_args` |
| Spark | `kernel.img` (arm64 ELF) from the tools directory, or `--spark-kernel` | `boot-source` with `boot_protocol: "elf"` in its config file |

On `pc`, the kernel takes its command line from the Linux boot parameters
when the hypervisor loads it directly, or from the PVH start info
(`cmdline_paddr`), which Firecracker uses (`kernel/platform/pc/service.c`).

Every backend boots a private copy of the image that is deleted when the VM
exits, so guest writes never reach the stored image. QEMU falls back to
`snapshot=on` when it has no private copy. Volumes are further drives,
attached in order after the root disk, and keep their data.

---

## Run-time configuration

Three settings are given at run time rather than built into the image. The
kernel applies them before it starts the program: the fw_cfg files in
`kernel/src/kernel/stage3.c`, the boot arguments through `cmdline_apply`
(`kernel/platform/pc/service.c`).

| Setting | QEMU and Spark: fw_cfg file | Firecracker: boot argument |
|---|---|---|
| Environment | `opt/uni/env` | `environment.KEY=VALUE`, one per variable |
| Static IPv4 address | `opt/uni/network` | `en1.ipaddr=… en1.netmask=… en1.gateway=… en1.mtu=…` |
| Volume mount points | `opt/uni/mounts` | `mounts.LABEL=/path`, one per volume |

The fw_cfg names start with `opt/uni/`, from when the CLI was called `uni`.
The kernel reads no other names; `opt/jerboa/*` does not exist.

### fw_cfg (QEMU and Spark)

The kernel reads fw_cfg through I/O ports `0x510`/`0x511` on `pc` and through
the MMIO device on `virt` (`kernel/src/drivers/fw_cfg.c`). A missing file is
not an error.

- **`opt/uni/env`**: `KEY=VALUE` lines separated by `\n`
  (`kernel/src/unix/env_inject.c`). Each pair is set in the manifest's
  `environment` tuple, replacing a build-time value of the same name. QEMU
  gets it with `-fw_cfg name=opt/uni/env,file=<path>`: the file is mode 0600 in
  the daemon's private runtime directory and is deleted when the VM exits, so
  values never appear on QEMU's command line.
- **`opt/uni/network`**: `IP/CIDR,GATEWAY[,MTU]`, e.g. `10.0.0.2/24,10.0.0.1,9000`
  (`kernel/src/unix/net_inject.c`). QEMU on Linux sends it only for a VM on a
  network with a gateway, without an MTU. QEMU on macOS always sends it, with
  `10.0.2.15/24,10.0.2.2` for a VM outside a Jerboa network. Spark always
  sends it: the network's address and MTU 9000 on a Jerboa network, otherwise
  `10.0.2.15/24,10.0.2.2`, with MTU 9000 only when the VMM declares that its
  slirp link supports it.
- **`opt/uni/mounts`**: `LABEL:/path` lines (`kernel/src/unix/mount_inject.c`).
  `LABEL` is the volume's TFS label, set when the volume is formatted; the
  kernel mounts the attached volume with that label at the absolute path.
  Volumes without a label or a guest path are attached as bare block devices.

QEMU passes `string=` values with commas doubled (`escapeFwCfgValue` in
`internal/vm/qemu.go`). Spark takes a `firmware` map in its config file from
each name to a 0600 file holding the value, at most 64 KiB each
(`writeNativeFCConfig` in `internal/vm/firecracker_darwin.go`).

### Boot arguments (Firecracker)

`buildFCBootArgs` in `internal/vm/firecracker.go` writes:

```
console=ttyS0 reboot=k panic=1 pci=off [environment.KEY=VALUE ...]
  [en1.ipaddr=10.0.0.2 en1.netmask=255.255.255.0 en1.gateway=10.0.0.1 en1.mtu=9000]
  [mounts.LABEL=/path ...]
```

The kernel's `cmdline_apply` turns each dotted option into a nested tuple:
`environment`, the `en1` interface tuple that `init_network_iface` reads,
and `mounts`. The netmask is dotted-quad, not a prefix length. The address is
sent only for a VM on a network.

---

## Devices

| Backend | Devices |
|---|---|
| QEMU on Linux | `virtio` drives (root, then volumes), `virtio-net-pci` on a TAP device with a MAC derived from the guest IP, or `-net none`; `isa-debug-exit` at `0x501` |
| QEMU on macOS | `virtio-blk-pci` drives, `virtio-net-pci` on a Unix stream socket to the daemon's userspace network, `virtio-rng-pci`, `pvpanic-pci` (`-action panic=exit-failure`); x86 emulation has `isa-debug-exit` instead of `pvpanic-pci` |
| Firecracker | virtio-mmio block devices (root, `vol0`, `vol1`, ...), `eth0` on a TAP device for a VM on a network, vsock with guest CID 3 |
| Spark | Block devices (root, `vol0`, ...), `eth0` on slirp inside the VMM or a Unix stream socket to the daemon's userspace network, a power button |

On Linux the TAP devices hang off the network's bridge; the daemon creates and
wires them (`internal/network`), and QEMU runs no ifup scripts.

---

## Console and logs

The kernel writes its console to the first serial port (`console=ttyS0` on
Firecracker; `-nographic` or `-serial stdio` on QEMU). Kernel messages and the
program's stdout and stderr share it; nothing marks which is which.

The daemon reads the VMM's standard output into a per-VM buffer of the last
4 MiB (`jerboad --vm-log-max-bytes`), and also streams it to an attached
`jerboa run`. `jerboa logs <vm>` reads that buffer through the `VM.Logs` RPC;
`-f` follows it. QEMU's and Spark's own stderr go to the same buffer; Linux
Firecracker writes its own log to a separate `--log-path` file, so only the
guest console reaches the buffer. When the VMM exits with an error, a
`[firecracker error]` (or `[spark error]`) line is added.

---

## Shutdown and exit status

`jerboa stop` asks the guest to power down. Nanos then sends SIGTERM to its
processes, waits up to 30 seconds for them, and syncs its filesystems before
it powers off. If the guest does not finish in time the daemon kills the VMM.

| Backend | Power-down request | Grace before kill |
|---|---|---|
| QEMU | QMP `system_powerdown` (falls back to SIGTERM to QEMU when QMP is unavailable) | 30 s |
| Firecracker | A vsock connection from the host to guest port `0x4a425057` (`fcRequestPowerdown`; `VIRTIO_SOCK_POWERDOWN_PORT` in `kernel/src/virtio/virtio_socket.c`); upstream Firecracker has no power button | 40 s |
| Spark | `PUT /actions` `{"action_type":"Shutdown","timeout_ms":35000,"force_on_timeout":true}` on its API socket, which raises a virtio power button | 40 s |

When the program exits, the kernel shuts the VM down and reports the exit
code where the platform allows:

- **`pc`**: the code is written to I/O port `0x501` (`QEMU_HALT` in
  `kernel/src/kernel/kvm_platform.h`). With QEMU's `isa-debug-exit` device,
  QEMU exits with status `(code << 1) | 1`, which the daemon decodes
  (`guestExitCode` in `internal/vm/exit.go`). Firecracker has no such device:
  the kernel falls back to a reset through the PS/2 controller (port `0x64`),
  and the VMM's exit carries no guest code.
- **`virt`**: a non-zero code is reported through `pvpanic` when present, which
  QEMU turns into a failed exit; otherwise the kernel powers off through PSCI
  (`kernel/platform/virt/service.c`). Spark reports the guest's exit code in
  its VM state, which the daemon reads from its API.

A VM that exits with a failure is restarted under `--restart on-failure`.
