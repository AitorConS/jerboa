# Guest regression tests

These tests boot the locally built kernel in an isolated VM. They do not use the
installed daemon or modify existing images and volumes. Keep each work directory
to inspect its `console.log` and disk; never reuse another workload's directory.

`suite.py` builds and runs the storage tests, each followed by its reboot
check on the same disk; CI runs it on the KVM runner with the kernel of the
change (`validate.yml`, job `guest-tests`). To run it locally:

```sh
python3 tests/guest/suite.py build --out /tmp/guest-bin
python3 tests/guest/suite.py run --bin /tmp/guest-bin --kernel "$KERNEL" \
  --mkfs "$MKFS" --firecracker "$FIRECRACKER" --work /tmp/guest-suite
```

On macOS pass a Linux cross compiler with `--cc`. Add a test to its `CASES`
when it needs nothing but a disk. The sections below describe each test.

Compile the C files as static Linux executables for the guest architecture:

```sh
cc -O2 -Wall -Wextra -static -pthread benchmark_regressions.c -o basic
cc -O2 -Wall -Wextra -static -pthread clock.c -o clock
cc -O2 -Wall -Wextra -static -pthread concurrent_append.c -o concurrent-append
cc -O2 -Wall -Wextra -static -pthread disk_pressure.c -o disk-pressure
cc -O2 -Wall -Wextra -static -pthread random_write.c -o random-write
cc -O2 -Wall -Wextra -static -pthread sparse_random_write.c -o sparse-random-write
cc -O2 -Wall -Wextra -static -pthread tcp_stream.c -o tcp-stream
cc -O2 -Wall -Wextra -static -pthread tcp_receive_small.c -o tcp-receive-small
```

On macOS use a Linux cross compiler or a Linux build container. Native macOS
executables cannot run in the guest. On Linux, Firecracker needs access to KVM;
these standalone cases do not need a TAP device.

Run from the repository root, substituting paths to the local tools:

```sh
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" \
  --firecracker "$FIRECRACKER" --program ./basic --work /tmp/guest-basic \
  before '' after ''
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" \
  --firecracker "$FIRECRACKER" --program ./clock --work /tmp/guest-clock \
  --expect 'CLOCK PASS'
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" \
  --firecracker "$FIRECRACKER" --program ./disk-pressure --work /tmp/guest-disk \
  --expect 'DISK WRITE PASS'
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" \
  --firecracker "$FIRECRACKER" --program ./disk-pressure --work /tmp/guest-disk \
  --reuse-disk --expect 'DISK FULL PASS'
```

`random_write.c` uses four threads and four preallocated 256 MiB files. Run it
with the same default 256 MiB RAM and a fresh work directory, expecting
`RANDOM WRITE PASS`; boot again with `--reuse-disk`, expecting
`RANDOM RESTART PASS`. Both passes verify every byte. A timeout, crash or missing
completion marker fails the run.

`clock.c` resolves the architecture's vDSO symbol directly and checks it against
system calls from multiple threads. The host-side generator test also checks
that ELF debug sections cannot displace the vvar page:

```sh
python3 tests/guest/test_vdsogen.py kernel/output/tools/bin/vdsogen
```

The page-cache eviction-list regression model runs as part of `make test-kernel`.
It compiles the production list and state-transition helpers with ASan/UBSan and
checks eligible-page ordering while references, writeback and page states change.
This host test complements, but does not replace, guest memory-pressure and
storage-integrity runs.

For the original applications, `scripts/benchmark-regressions.py` creates its own
daemon, home directory, images, network and volumes. It requires explicitly
supplied local tools and packages. It checks all four fio jobs and complete
iperf3 intervals; partial results are failures. See its `--help` for arguments.

`tcp_stream.c` checks a 16 MiB stream byte for byte, using large writes and
128 KiB reads to exercise send-buffer limits and receive-window credit. Run it
with a fresh work directory and `--expect 'TCP STREAM PASS'`.

