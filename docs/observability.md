---
layout: default
title: Observability
description: "jerboa's observability: the daemon's /metrics and /health endpoints, the metrics it exports and how to enable them."
nav_order: 7
---

# Observability
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

Jerboa exposes observability from the daemon, not the CLI. The flags below are
`jerboad`'s; on macOS and Windows, where `jerboa daemon start` runs the daemon,
`jerboa daemon start --metrics-addr ... --ui-addr ... --trace-addr ...
--log-format ...` passes them and keeps them for later starts (see the
[CLI reference]({% link cli-reference.md %}#daemon-commands)). On Linux add
them to the `jerboad` service.

## Metrics

Enable with:

```bash
jerboad --metrics-addr 127.0.0.1:9090
```

On loopback metrics need no token, and requests must name `localhost` or a
loopback address in `Host`, so a web page cannot read the endpoint through DNS
rebinding. To serve metrics on another address, or the dashboard at all, give
the daemon a read-only token with `--observability-token-file` (a `0600` file)
or `JERBOA_OBSERVABILITY_TOKEN`; without one the daemon refuses to start, unless
you pass `--insecure`. Off loopback the token must be at least 32 characters
(`openssl rand -hex 32`). Scrapers send it as `Authorization: Bearer <token>`.
An address that sends 10 wrong tokens gets `429 Too Many Requests`, without
its token being checked, until it slows down to one try a second.
`jerboa daemon start --metrics-addr ... --ui-addr ...` generates the token and
stores it as `observability_token` in `~/.jerboa/config.toml`.

Endpoints:

- `/metrics`: Prometheus metrics, with the token when one is set
- `/health`: answers `ok`, without a token, for liveness probes

The daemon exports these metrics:

| Metric | What it counts |
|---|---|
| `jerboa_vms_created_total`, `jerboa_vms_starting_total`, `jerboa_vms_running_total`, `jerboa_vms_stopping_total`, `jerboa_vms_stopped_total` | VMs currently in each state (gauges, despite the suffix) |
| `jerboa_vm_starts_total`, `jerboa_vm_stops_total`, `jerboa_vm_errors_total` | VM lifecycle events |
| `jerboa_vm_restarts_total` | Restarts of a stopped VM by its restart policy (`--restart`) |
| `jerboa_push_total`, `jerboa_pull_total` | Image pushes and pulls the daemon attempted (`jerboa push`, `jerboa pull`, and `jerboa run` of an image it pulls; not `jerboa push --index`, which the CLI writes itself) |
| `jerboa_push_errors_total`, `jerboa_pull_errors_total` | Those pushes and pulls that failed |
| `jerboa_port_forwards_active` | Published ports (`-p`) of running VMs, which the host forwards to them |
| `jerboa_images_total` | Images in the store |
| `jerboa_build_info` | The daemon's version, as the `version` label |
| `jerboa_start_time_seconds` | When the daemon started (Unix time) |

The VM state gauges, `jerboa_port_forwards_active` and `jerboa_images_total`
are refreshed every 5 seconds. Networks are the daemon's own switch, so there
is no `jerboa_bridge_count`.

## Tracing

Enable with:

```bash
jerboad --trace-addr localhost:4317
```

The daemon emits VM lifecycle spans through OTLP gRPC. Spans go to a collector
on this host in plain text and to any other host over TLS; set
`OTEL_EXPORTER_OTLP_INSECURE=true` to send them unencrypted anyway.

## Logging

Enable JSON logs with:

```bash
jerboad --log-format json
```

The daemon defaults to text logs. Where they go:

- Linux (the service `install.sh` writes): the journal, `journalctl -u jerboad`
- macOS and Windows: `~/.jerboa/jerboad.log` (`%USERPROFILE%\.jerboa\jerboad.log`
  on Windows), which `jerboa daemon logs [-f]` prints

## Dashboard

Enable with:

```bash
jerboad --ui-addr 127.0.0.1:8080 --observability-token-file /etc/jerboa/observability-token
```

The dashboard needs the token even on loopback, since every local user can
reach `127.0.0.1` and it shows VM names, addresses and serial logs. A browser
is sent to `/ui/login`, which checks the token and sets an HttpOnly session
cookie named after the dashboard's port (`jerboa_ui_8080`). The cookie never
holds the token: browsers send a cookie to every port of a host, so it only
opens this dashboard, for 12 hours or until the daemon restarts, and is not
accepted by `/metrics`, which takes the token only as
`Authorization: Bearer`. The session is also bound to the address the browser
signed in from (all loopback addresses count as one), so a cookie replayed
from anywhere else is refused with 401; a browser whose address changes signs
in again. Requests from an address inside a jerboa network's subnet, which is
where guests connect from, are refused with 403 whatever they carry. The
dashboard lists which environment variables a VM has, not their values.

Wrong sign-ins and bearer tokens sent to the dashboard are limited per
address, as on `/metrics`: after 10 wrong tokens an address gets `429` until
it slows down to one try a second (IPv6 addresses count by their /56). Other
addresses are not affected, so one client guessing cannot keep you from
signing in.

Routes:

- `/ui`
- `/ui/api/vms`
- `/ui/api/vm/{id}`
- `/ui/api/vm/{id}/logs`
- `/ui/api/vm/{id}/stats`

## VM Stats

CLI command:

```bash
jerboa stats <id>
jerboa stats <id> --watch
```

The figures are the host's view of the VM's Spark process: on Linux its CPU
and resident memory, read from `/proc` (source `procfs`); on macOS
(`darwin-libproc`) and Windows (`windows`) also its disk I/O, with a `-tree`
suffix when the Spark supervisor and the VMM and network processes below it
are counted together, and `fallback` with zero figures when they cannot be
read. Network bytes are counted where the guest's traffic leaves the VM. With memory reclaim (on by default; `jerboad
--memory-reclaim=false` turns it off) the memory figure goes down a few
seconds after the guest frees memory.

## Serial Log Retention

The daemon keeps an in-memory serial log buffer per VM.

Daemon flag:

```bash
jerboad --vm-log-max-bytes 8388608
```

`0` keeps the built-in default of 4 MiB per VM.

`jerboa logs -f` follows the retained log buffer until the VM stops.

## SQLite VM Store

Use:

```bash
jerboad --vm-store sqlite
```

The daemon migrates file-backed VM state into SQLite on first use. The file
registry is left as it was, so going back to `--vm-store file` finds the
records it had. Each VM is taken over once: the database remembers which ones
it migrated, and a VM you remove afterwards does not come back from the file
it left behind. The database file is created readable by its owner only.
