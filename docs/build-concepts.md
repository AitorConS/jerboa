---
layout: default
title: Build Concepts
description: "What happens when you run jerboa build: unikernels, the one-process model, language drivers, packages, volumes and the unikernel.toml reference."
nav_order: 3
---

# Build Concepts
{: .no_toc }

This page explains everything that happens when you run `jerboa build`, from
first principles. It assumes no prior knowledge of unikernels. If a build or a
boot fails, check [Troubleshooting]({% link troubleshooting.md %}) for the
exact error message.

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## What Is A Unikernel?

A container packages your app plus a userland and shares the host's Linux
kernel. A **unikernel** goes further in the other direction: it packages your
app plus a *minimal kernel* into a single bootable disk image, and runs it as
its own virtual machine.

Jerboa images boot **Jerboa's Rust kernel**
([JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel)), a small
kernel purpose-built to run exactly one application, on the Spark hypervisor.
There is:

- **no shell** — nothing interprets scripts inside the guest
- **no init system** — the kernel boots straight into your program
- **no other processes** — your program is the only thing that will ever run

What you gain: strong isolation (hardware VM boundary), small images, fast
boot, and a tiny attack surface. What you give up is described next, because it
is the single most important thing to understand about unikernels.

## The One-Process Model

The kernel runs **one process**. It implements threads, sockets, files,
and most Linux system calls your program needs — but it has **no `exec`**, and
in the images `jerboa build` makes, **no `fork`** either: the call fails with
`ENOSYS` ("Function not implemented"). A program that tries to launch a child
process therefore fails at runtime, with whatever message the program prints
for that error.

Practical consequences:

- **Setup tools that spawn helpers cannot run in the guest.** PostgreSQL's
  `initdb` fork/execs a bootstrap `postgres` process, so it can never run
  inside a unikernel. The solution is to do that work *at build time*: the
  `eyberg/postgresql` package ships a pre-initialized data directory baked
  into the image.
- **Docker-style entrypoint shell scripts do not work.** There is no `sh` to
  run them. The image must point directly at the real binary.
- **Process managers, cron daemons, and "worker pool via fork" designs do not
  work.** Multi-threading is fine; multi-process is not.