`tcp_receive_small.c` sets a small receive buffer on a listening socket, checks
that the accepted socket inherits it, delays its first read, then verifies a
4 MiB stream and EOF byte for byte. Run it with a fresh work directory and
`--expect 'TCP SMALL RECEIVE PASS'`.
Its 30-second alarm makes a retained-pbuf deadlock fail rather than hang.
Compile a second variant with `-DSEND_CHUNK=128 -DTEST_TIMEOUT=90` to exercise
small segments and receive queue slots with the same byte and EOF checks.
`-DCLIENT_SMALL` also sets the client receive budget before `connect()` and
checks its TCP window clamp. `-DSHRINK_AFTER_CONNECT -DTEST_TIMEOUT=45` shrinks
the accepted socket after data was sent under the old window;
`-DGROW_AFTER_SHRINK` restores the larger budget after one read. Both variants
verify the complete stream and EOF. Set `-DEXPECT_PRE_CLAMP=212992` with the
default-window kernel to assert the window in the shrink variants.

The application runner also accepts `--cases memory,startup --docker-image
bench-tools:latest`. The Docker image must already be present and contain the
same native sysbench binary. Startup runs include the CLI, guest execution and
removal, with the daemon already running and both images prepared. The first
launch is separate from ten warm launches. Metadata and results go to
`results.json`; application and daemon logs stay in the work directory.

For Redis, add `redis` to `--cases`, supply a `redis:8.0.2` package, and make
`redis-benchmark` available on the host (or pass an executable wrapper through
`--redis-benchmark`). The server uses `--save "" --appendonly no`. The runner
waits for a RESP PING response on the published port, then requires all 100,000
SET requests to complete. Test networks and daemon resources are isolated and
removed on exit; failed disk volumes and logs remain available for inspection.

## Truncation regressions

Compile `truncate.c` and `truncate_enospc.c` with the same static Linux compiler.
`truncate.c` checks 16 dirty shrink/regrow cycles over 32 MiB with concurrent
fsync, simultaneous truncations, page/block boundary cuts, MAP_SHARED contents, O_TRUNC, negative lengths
and read-only descriptors. Run with 128 MiB RAM and expect `TRUNCATE PASS`, then
boot the same disk with `--reuse-disk` and expect `TRUNCATE RESTART PASS`.
`truncate_enospc.c` uses `--disk-size 64M --memory 128`: it fills the disk to
ENOSPC, shrinks and regrows both an allocated file and a sparse file, and checks
every byte. Expect
`TRUNCATE ENOSPC PASS`, then `TRUNCATE ENOSPC RESTART PASS` after reboot.

`pagecache_mapped_pressure.c` has three modes. `single` isolates shared reads
after private COW; `threads` exercises the two-thread read/yield schedule; `full`
adds two 384 MiB write/fsync pressure phases and checks private isolation,
visibility through a second shared mapping, file contents, and the same data
after reboot. The shared map starts read-only. The full case makes only the
written page writable, avoiding false dirty tracking of untouched pages on
ARM64 while retaining the shared-write and writeback checks.

Compile it as a static guest executable and run the two isolated reproductions
with fresh work directories:

```sh
cc -O2 -Wall -Wextra -static -pthread tests/guest/pagecache_mapped_pressure.c -o ./pagecache-mapped-pressure
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./pagecache-mapped-pressure --work /tmp/pagecache-single --disk-size 1G --memory 128 --cpus 4 --expect 'MAPPED SINGLE-THREAD REPRO PASS' single
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./pagecache-mapped-pressure --work /tmp/pagecache-threads --disk-size 1G --memory 128 --cpus 2 --expect 'MAPPED TWO-THREAD REPRO PASS' threads
```

For the full pressure case, run twice with the same work directory and disk:

```sh
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./pagecache-mapped-pressure --work /tmp/pagecache-full --disk-size 1G --memory 128 --cpus 4 --expect 'MAPPED PRESSURE PASS' full
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./pagecache-mapped-pressure --work /tmp/pagecache-full --memory 128 --cpus 4 --reuse-disk --expect 'MAPPED PRESSURE RESTART PASS' full
```

