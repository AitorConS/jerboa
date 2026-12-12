---
layout: default
title: Spark shutdown on macOS
description: "How jerboa stop shuts a VM down on Spark: the guest is asked to power off, the Rust kernel signals the program and syncs its file systems, and bounded timeouts force the rest."
nav_order: 14
---

# Spark shutdown on macOS

`jerboa stop` works the same way on every platform Spark runs on, macOS
included. The daemon asks the VM's Spark to shut the guest down (a `Shutdown`
action with a 35-second timeout and `force_on_timeout`). The Rust kernel then
sends `SIGTERM` to the program, waits for it to exit, synchronizes its file
systems, including the VM's volumes, and powers off.

Spark waits up to 35 seconds for the guest to exit and then force-stops a
non-cooperative one. Jerboa keeps a separate 40-second outer bound, after which
it kills the Spark process, so a broken control plane cannot leave the daemon's
stop request hanging. When Spark does not accept the request, the daemon
sends its process `SIGTERM` instead. `jerboa stop --force` continues to
terminate immediately.

These guarantees have an important boundary: kernel synchronization covers
writes already handed to the kernel, not bytes still held only in an
application's userspace buffer. Applications that need their own transactional
or protocol-level cleanup must handle `SIGTERM` and flush that state. A forced
stop or a timeout is not a clean shutdown and must not be described as an fsync
guarantee.

A graceful stop writes to the VM's volumes as the guest unmounts them. That
matters for snapshots: a VM with a writable volume that was stopped gracefully
is not restored as it is; see [VM snapshots]({% link snapshots.md %}#volumes).

`jerboa stop` on macOS is exercised by
`scripts/test-spark-macos.py`; see [Spark on macOS]({% link macos-spark.md %}#verification).
