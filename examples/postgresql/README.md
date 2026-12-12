# PostgreSQL on Jerboa

This builds a unikernel that boots PostgreSQL and accepts connections on port
5432, using the `eyberg/postgresql:11.3.0` package pulled from the `ops`
ecosystem.

## Why there is no `initdb` step

A PostgreSQL data directory normally has to be initialized with `initdb` before
the server can start. `initdb` **cannot run inside a unikernel**: it fork/execs
the `postgres` bootstrap process (and other helper binaries), and Jerboa's
kernel runs one program, with no `exec` (and no `fork` in the images `jerboa
build` makes). See
[The One-Process Model](../../docs/build-concepts.md#the-one-process-model).

The `eyberg/postgresql` package sidesteps this by **shipping a pre-initialized
cluster** inside the package (`sysroot/db`, containing `PG_VERSION`, `base/`,
`global/`, …). It is baked into the image at `/db`, so the server can start
against it directly — exactly what the upstream ops package manifest does
(`Args: ["/usr/local/pgsql/bin/postgres", "-D", "db"]`).

## Build and run

```sh
jerboa network create pgnet
jerboa build . --name postgresql
jerboa run postgresql --network pgnet -p 5432:5432
jerboa logs <id>     # → "database system is ready to accept connections"
```

The package (`eyberg/postgresql:11.3.0`) and its source (`ops`) are declared in
`unikernel.toml` under `[build] pkgs` / `pkg_source`, so the build needs no
`--pkg` flags. Add `--smoke` to boot-test the image right after building.

`memory` (`512M`), `cpus`, and the published port (`5432:5432`) come from
`[run]` in `unikernel.toml` and are inherited automatically; the port publishes
because the VM joined `pgnet`. Any explicit flag (`--memory`, `--cpus`, `-p`)
still overrides the baked default.

## How the `unikernel.toml` works

- `lang = "raw"` — no compilation; the binaries come from the declared package.
- `pkgs = ["eyberg/postgresql:11.3.0"]` / `pkg_source = "ops"` — the package and
  where it comes from, baked into the config so builds are reproducible without
  flags.
- `[program] path = "/usr/local/pgsql/bin/postgres"` — the full in-image path,
  so the binary runs from its real install location and can locate its prefix
  (`../share`, `../lib`) via `/proc/self/exe` and resolve `$ORIGIN`-relative
  shared libraries such as `libpq.so.5`. Pointing at a bare `postgres` would
  instead match a same-named launcher stub at the image root (`/postgres`) and
  fail with *"could not locate my own executable path"*.
- `[program] args = ["-D", "/db", ...]` — run against the pre-seeded cluster.
- `disk_size = "1G"` — reserves scratch space inside the root image for the
  database files and runtime writes (WAL, temp, sockets).

## Persistence (seeded volume)

`/db` baked into the image is **ephemeral** — removing the VM (`jerboa rm`)
discards the data. To make the database durable, put the cluster on a volume
(a Burrow file system). A freshly created volume is empty, and mounting an empty volume over
`/db` would just shadow the seeded data — so the volume has to be **seeded once**
with the initialized cluster before it is mounted. `jerboa volume seed` does
this: it writes a package subtree into the volume's file system with
`burrow mkfs`.

```sh
# 1. Create the volume and seed it with the package's pre-initialized
#    cluster in one step (/db → volume root)
jerboa volume create pgdata --size 1G \
  --seed-pkg eyberg/postgresql:11.3.0 --src /db

# 2. Run with the volume mounted at /db (it shadows the baked copy)
jerboa network create pgnet
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

(`jerboa volume seed` still exists for re-seeding an existing volume — it
reformats and resets it to the seed state.)

Now the data survives recreating the VM:

```sh
jerboa stop <id>          # graceful: postgres checkpoints and clears its lock
jerboa rm <id>            # remove the VM entirely
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
jerboa logs <id>          # → "database system was shut down at <your last stop>"
```

The shutdown timestamp in the new VM's log matches when you stopped the previous
one (not the package's original `2023-…` build time), confirming the writes
persisted on the volume across `jerboa rm`. Wipe the data with
`jerboa volume rm pgdata` (and re-seed to start fresh).

> **Stop with `jerboa stop`.** Spark asks the kernel to shut down, on every
> platform: the kernel signals postgres, gives it a grace period, syncs the
> disks and powers off, so postgres checkpoints and removes `postmaster.pid`.
> After `jerboa stop --force`, a crash, or a postgres that does not finish in
> the grace period, the lock stays on the volume and the next boot may refuse
> to start (*"pre-existing shared memory block … is still in use"*). The data
> survives either way — postgres replays its write-ahead log — so delete
> `postmaster.pid` from the volume to boot again, rather than re-seeding, which
> resets the database. See [troubleshooting](../../docs/troubleshooting.md).

## Notes

- `postgres` is configured with `-c listen_addresses=*` so it accepts
  connections on the managed-network interface, not just the Unix socket.
- The kernel serves `/etc/hosts` with `localhost` at 127.0.0.1, so the
  statistics collector's `localhost` UDP socket resolves. On the C kernel of
  earlier releases it did not, which gave a benign `could not resolve
  "localhost"` warning and a disabled statistics collector.