The second boot verifies the synced shared-file byte and all untouched bytes;
the guest does not rely on a newly created empty marker file surviving a reboot.

The original, smaller reproducer remains at `known_issues/truncate.c` as a
before/after control; it is no longer the full regression matrix.

For sustained network measurements use `--network-seconds 60 --udp-rates
100M,400M,1G --network-reverse`. The application runner requires complete receiver
results and reports measured loss; completion does not imply meeting the offered
rate. On macOS it also records Firecracker metrics once per second in
`network-metrics.json`. Default native quotas remain enabled. Run measurements
without other benchmark guests or Docker workloads on that host.

`concurrent_append.c` has four threads append 4 KiB writes to their own file,
1 GiB each, without preallocation, then verifies every byte. Run it with
`--cpus 4 --memory 2048 --disk-size 6G` and expect `CONCURRENT APPEND PASS`,
then boot the same disk with `--reuse-disk` and expect
`CONCURRENT APPEND RESTART PASS`. A kernel that gives each of these writes an
extent of its own halts on a failed allocation before the files are written.

`pub_enomem.c` checks a write whose filesystem bookkeeping cannot be
allocated. Run it with `--disk-size 256M --option tfs_fail_pub_entries:1`:
the option, read from the root tuple, makes the kernel fail the next
publication entry it creates as if memory had run out. The first write into a
preallocated file fails, its data stays dirty, and the program expects
`fsync()` to succeed, since a sync that runs out of memory reclaims some and
retries (`PUB ENOMEM PASS`); boot again with `--reuse-disk` for
`PUB ENOMEM RESTART PASS`, which checks the data. A kernel that loses the
failed write's completion hangs in `fsync()`; one whose sync does not retry
returns `EIO`. With `--option tfs_fail_pub_entries:1000000` and argument
`exhaust`, every retry fails too: the program expects `fsync()` to give up
with `EIO` instead of retrying forever (`PUB ENOMEM EXHAUST PASS`).

`commit_chunks.c` checks the writeback of a file with more dirty ranges than
one commit operation takes. Run it with `--disk-size 256M --option
pagecache_fail_commit_ops:2`: the option makes the kernel fail the next two
allocations of a second or later commit operation of a file as if memory had
run out. The program writes every other page of an 8 MiB preallocated file,
1024 separate dirty ranges, and expects `fsync()` to succeed
(`COMMIT CHUNKS PASS`): the ranges left dirty are written by the retries.
Boot again with `--reuse-disk` for `COMMIT CHUNKS RESTART PASS`, which checks
every page. A kernel whose sync does not retry returns `EIO`.

`pub_halt.c` checks a fatal kernel error with the filesystem lock held. Run
it with `--disk-size 256M --option tfs_halt_on_pub_entry:64 --any-exit
--expect 'tfs: test halt with the filesystem lock held'`: the kernel halts
when it creates its 64th publication entry, inside a write. The VMM must
exit; a kernel that syncs its volumes on the way out waits for the lock
forever. Boot again with `--reuse-disk` for `PUB HALT RESTART PASS`: the file
synced before the halt is intact. `--any-exit` accepts the failed exit when
the marker is present.

`signal_exit.c` checks that a program killed by a signal still gets the normal
shutdown, unlike a kernel failure. With argument `abort` it writes `/note`
without fsync and calls `abort()` while eight threads read a file larger than
the page cache. Run it with `--cpus 1 --memory 128 --disk-size 1G --option
expected_exit_code:6 --expect 'RAISING SIGNAL 6'`: on macOS only exit code 6
counts as a clean exit (Firecracker on Linux exits 0 whatever the guest's
code). Boot again with `--reuse-disk` for `SIGNAL RESTART PASS`: the
shutdown synced `/note`. A kernel that skips the shutdown handlers and the
sync fails both boots.

