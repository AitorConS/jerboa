---
layout: default
title: Benchmarks
description: "jerboa-bench compares jerboa daemons with each other and with Docker, with one binary, shuffled repeated runs and separate phases."
nav_order: 16
---

# Benchmarks
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

`jerboa-bench` compares Jerboa daemons (two builds, or two settings) with each
other and with Docker. It is built to give numbers you can defend:

- **One binary everywhere.** A static test service (`cmd/jerboa-bench/testapp`)
  is built once. The harness packages it as a Jerboa image and as a
  `FROM scratch` Docker image, then checks the SHA-256 of the binary inside each
  image. It refuses to run if they differ.
- **Repeated, randomized runs.** Warmup rounds come first. The measured runs of
  all runtimes are then shuffled together with a seed, so drift on the host
  (thermal throttling, page cache, background jobs) does not favor one runtime.
  Summaries report the median with a bootstrap 95% confidence interval, plus
  p90, p99 and mean±SD.
- **Separate phases.** Each run records `create` (the CLI returns), `ready`
  (the first successful probe through the published port), `stop` and
  `remove` separately.
- **Separate sizes.** Each image reports its logical size, allocated size and
  compressed download size (gzip, plus zstd -19 when `zstd` is installed).

## Running it

```sh
go build -o dist/jerboa-bench ./cmd/jerboa-bench

# Linux: one daemon as your user (it needs only /dev/kvm), with its own state.
HOME=/tmp/bq jerboad --host unix:///tmp/bq.sock \
  --spark-bin "$SPARK_BIN" --jerboa-kernel "$JERBOA_KERNEL" --burrow "$BURROW" &
HOME=/tmp/bq jerboa --host unix:///tmp/bq.sock network create benchq --subnet 10.231.0.0/24

dist/jerboa-bench --jerboa dist/jerboa \
  --runtime spark=jerboa,host=unix:///tmp/bq.sock,network=benchq,store=/tmp/bq/.jerboa/images \
  --runtime docker=docker \
  --runs 30 --warmup 3 --idle-sample 10s --load-duration 10s --load-direct \
  --out bench.json
```

The run writes `bench.json` (metadata, image sizes, summaries and every run),
`bench.csv` (one row per run) and prints a summary table.

The nightly `image-benchmarks` job runs the same harness on the KVM runner
through `scripts/nightly-image-bench.sh`: one `jerboad` built from the commit,
running unprivileged on Spark with the Rust kernel and its own home, socket
and network, against Docker when the runner has it. It uploads these files as
artifacts.

### Runtime options

`--runtime label=kind[,key=value...]` is repeatable. `kind` is `jerboa` or
`docker`.

| Option | Applies to | Meaning |
|---|---|---|
| `host` | jerboa | Daemon endpoint |
| `network` | jerboa | Network to join (required on Linux for port publishing) |
| `store` | jerboa | The daemon's `--store`, used to measure image sizes (default `~/.jerboa/images`) |
| `kernel` | jerboa | The kernel the test app's image is built for, `jerboa` (the Rust kernel, the only one), which the daemon needs `--jerboa-kernel` for |
| `bin` | jerboa | A different `jerboa` CLI for this runtime |
| `image` | both | Use a prebuilt image instead of the test app (sizes and binary verification are skipped) |
| `args` | both | Extra, space-separated `run` flags, e.g. `args=--memory 512M` or `args=-e POSTGRES_HOST_AUTH_METHOD=trust` |

## What the numbers mean

| Metric | Jerboa | Docker |
|---|---|---|
| `create_ms` | `jerboa run` returns (image resolved, boot disk cloned and verified, Spark launched) | `docker run -d` returns |
| `ready_ms` | First 2xx from `--ready` (default `http:/ready`) through the published port, measured from the start of `create` | Same |
| `stop_ms` / `remove_ms` | `jerboa stop` / `jerboa rm` | `docker stop` / `docker rm` |
| `mem_*_mib` | Resident memory of the Spark process (guest RAM it has touched plus VMM overhead) | Container cgroup usage from `docker stats` |
| Image `logical` | Disk image size | `docker image inspect` size |
| Image `allocated` | Blocks the disk image occupies on the host | — |
| Image `gzip` / `zstd` | Compressed disk image | Compressed `docker save` output |