When you see a boot failure that mentions `popen`, `fork`, `Function not
implemented`, or a kernel line `unimplemented system call <n>` (logged once per
missing call), this model is almost always the reason. `jerboa build` also
warns of the system calls it finds in your program that the kernel does not
have (see [Preflight Checks](#preflight-checks)). `jerboa logs` recognizes a
set of known failure messages (missing shared libraries, out of memory, a full
disk and others) and prints an explanation automatically.

## What A Build Produces

`jerboa build` assembles three things into a bootable **Burrow disk image** (the
Rust kernel's file system), which the daemon writes with `burrow mkfs`:

1. **Your program** — a Linux ELF binary (compiled from your source, taken
   from a package, or given directly as a file path).
2. **A filesystem tree** — your source files, package files (runtimes, shared
   libraries), and any empty directories you declared.
3. **A manifest** — the boot contract: which program to start, its
   `arguments`, its `environment`, and where every file lives. You do not
   write this manifest; Jerboa generates it.

The result is stored in the daemon's image store under `name:tag`, and
`jerboa run name:tag` boots it as a VM. Metadata like default memory, CPUs,
and port publishes ride along in the image manifest.

### Software bill of materials

Every build also writes a **software bill of materials** (SBOM): a
[CycloneDX 1.6](https://cyclonedx.org/) document listing what the image
contains. The daemon stores it with the disk, `jerboa images sbom <ref>`
prints it, and `jerboa build --sbom <file>` also writes it to a file. It lists:

| Source | Components | Package URL |
|---|---|---|
| Packages from `--pkg`, `[build] pkgs` or a language driver | name, version, platform, archive SHA-256 | `pkg:generic/eyberg/python@3.12.0?platform=linux%2Famd64` |
| Go binaries: the program and any ELF from your project or a stage | the Go toolchain and every module compiled in, from the binary's build info | `pkg:golang/github.com/spf13/cobra@v1.10.2`, `pkg:golang/stdlib@1.24.0` |
| npm modules: each `node_modules/<module>/package.json` | name, version, declared license | `pkg:npm/express@4.19.2` |
| Python distributions: each `*.dist-info/METADATA` or `*.egg-info/PKG-INFO` | name, version, declared license | `pkg:pypi/flask@3.0.3` |
| Rust: `Cargo.lock` of the project | every crate from a registry or git, with its checksum | `pkg:cargo/serde@1.0.200` |

The document's subject (`metadata.component`) is the program the image runs,
with its SHA-256, and the image's platform is the `jerboa:platform` property.
Scanners that read CycloneDX, such as osv-scanner, can check it for
known vulnerabilities.

The same inputs give the same document: components are sorted, the serial
number is derived from the content, and the timestamp is `SOURCE_DATE_EPOCH`
(left out when it is unset). A `Cargo.lock` also pins crates used only to
build or test, so a Rust image's list can be longer than what it links.

### What kind of binary can boot?

The program must be a **Linux ELF binary for x86_64** (or arm64). It can be:

- **Statically linked** (a Go binary with `CGO_ENABLED=0`, a Rust binary
  built for `x86_64-unknown-linux-musl` or `aarch64-unknown-linux-musl`):
  nothing else is needed.
- **Dynamically linked**: then its *dynamic loader* (e.g.
  `/lib64/ld-linux-x86-64.so.2`) and *every shared library* it needs must
  also be inside the image. Packages ship these in their `sysroot/`.

A Windows `.exe` or a macOS binary can never boot. Jerboa's language drivers
always cross-compile for Linux, so you do not have to think about this unless
you bring your own binary.

## Language Drivers

`jerboa build <dir>` detects the project type from marker files, or you can
force it with `--lang` / `[build] lang`:

| Lang | Detected by | What it does |
|---|---|---|
| `go` | `go.mod` | `go build` with `CGO_ENABLED=0`, `GOOS=linux`, `-trimpath`, stripped symbols → static ELF |
| `rust` | `Cargo.toml` | `cargo build --release --target <arch>-unknown-linux-musl` (`x86_64` or `aarch64`, the host's architecture) → static ELF (install the target once, e.g. `rustup target add x86_64-unknown-linux-musl`) |
| `node` | `package.json` | Install production dependencies when manifests, lockfiles, runtime or platform change, or `node_modules/` is absent; ships your sources, `node_modules` (without its `.bin` launchers) and the Node runtime package (version from `engines.node`, default 20). Symlinks to files inside the project are packaged with their target's content |
| `python` | `pyproject.toml` or `requirements.txt` | `pip install` into `packages/` as **Linux wheels** (`manylinux` for x86_64 or aarch64, whatever your host OS is); ships sources plus the Python runtime package (version from `requires-python`, default 3.12); sets `PYTHONPATH=/packages` |
| `raw` | never auto-detected | no compilation; the program comes from a package (see below) |

For interpreted languages the *program* is the runtime binary (node, python)
and your script is passed as the **entrypoint** — argv[1] of the runtime.

### Raw mode

`lang = "raw"` is for anything prebuilt: databases, JVM apps, compiled
binaries from the ops ecosystem. Nothing is compiled; the program is resolved
from the files of the packages you declare. Which binary runs is decided by,
in priority order:

1. `[program] path` in `unikernel.toml`, plus `[program] args`
2. the `Program`/`Args` that the ops package itself declares in its
   `package.manifest` — so for well-formed ops packages you can omit
   `[program]` entirely

## Packages

A **package** is a versioned bundle of prebuilt files — a language runtime, a
database server, shared libraries — that gets merged into your image. Two
sources exist:

- **`ops`** (default): the [nanovms/ops](https://ops.city) ecosystem at
  `repo.ops.city`. Thousands of prebuilt packages, addressed as
  `<namespace>/<name>:<version>` (e.g. `eyberg/postgresql:11.3.0`). Ops
  packages ship a `sysroot/` tree (libraries, data files) that is preserved
  in the image, and a `package.manifest` describing how to start the program.
- **`jerboa`**: the first-party index. It will become the default in the
  future; today `ops` is the default source.

Declare packages in `unikernel.toml` so builds need no flags:

```toml
[build]
lang = "raw"
pkgs = ["eyberg/postgresql:11.3.0"]
pkg_source = "ops"
```

or pass them per-build with `--pkg <ref>` (repeatable). Flags append to the
`pkgs` list; an explicit `--pkg-source` flag overrides `pkg_source`.

Useful commands:

```sh
jerboa pkg search postgres        # search the remote index
jerboa pkg get eyberg/mysql:5.7.29
jerboa pkg list                   # locally cached packages
```

Node and Python builds resolve their runtime package **automatically**
(`node:20`, `python:3.12`) — you only declare extra packages. With the ops
source the runtime comes from the `eyberg` namespace only; when it has no
package for that version or architecture the build fails rather than take
another publisher's, and `--pkg <namespace>/node:20` picks one explicitly.

If a file from your project and a file from a package land at the same path in
the image (for example, both ship a `README.md` at the root), **your project's
file wins**, just like a `COPY` in a Dockerfile replaces what the base image had
there. Two packages that place different files at the same path still fail the
build.

On an Apple Silicon Mac, packages are downloaded in their ARM64 variant. See
[Using Jerboa on macOS]({% link macos-guide.md %}#building-images-for-the-mac).

## The Program Path (And Its Trap)

For raw builds, `[program] path` is matched against the package's files by
exact path, path suffix, or basename. **Always give the full in-image path**
when the package ships an install tree:

```toml
[program]
path = "/usr/local/pgsql/bin/postgres"   # ✓
# path = "postgres"                      # ✗ may match a stub at the image root
```

Two things go wrong with bare names:

1. Some packages ship a same-named **launcher stub at the image root**
   (`/postgres`) alongside the real binary. The basename match finds the stub.
2. Programs like PostgreSQL locate their install prefix (`../share`, `../lib`)
   through their own executable path (`/proc/self/exe`), and resolve
   `$ORIGIN`-relative shared libraries the same way. Run from the wrong path,
   they fail with `could not locate my own executable path`.

Jerboa executes the program *from its real package location* when you give the
full path, so both mechanisms work.

## Environment Variables

Environment baked into the image comes from three layers; later layers win:

1. the ops package's `package.manifest` `Env` (e.g. `HOME`, paths the runtime
   expects)
2. the language driver (e.g. `PYTHONPATH=/packages` for pip installs)
3. `[env]` in `unikernel.toml` — your values, highest priority

`jerboa run -e KEY=VALUE` adds/overrides at run time.

## Disk Space And Writable Paths

By default the image's file system has room for its contents plus a quarter
more and 64 MiB for what the program writes (temporary files, logs). A Burrow
file system does not grow with its disk, so if the program writes more than
that at runtime (a database, large caches), reserve room:

```toml
[build]
disk_size = "1G"    # boot disk size; the rest is free space
```

`burrow mkfs` then makes the file system at least that size, and `disk_size`
is recorded in the image as the smallest boot disk a VM of it gets. `jerboa push`
uploads only the 1 MiB chunks of the disk that hold data, so the free space
costs nothing to push or pull (see [Registry]({% link registry.md %})).

And every directory the program writes to must **exist in the image**:

```toml
[build]
dirs = ["/data", "/tmp/cache"]
```

`dirs` is also how you create **volume mount points**: a volume can only be
mounted onto a directory that already exists in the root image.

## Preflight Checks

Before assembling the image, `jerboa build` statically verifies things that
would otherwise only fail at boot, inside the guest, with a cryptic message:

- the program is a 64-bit Linux ELF for a supported architecture
- if dynamically linked: its interpreter is present in the image at the exact
  path the binary requests, and the full closure of shared libraries
  (`DT_NEEDED`, followed recursively) resolves against the image contents
- the entrypoint script (node/python) is among the packed files

Errors abort the build with an explanation and a fix hint. Skip with
`--no-preflight` if you know better than the check.

When the image is written, `burrow mkfs` also reads the program's code for the
system calls it makes and `jerboa build` prints a warning for each one the
kernel does not have. The image is made all the same: a program may never
reach a call it links. A dynamically linked program's calls live in its C
library, which is not read, so the list holds calls the program certainly
makes, not every call it may make.

## Smoke Testing

`jerboa build . --name app --smoke` boots the image once right after building,
watches the serial output for about eight seconds for known failure signatures
(fork/exec attempts, missing libraries, OOM), then stops and removes the test
VM. It turns "the build succeeded but does it boot?" into part of the build.

## Volumes And Seeding

Everything inside the root image is **ephemeral** — it lives and dies with the
VM. For data that must survive `jerboa rm`, mount a **volume** (a separate Burrow
disk):

```sh
jerboa volume create data --size 1G
jerboa run app:latest -v data:/data
```

A fresh volume is empty. Mounting an empty volume over a path that has baked
data (e.g. a pre-initialized database at `/db`) *shadows* that data — so the
volume must be **seeded** once first. Create and seed in one step:

```sh
jerboa volume create pgdata --size 1G \
  --seed-pkg eyberg/postgresql:11.3.0 --src /db
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

`--src /db` selects the in-package subtree whose *contents* become the volume
root; mounting the volume at `/db` restores them at the same place.

## Importing From Docker Images

`jerboa pkg from-docker` turns a binary inside a Docker image into a local
package (requires Docker on the build machine). Each file is stored at its real
absolute path inside the container, so the binary's interpreter (`/lib64/…`) and
shared libraries (`/lib/…`) land where the ELF references them.

```sh
# redis starts through a shell script (docker-entrypoint.sh), so point --file at
# the real binary — a unikernel runs exactly one program, with no shell.
jerboa pkg from-docker redis:7.2 redis:7.2 --file /usr/local/bin/redis-server
jerboa build . --name redis
```

The build reads a `unikernel.toml` that names the package and the program to run
(`[program]` explicitly selects what the raw build will execute):

```toml
[build]
lang = "raw"
pkgs = ["redis:7.2"]
pkg_source = "jerboa"

[program]
path = "/usr/local/bin/redis-server"
```

Without `--file`, the binary is derived from the image's own `Entrypoint`/`Cmd`
and resolved on the container's `PATH`. The shared-library closure is read
directly from the image's exported filesystem (no `ldd`/`cat` inside the image),
so it works even on `scratch` or distroless images that ship no shell or
coreutils. Images that start through a shell script (the common
`docker-entrypoint.sh` pattern) cannot be derived automatically — there is no
shell in a unikernel — so pass `--file` with the real binary the script
eventually launches.

For platform variants, local sysroots and tested ARM64 examples, see
[Linux ARM64 packages on macOS]({% link packages-arm64.md %}).

## Scaffolding: `jerboa init`

```sh
jerboa init            # detects the language, writes a commented unikernel.toml
jerboa init --lang raw # template for package-driven builds
```

The generated file documents every field inline, including the pitfalls
described on this page.

## unikernel.toml Reference

```toml
[build]
lang = "go"              # go | node | python | rust | raw
entrypoint = "./cmd/api" # driver-specific entry (Go package path, node/python script)
args = []                # extra arguments for the build tool
run = ["npm run build"]  # shell commands before packaging (Dockerfile RUN analogue;
                         # these run on the BUILD machine, which has a shell — the guest does not)
pkgs = []                # packages to include (e.g. ["eyberg/postgresql:11.3.0"])
pkg_source = "ops"       # "ops" (default) or "jerboa"
disk_size = "1G"         # minimum file system and boot disk size (free space for
                         # runtime writes); empty chunks are not pushed
include = ["server.js", "lib", "node_modules"]  # optional allowlist of project paths
                         # (node/python/raw); `jerboa build --size-report` shows what is left
dirs = ["/data"]         # empty directories to create (mount points, scratch paths)
install_scripts = false  # let npm run dependencies' install scripts (off by default)
sandbox = true           # confine build steps on the build machine (default true;
                         # false needs `jerboa build --allow-unsandboxed`)
network = false          # let `run` commands reach the network (off by default;
                         # true needs `jerboa build --allow-build-network`)

[program]                # raw builds only
path = "/usr/local/pgsql/bin/postgres"  # full in-image path of the program
args = ["-D", "/db"]     # argv[1..]; argv[0] is the program path
                         # omit the whole section to inherit Program/Args from
                         # the ops package's package.manifest

[env]                    # environment baked into the image (highest priority)
KEY = "value"

[run]                    # defaults inherited by `jerboa run` (flag > [run] > built-in)
memory = "512M"
cpus = 1
ports = ["5432:5432"]    # applied when no -p is given (on Linux, without --network
                         # the VM joins the `default` network to publish them);
                         # always published on 127.0.0.1 (a bind address here is
                         # ignored); `-p` overrides them

[[stages]]               # optional multi-stage builds
name = "frontend"
lang = "node"
# copy_from = [{ stage = "...", src = "...", dst = "..." }]
```

## Next

- [Troubleshooting]({% link troubleshooting.md %}) — common errors, decoded
- [Getting Started]({% link getting-started.md %})
- [CLI Reference]({% link cli-reference.md %})