`sparse_random_write.c` has four threads write 4 KiB blocks at scattered
offsets of their own 1 GiB file, extended with ftruncate and never
preallocated, then exit without syncing. Run it with `--cpus 4 --memory 2048
--disk-size 6G` and expect `SPARSE RANDOM WRITE PASS`, then boot the same disk
with `--reuse-disk` and expect `SPARSE RANDOM WRITE RESTART PASS`: every
written block holds its data and every other block reads as zeros. A kernel
whose shutdown sync returns while writeback of the many small dirty ranges is
still in progress loses the blocks at the higher offsets. Pass `100000` as
the program argument (writes per thread) for the many-extent case, with
`--timeout 300` as in the CI suite. The program does not count extents. A
kernel that gives each of these 400 000 writes an extent of its own runs out
of memory for their bookkeeping: the writes fail at the exit sync, and the
reboot check finds the blocks missing (a kernel that also loses the failed
writes' completions hangs in that sync instead). With the 1 MiB windows of
`tfs_sparse_window()` the run takes seconds.

`sparse_window.c` covers the edge cases of the 1 MiB windows: writes that
span a window boundary, that sit right before or after an existing extent,
that reach the partial last block, and a truncate into the middle of a window
followed by an extension. Every byte is compared with a model of the file,
and the file must take more than 16 MiB of storage, which only the windows
allocate: a kernel that maps these writes exactly fails.
Run it with `--memory 512 --disk-size 1G` and expect `SPARSE WINDOW PASS`,
then `SPARSE WINDOW RESTART PASS` with `--reuse-disk`.

`large_write.c` writes and verifies 128 MiB in 16 MiB application writes. Run it
with `--memory 2048` and expect `LARGE WRITE PASS`, then boot the same disk with
`--reuse-disk --memory 2048` and expect `LARGE WRITE RESTART PASS`. This exercises
large contiguous writeback waves, which must be split into virtio requests no
larger than the native VMM's 4 MiB request limit.

## Signal exits

`signal_exit.c` raises a signal whose default action ends the program, while
eight threads keep reading a 192 MiB file that does not fit in the page cache:
argument `abort` calls `abort()` (core dump action, exit code 6) and `term`
raises `SIGUSR1` (terminate action, exit code 10). It also writes `/note`
without fsync, which the shutdown sync must save. Run each mode in a fresh work
directory with `--cpus 1 --memory 128` and the expected exit code as a root
option, then boot the same disk again:

```sh
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./signal-exit --work /tmp/signal-abort --cpus 1 --memory 128 --option expected_exit_code:6 --expect 'RAISING SIGNAL 6' abort
python3 tests/guest/run.py --kernel "$KERNEL" --mkfs "$MKFS" --firecracker "$FIRECRACKER" --program ./signal-exit --work /tmp/signal-abort --cpus 1 --memory 128 --reuse-disk --expect 'SIGNAL RESTART PASS'
```

`expected_exit_code` turns only that exit code into a clean VM exit, so on
macOS any other code fails the first boot. Firecracker on Linux exits 0
whatever the guest's code; there the assertion check and the reboot check
catch a failure. `run.py` fails any run whose console shows a kernel
assertion. With a single CPU, every read completion during shutdown runs
on the CPU that handled the signal: a kernel that leaves the thread's fault
handler installed there fails `term` with `assertion !ctx->fault_handler
failed` on every run.

## Secondary volume startup

Compile `volume_mount.c` as a static guest executable. Run with `--disk-size 64M
--volume-size 1G --expect 'VOLUME MOUNT PASS'`; the runner creates an independent
TFS volume and supplies its mount through fw_cfg on macOS or boot arguments on
Linux. The program checks `/data` immediately, without retries, then writes,
flushes and reads a marker. Its volume must be larger than the root disk.

For a deterministic negative control, use a test VMM that delays completion of
the secondary disk's initial read while continuing root-disk processing. The old
kernel starts the program before that probe completes, so both statvfs sizes are
equal and the assertion fails. The fixed kernel waits for probes and mounts.
Do not use a delayed test VMM for performance measurements. Repeat with the
normal VMM and `--reuse-disk` to check subsequent boots.

`extend_gap.c` checks that writing past EOF never exposes earlier contents of
the blocks a file is extended over: its own tail freed by a truncate, and a
deleted file's blocks. Run it with a 256 MiB disk and argument `clean`
(`EXTEND GAP PASS`, then `--reuse-disk` for `EXTEND GAP RESTART PASS`), and
with `crash`: once `EXTEND GAP CRASH POINT` appears, kill the VMM (for example
with `--timeout`), then reboot the same disk for `EXTEND GAP CRASH PASS`.

`uninit_integrity.c` fills freed blocks with a stale pattern, then checks a
fallocated file through partial, overlapping and concurrent writes, truncate
and regrow, byte for byte. Use a 512 MiB disk and 256 MiB RAM: the program
holds two 64 MiB images, so its fsyncs run short of memory, and a kernel whose
sync fails instead of reclaiming memory fails them with ENOMEM. An arm64 guest
has more memory left over: `full` reaches the same pressure with 160 MiB. Modes `full`
(`UNINIT INTEGRITY PASS`, then `UNINIT INTEGRITY RESTART PASS`), `post`
(synced writes into the regrown range: `UNINIT POST PASS`, then
`UNINIT POST RESTART PASS`) and `crash` (kill the VMM after
`UNINIT CRASH POINT`, reboot for `UNINIT CRASH VERIFY PASS`).

`fsync_race.c` checks that an fsync racing another thread's log write never
returns before its own metadata is written. Run it with
`fsync_race_check.py`, which needs the macOS test VMM built with
`-DHVF_CRASH_JOURNAL` (Spark `experiments/hvf/durability`; the
journal must also record vectored `pwritev` writes) and the `dump` tool. The
root disk rebuilt from the writes issued before each round's progress block on
`/data` must contain every file of that round (`FSYNC RACE PASS`); a reboot of
the killed disk must then verify every acknowledged file.

`storage_reuse.c` checks that storage released by truncate or unlink is not
reused before the release is durable, and that written blocks are never
published before their data: it first leaves a deleted file's data on the
volume, then creates, truncates, deletes and writes files, including unsynced
writes into a fallocated file. Run it with `storage_reuse_crash.py` and the
same test VMM. It rebuilds every cut a host power loss could leave around each
F_FULLFSYNC (the following writes with any single one dropped) and boots each.
Every surviving block must hold its own file's data, or zeros where the file
was preallocated: another file's data (`LEAK` for the new file, `FOREIGN`
otherwise), zeros over synced data (`ZERO`) or anything else fails. The run
also fails if the new file never reused released blocks, since it would then
prove nothing. `--fail-on` limits which kinds fail the run; `--memory 128`
makes the writer throttle sync during the workload.

`reuse_enospc.c` fills the `/data` volume (`--volume-size 64M`) until ENOSPC,
then deletes or truncates the filler and immediately writes the same amount
again, eight times, without syncing: allocation must wait for released storage
rather than fail (`REUSE ENOSPC PASS`).

## Filesystem limits

`fs_limits.c` takes a mode. `links` checks that symbolic links are followed at
most 40 times while one path is resolved, nested links and the final link
included, as on Linux: a deep chain of links used as intermediate components
fails with `ELOOP` instead of overflowing the kernel stack (`FS LINKS PASS`).
`readonly` needs a read-only root (`readonly_rootfs:t` in the manifest, for
example `mkfs -t '(readonly_rootfs:t)'`) and checks that `utime*()` and
`setxattr()` fail with `EROFS` and leave the file unchanged
(`FS READONLY PASS`). `TestKernelFilesystemLimits` in `tests/e2e` compiles it
and boots both modes under QEMU in CI.
