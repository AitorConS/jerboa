---
layout: default
title: "Decision: Nanos upstream"
description: "Whether jerboa's kernel keeps tracking Nanos upstream or becomes a permanent fork: base commit, upstream changes, divergence and options."
nav_exclude: true
# Kept in the repository but not published on the site: a historical record
# of the C kernel, which 0.1.0 replaced with the Rust kernel.
published: false
---

# Nanos upstream: track or fork?

> **Status (0.1.0): superseded, kept as a historical record.** Jerboa 0.1.0
> replaced the C kernel in `kernel/` with Jerboa's own Rust kernel, written from
> scratch ([JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel),
> 0.2.0 in 0.1.0), and removed `kernel/` from this repository. The question
> below, whether to track Nanos upstream or fork it, no longer applies. The
> text is unchanged from when it was open.

Status: **open, for the owner to decide.** This note gathers the facts the
decision needs. The recommendation at the end is a recommendation only.

`kernel/` was imported from Nanos ([nanovms/nanos](https://github.com/nanovms/nanos))
on 2026-04-19 in `ec47160` ("fork Nanos kernel, strip cloud providers, document
interface"). It has never been synced since. The decision is whether to keep
taking upstream changes, and how, or to declare `kernel/` a permanent fork.

All numbers below were measured on 2026-12-02 against jerboa `main` at
`8f3a911` and nanos `master` at `94a2318f`. Anything that is an estimate rather
than a measurement says so.

## 1. The base commit

**`0b92a4f4`** ("ARM CPU IDs: prioritize info from ACPI over info from device
tree", 2026-04-12), which is `0.1.54-69-g0b92a4f4`: nine commits before the
upstream `0.1.55` tag.

Confidence: **high.** Method: every file of `kernel/` as imported in `ec47160`
was compared, by git blob hash, with the tree of each of the last 40 upstream
commits. The imported files have CRLF line endings (see section 3), so they were
compared after removing the carriage returns; binary files were compared as is.

- At `0b92a4f4`, 564 of the 566 imported files are byte-identical to upstream.
  The other two, `INTERFACE.md` and `test/.gitkeep`, are jerboa's own.
- No other commit matches as well: its parent `91d0da11` matches 559 files and
  its child `8e6520b7` 557.
- The import changed no upstream file. The stripping was done by leaving files
  out (140 of upstream's 704), and the build files were fixed in the CI commits
  that followed (`10b75aa` .. `0e66bf0`).

## 2. What changed upstream since then

86 commits on `master` after `0b92a4f4`: 85 plus one merge (`feature/acme`).
Together they change 127 files, +5760/-582. Two releases were cut in that time,
`0.1.55` (2026-04-26, 9 commits after the base) and `0.1.56` (2026-09-21).

| Category | Commits | Notes |
| --- | ---: | --- |
| Filesystem and page cache | 13 | page cache windows and contiguous blocks, punch hole, `fallocate()` dispatch, truncation fix |
| Security-relevant fixes | 9 | listed in 2d |
| aarch64 and boot | 9 | listed in 2c |
| klibs (HTTP, JSON, firewall, ACME) | 9 | mostly features jerboa does not build |
| Tests | 9 | runtime tests for the fixes above |
| Network and lwIP | 6 | accept queue, UDP `SO_SNDBUF`/`SO_RCVBUF`, `ENOPROTOOPT`, keepalive options |
| virtio | 3 | listed in 2b |
| Memory management | 3 | `MADV_DONTNEED`, TLB flush while waiting for the vmap lock, `split_mapping()` |
| Unix ABI | 1 | `uid`/`gid` from the manifest (`ab823eb4`) |
| Code jerboa removed | 11 | Xen (4), AWS (2), S3 filesystem, Azure, radar (2), RISC-V |
| Repository, CI, docs | 12 | README, SECURITY.md, CircleCI, workflows, a Go dependency bump |

No upstream security advisory was published in this period (the GitHub
advisories endpoint of nanovms/nanos returns an empty list). The "security"
label above is my reading of the commit messages.

### 2a. TFS, extents, the log and allocation failures

This is the area of the open jerboa bug: random 4 KiB writes into sparse files
crash the guest once there are on the order of 100k extents, with
`couldn't allocate table entry` from `encode_tuple_internal` in
`runtime/tuple.c`.

**Upstream has not fixed it, and there is nothing to cherry-pick for it.**

- No upstream commit since the base touches `src/fs/tlog.c`,
  `src/runtime/tuple.c`, `src/runtime/table.c` or `src/fs/tfs_internal.h`.
- `src/fs/tfs.c` is touched by two refactors only: `86945bed` (`fallocate()`
  goes through a filesystem method) and `3ee951f2` (rename checks moved to
  generic code).
- The last upstream change to `tlog.c` or `tuple.c` is from January 2026
  (`51413658`, zero-length buffers), already in the base.
- The upstream issue closest to the root cause is
  [nanovms/nanos#1165](https://github.com/nanovms/nanos/issues/1165)
  (open since 2020): extend an existing extent on append, merge adjacent
  extents, remove the 1 MB extent maximum. It has no linked fix.
- Searches of upstream issues for `couldn't allocate table entry`,
  `encode_tuple`, `log compaction` and `sparse file` return nothing relevant.

Related upstream work, none of which fixes the bug:

- Upstream is turning out-of-memory halts into errors in other places:
  `834cd102` (virtqueue descriptors), `8fd03536` (`sstring_allocate()`),
  `ee67af23` (lwIP `calloc()`). This is the direction of one of the ideas for the
  TFS bug (fail with `ENOMEM` instead of halting), but `tuple.c` and `table.c`
  are untouched.
- `fc8f95a5` stops `filesystem_write_linear()` from building an empty
  scatter-gather entry for a file shorter than a block. It applies cleanly.
- `346add9c` and `6c7f550c` make a punched hole give its pages back. They are
  written for tmpfs; `346add9c` conflicts with jerboa's `pagecache.c`.
- `cb4dc957` (aarch64) moves where the exception handler marks the frame as
  full. The TFS crash ends in a loop on `frame ... already full`; whether the
  two are connected has **not** been checked.

### 2b. virtio-balloon and virtio

- **virtio-balloon:** the only upstream change is in `834cd102`, which passes
  the new "guaranteed descriptors" argument to `allocate_vqmsg()` at four call
  sites in `virtio_balloon.c`. There is no balloon-specific fix.
- `834cd102` itself matters: jerboa's `vqmsg_push()` still has
  `assert(buffer_extend(...))`, the assertion reported in
  [nanovms/nanos#2133](https://github.com/nanovms/nanos/issues/2133) after
  750 hours under memory pressure. It conflicts in four files
  (`virtqueue.c`, `virtio_internal.h`, `virtio_net.c`, `virtio_storage.c`),
  all of which jerboa rewrote.
- **`f04f9ea3`: a missing read barrier in `vq_poll()`.** On a weakly ordered
  CPU the used element can be read before the index that announced it, and the
  kernel takes a data abort. jerboa does not have this barrier and runs on
  arm64 (Apple Silicon, Firecracker arm64). It applies cleanly.
- `7305c306` (virtio-scsi: no flush for a disk without a write cache) applies
  cleanly; jerboa does not use virtio-scsi on its main paths.

### 2c. Firecracker, `virt` and arm64

`platform/virt` has no upstream change. The aarch64 changes:

| Commit | What | Applies |
| --- | --- | --- |
| `cb4dc957` | exception handler leaks one context reference **per syscall**; jerboa has the leak (`kernel/src/aarch64/interrupt.c`) | clean |
| `f04f9ea3` | virtqueue read barrier (see 2b) | clean |
| `8f75979a` | enable `DC ZVA` from EL0; without it the JVM's block zeroing gets `SIGILL` | clean |
| `b9c3671d` | full `AT_HWCAP` set (AES, SHA, CRC32 for the JVM) | clean |
| `0423c473` | synthesized `/proc/cpuinfo` with the real core identity | clean after `b9c3671d` |
| `25bc52dc`, `7ae67d48` | `zero()` with `DC ZVA`, and not while the MMU is off; take both or neither | conflict in `memops.c` (jerboa has its own) |
| `105d4835`, `e4b9c9e6` | UEFI loader alignment and load address; matter only for UEFI boot | clean |

### 2d. Security-relevant fixes

| Commit | What | Applies |
| --- | --- | --- |
| `95507904` | page cache node freed while an unmap is in flight (use after free on SMP) | clean |
| `96bac150` | use after free when a UDP packet arrives during `close()` | clean |
| `fe05a566` | kernel stack overflow from a deep chain of symbolic links | clean |
| `9fe2ab36` | `PROT_NONE` mappings stay accessible | clean on the files jerboa kept |
| `0f362e70` | core dump includes `PROT_NONE` areas | clean |
| `6307ef78` | `.got` outside the read-only-after-init pages on x86 (KASLR) | clean |
| `ee67af23` | lwIP `calloc()` zeroes memory before checking the allocation | clean |
| `6c521f3a`, `bcdefe99` | `utime*` and `setxattr*` succeed on a read-only root | clean |

Other fixes worth noting:

- `8e6520b7`: truncating a file loses the user mapping information, so dirty
  pages can be missed if the file grows again. Clean.
- `3114a3d9`: a thread waiting for the vmap lock does not answer pending TLB
  flushes. Clean.
- `d750cea1`: connections reset before `accept()` stay in the accept queue.
  Clean.
- `6d1691a1`: `MADV_DONTNEED` was ignored, which corrupts Go heaps. jerboa fixed
  this independently for anonymous mappings (`kernel/src/unix/mmap.c`);
  upstream's version also covers file-backed and custom mappings. Conflicts.
- `a749f74a` (clang build) and `f44a5004` (Go `x/crypto` bump): jerboa already
  has equivalent changes.

Open upstream pull requests in the same areas, to watch: #2206 (page cache lock
order), #2205 (`mmap` lengths), #2192 and #2195 (listen backlog).

## 3. How far jerboa has diverged

Measured against `0b92a4f4`, with jerboa's CRLF files normalized to LF:

| | Files | Lines |
| --- | ---: | --- |
| Upstream files deleted | 146 | -48,422 |
| Upstream files modified | 89 | +3481/-542 |
| Upstream files unchanged | 469 | |
| Files jerboa added | 16 | +1752 |

- **Deleted:** Hyper-V (31 files), Xen (27), RISC-V (29 including
  `platform/riscv-virt`), AWS/ENA (15), VMware (7), 13 cloud klib files
  (`aws`, `azure`, `azure_diagnostics`, `cloud_azure`, `cloud_init`,
  `cloudwatch`, `digitalocean`, `gcp`, `radar`, `userdata`), upstream CI and
  release files,
  and the upstream README, FAQ, charter and roadmap.
- **Rewritten:** `src/fs/tfs.c` (+1459/-60: log format versions, durable
  publication, uninited extents, append headroom), `src/kernel/pagecache.c`
  (+326/-28: writeback), `tools/mkfs.c` (deterministic images),
  `src/fs/tlog.c`, `virtio_net.c` (GSO, merged buffers, jumbo MTU, TSO),
  `virtqueue.c` and `virtio_storage.c` (EVENT_IDX, bounded segments),
  `src/net/netsyscall.c` and `lwipopts.h` (buffer and window sizes), aarch64
  GIC and SMP start-up.
- **Added:** `fw_cfg` and environment, network and mount injection, vsock
  power-down, the virtio-net GSO code, `patches/lwip.patch` with its check
  script, and `INTERFACE.md`.
- 86 jerboa commits have touched `kernel/` since the import.
- **Line endings:** 537 of `kernel/`'s files are stored with CRLF and one with
  mixed endings, while upstream uses LF. Every upstream patch therefore fails
  to apply as is. A one-time renormalization touches 538 files (128,448 lines)
  without changing their content.

Overlap: of the 127 files upstream changed, 88 still exist in jerboa and **37
are files jerboa has also modified**. Upstream changed those 37 by +1203/-230.

### Cost of a merge (simulated)

On a scratch branch made of the LF-normalized jerboa tree on top of
`0b92a4f4`, `git merge` of upstream `master` stops with 39 conflicted paths:

- 28 modify/delete conflicts on files jerboa removed. Resolving them is
  mechanical: keep the deletion.
- 11 content conflicts with 21 hunks: `netsyscall.c` (5), `klib.mk` (4),
  `virtio_storage.c` (2), `virtio_net.c` (2), `mmap.c` (2), and one each in
  `virtqueue.c`, `virtio_internal.h`, `system_structs.h`, `random.c`,
  `pagecache.c`, `test/go/go.mod`.

The merge would also bring in the ACME and S3 klibs, the radar-based firewall,
and upstream's page-cache rework (`64239583`, `b038f90f`; +455/-60 lines in
`pagecache.c` overall), which changes the same file as jerboa's writeback work
(+326/-28). Those two commits apply without a textual conflict, which says
nothing about whether the result behaves. Textual conflicts understate the
cost.

**Estimate:** 3 to 5 working days for the first merge including a full test
run (unit, KVM e2e, macOS and Firecracker benchmarks), most of it in the page
cache and virtio. Later merges are cheaper only if they are frequent.

### Cost of cherry-picking (simulated)

Each upstream commit was cherry-picked in order onto the same scratch branch:

- 54 apply without a conflict; 5 more apply once the parts touching deleted
  files are dropped.
- 13 have only deleted files (nothing to do).
- 13 conflict. Of the commits jerboa would want, these are: `6d1691a1`
  (`MADV_DONTNEED`), `834cd102` (virtqueue OOM), `125520f4` and `60003cbf`
  (socket options in `netsyscall.c`), `346add9c` (punch hole in the page
  cache). The others are klib or cloud commits, or already present.

"Applies" means the text applies. None of these picks was built or tested.

On a real jerboa checkout, `git cherry-pick -x -Xsubtree=kernel <sha>` after
`git fetch` of upstream fails on CRLF; after the files were renormalized to LF,
eight of the fixes above (`f04f9ea3`, `cb4dc957`, `95507904`, `8e6520b7`,
`96bac150`, `fe05a566`, `3114a3d9`, `d750cea1`) applied in sequence without a
conflict.

**Estimate:** half a day to a day for a first batch of the 10 to 15 fixes in
2b to 2d, with a kernel build and the e2e suite. After that, one to two hours
a month to review the list at upstream's current pace: 67 of the 85 commits,
about 9 a month, touched a file jerboa still has.

## 4. Options

### A. Periodic merge

Merge upstream `master` (or each upstream release tag) into `kernel/` with
`git merge -Xsubtree=kernel`.

- For: everything upstream fixes arrives, including what nobody here triaged.
  The merge base is recorded by git.
- Against: brings in code jerboa removed on purpose (cloud klibs, S3, ACME),
  which then has to be deleted again or kept out of the build each time. The
  page cache and virtio, where both sides keep working, conflict every time.
  A merge commit is large and hard to review against `CLAUDE.md`'s kernel
  standard. It needs a subtree-style history that the current import (a copy)
  does not have; the first merge has to establish it.

### B. Selective cherry-pick on a fixed cadence

Review new upstream commits on a schedule and take the ones that matter.

- Cadence: monthly, and on each upstream release tag. A security-relevant fix
  is taken when seen.
- Record: a `kernel/UPSTREAM` file with the base commit and the last upstream
  commit reviewed, updated by each review. Every pick uses `-x`, so the jerboa
  commit names the upstream one.
- Tooling: a script (to be added if this option is chosen, for example
  `scripts/nanos-upstream.sh`) that lists upstream commits after the
  last-reviewed one, keeps only those touching a path that still exists in
  `kernel/`, and marks for each whether the path was modified by jerboa and
  whether the patch applies:

  ```sh
  git fetch https://github.com/nanovms/nanos.git master
  for c in $(git rev-list --reverse --no-merges "$LAST"..FETCH_HEAD); do
    for f in $(git show --format= --name-only "$c"); do
      [ -e "kernel/$f" ] && echo "$c $f"
    done
  done
  ```

  The analysis in this note was produced with a longer version of this loop
  plus `git apply --check` per commit.
- Precondition: normalize `kernel/` to LF (with a `.gitattributes` rule) in a
  separate pull request. Without it, no upstream patch applies.
- For: jerboa takes the fixes and none of the code it removed. Each pick is a
  small reviewable commit. Cost scales with what is taken.
- Against: someone has to read the list every month. A fix that depends on an
  earlier refactor needs that refactor too, or a rewrite. Upstream code jerboa
  does not take keeps drifting away, so later picks in the page cache and
  virtio will conflict more over time.

### C. Permanent fork

Declare `kernel/` jerboa's kernel, owned and maintained here.

- For: no process, and no pressure to keep jerboa's code close to upstream's.
  This is close to the current state: jerboa already rewrote TFS, page cache
  writeback and virtio-net, and fixed `MADV_DONTNEED` itself.
- Against: jerboa stops receiving the fixes upstream finds, today including an
  arm64 per-syscall reference leak, a missing virtqueue barrier on arm64 and
  two use-after-free bugs. Security fixes would only come from jerboa's own
  review. A permanent fork can still pick an upstream commit by hand, but
  without a list nobody knows which ones exist.

### Licensing and notices (any option)

Nanos is Apache-2.0. Upstream has no `NOTICE` file, and `kernel/LICENSE` is
byte-identical to upstream's. Whichever option is chosen:

- Keep `kernel/LICENSE` and the copyright notices in the files.
- Section 4(b) of the license asks that modified files carry a notice that
  they were changed. jerboa's modified kernel files do not have one today. A
  line in `kernel/INTERFACE.md` or a `kernel/README` saying that the tree is
  derived from Nanos at `0b92a4f4` and modified by jerboa, with the git
  history as the record of the changes, is the usual way to cover this.
- The root `NOTICE` mentions the kernel subtree only generically. It could
  name Nanos, nanovms and the base commit.
- lwIP (nanovms fork, BSD), ACPICA and mbedTLS are fetched at build time and
  linked into the kernel. The macOS package copies the root `LICENSE` and
  `NOTICE`; I did not find their license texts, or `kernel/LICENSE`, among
  the files the release scripts copy. Not verified for the Linux release
  archives.
- Under option A or B, cherry-picked commits keep their upstream author, so
  attribution comes with them. Under option C nothing changes in the license
  terms; the notices above still apply.
- If jerboa sends fixes upstream: nanovms/nanos asks for an issue before a
  pull request, and an automated workflow closes pull requests whose
  description contains Markdown markers such as `#`, `**` or `__`, or whose
  last commit has a `Co-authored-by: Claude` trailer.

## 5. Recommendation

> **This is a recommendation. The decision is the owner's.**

Option **B**, a selective cherry-pick process, with these steps:

1. Renormalize `kernel/` to LF in its own pull request, with no other change.
2. Add `kernel/UPSTREAM` with the base (`0b92a4f4`) and the listing script.
3. Take a first batch now, each as its own commit with a kernel build and the
   e2e suite: `f04f9ea3`, `cb4dc957`, `95507904`, `96bac150`, `fe05a566`,
   `8e6520b7`, `3114a3d9`, `9fe2ab36` with `0f362e70`, `ee67af23`,
   `6c521f3a` with `bcdefe99`, `fc8f95a5`, `d750cea1`. Then decide on the
   conflicting ones by hand: `834cd102` (virtqueue OOM) and `6d1691a1`
   (`MADV_DONTNEED` for file-backed mappings).
4. Review monthly and at each upstream release.

Why: the arm64 fixes in section 2c and the use-after-free fixes in 2d are bugs
jerboa has today, and most of them apply cleanly. A merge would spend most of
its effort on code jerboa removed and on the page cache, where jerboa's own
work is the reason for the fork. A permanent fork gives those fixes up for a
saving of one to two hours a month (estimate).

For the TFS extent bug, upstream offers nothing to take; the fix will be
jerboa's own.
