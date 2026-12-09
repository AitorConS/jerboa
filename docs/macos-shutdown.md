---
layout: default
title: Spark shutdown on macOS
description: "How jerboa stops Nanos guests on macOS: a VirtIO input KEYPOWER event under Spark, and how the guest handles it."
nav_order: 14
---

# Spark shutdown on macOS

Jerboa requests a guest-visible VirtIO input `KEY_POWER` event when stopping a
Nanos ELF guest under Spark, the macOS backend. The Nanos driver
re-arms all four event buffers before scheduling `kernel_powerdown()` outside
interrupt context. Nanos then delivers `SIGTERM` to guest processes and runs
its normal kernel shutdown path, including `storage_sync()`, before powering
off.

The VMM waits up to 35 seconds for guest exit and then explicitly force-stops a
non-cooperative guest. Jerboa keeps a separate 40-second outer process-kill
bound so a broken control plane cannot leave the daemon's stop request hanging.
`jerboa stop --force` continues to terminate immediately.

These guarantees have an important boundary: kernel synchronization covers
writes already handed to the kernel (including dirty page-cache data), not
bytes still held only in an application's userspace buffer. Applications that
need their own transactional or protocol-level cleanup must handle `SIGTERM`
and flush that state. A forced timeout is not a clean shutdown and must not be
described as an fsync guarantee.

Its macOS acceptance, `scripts/test-spark-shutdown.py`, compared two builds of
the C kernel's toolset and was removed with that kernel. `jerboa stop` and
`jerboa stop --force` against the Rust kernel are exercised by
`scripts/test-spark-macos.py`.