Memory figures measure different boundaries. A VM's resident set includes its
guest kernel and page cache, while a container's cgroup excludes the shared host
kernel. Report both definitions together, not as a single "memory" column.

On macOS, Docker Desktop runs containers inside a Linux VM, so a comparison
with Docker there measures that VM too. Publish comparisons from Linux hosts.

## Service workloads

### HTTP and published-port overhead

`--load-duration` runs a closed-loop HTTP load test (`--load-concurrency`
keep-alive connections against `--load-path`) after each measured run is
ready. With `--load-direct` on Linux, it also loads the guest or container IP
directly. The difference between `load_published_*` and `load_direct_*` is the
cost of port publishing: Jerboa's userspace forwarder versus Docker's proxy or
NAT.

### Databases

`--load-cmd` replaces the HTTP test with any command. `{host}` and `{port}` are
substituted, and `--load-metric` extracts the result from the command's output.
For example, PostgreSQL with pgbench:

```sh
dist/jerboa-bench --jerboa dist/jerboa --guest-port 5432 --ready tcp \
  --runtime pg=jerboa,host=unix:///tmp/bq.sock,network=benchq,image=postgresql:latest \
  --runtime docker=docker,image=postgres:11,args=-e POSTGRES_HOST_AUTH_METHOD=trust \
  --runs 10 --warmup 1 \
  --load-cmd 'pgbench -h {host} -p {port} -U postgres -i -s 10 postgres >/dev/null && pgbench -h {host} -p {port} -U postgres -c 8 -j 4 -T 30 postgres'
```

A TCP probe can succeed on a published port before the database accepts
queries, so keep the initialization step (`pgbench -i`) in the command.

## Profiling storage

- Compare settings as separate runtimes (`args=...`) in one run, for instance
  two `--disk-iops` limits. They then share the same randomized schedule.
- `jerboa build --size-report` shows which programs, packages, npm modules
  and Python distributions make up an interpreted-language image.

## Comparing two builds

`scripts/benchmark-compare.py` answers "did this change make anything
slower?". It runs `scripts/benchmark-regressions.py` for a base build and a
new build, alternating which goes first, and compares the medians:

```sh
scripts/benchmark-compare.py --packages PACKAGES --fio-engine psync \
  --base-bin BASE/dist/macos-arm64 --base-firecracker BASE/spark \
  --new-bin  NEW/dist/macos-arm64  --new-firecracker  NEW/spark \
  --rounds 3
```

`--base-firecracker` and `--new-firecracker` keep their old names but name
each build's Spark executable. Each `BIN` directory holds `jerboa`, `jerboad`,
the Rust kernel as `jkernel` and `burrow`; `--base-jerboa-kernel`,
`--new-jerboa-kernel`, `--base-burrow` and `--new-burrow` point elsewhere.
`PACKAGES` holds the `sysbench`, `iperf3` and `fio-noshm` packages for the
guest architecture.

It reports start-up, VM-to-VM TCP, random read and random write, and exits
with status 1 when the new build is worse than the base by more than the
metric's threshold (10%, and 20% for random write) and, with two or more
rounds, no new round is as good as the worst base round. `--base` and `--new`
compare `results.json` files that already exist.

The Rust kernel has no Linux AIO, so pass `--fio-engine psync` (the default,
`libaio`, is for the C kernel the script was first written for); both builds
then use it for random read and write.

It needs a host that can run guests, so it is not part of the hosted CI:
GitHub's macOS runners have no Hypervisor.framework. Run it before merging a
change to the kernel, the daemon's VM path or the VMM. Quit Docker Desktop
first: it lowers random write.

What was tried on macOS before 0.1.0, on the C kernel, what was kept and what
was rejected is in [the macOS performance log](benchmarks/macos-performance-log.md).
Its numbers are historical; read it before repeating an experiment.
