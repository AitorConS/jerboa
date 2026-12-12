---
layout: default
title: CLI Reference
description: "Every jerboa command and flag: VMs, images, packages, networks and DNS, volumes, compose, configuration and jerboad's own flags."
nav_order: 4
---

# CLI Reference
{: .no_toc }

## Table of contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## Global Flags

Every `jerboa` command accepts:

| Flag | Description |
|---|---|
| `-H, --host` | Daemon endpoint override |
| `--store` | Local client-side store root used by commands that touch client-owned state |
| `--output table\|json` | Output format |
| `-V, --verbose` | Show raw build/download output |
| `-v, --version` | Show CLI version |

Endpoint resolution order:

1. `--host`
2. deprecated `--socket`
3. `JERBOA_HOST`
4. `[daemon] endpoint` in `~/.jerboa/config.toml`
5. platform default

Defaults:

- Linux: `unix:///var/run/jerboad.sock`. A machine set up with `install.sh`
  does not use this default: the installer runs the daemon on
  `tcp://127.0.0.1:7890` with a token and writes both to the installing
  user's `~/.jerboa/config.toml` (see
  [Getting Started]({% link getting-started.md %}#linux))
- macOS: `unix://~/.jerboa/jerboad.sock`
- Windows: `unix://%USERPROFILE%\.jerboa\jerboad.sock`; the client starts the daemon on it when a daemon-backed command finds nothing there

Authentication token resolution:

1. `JERBOA_AUTH_TOKEN`
2. `[daemon] token` in `~/.jerboa/config.toml`

`JERBOA_RELEASE_BASE` replaces the release origin (`https://releases.jerboa.dev`)
that `jerboa version` reads, for a mirror or a staging
origin. Manifests from it must still carry the release signature.

---

## Core VM Commands

### `jerboa snapshot`

In-place snapshots of VMs on named networks, on Apple Silicon, on Linux with
KVM and on Windows with the Windows Hypervisor Platform:

```sh
jerboa snapshot create <vm> <name>
jerboa snapshot restore <vm> <name> [--discard-volume-changes]
jerboa snapshot ls --output json
jerboa snapshot inspect <name>
jerboa snapshot rm <name>
```

Creation pauses and resumes a running VM. Restore requires the same VM to be
stopped and resumes its captured memory and ephemeral root disk in place,
with its volumes opened in place. A volume that changed since the snapshot
(a plain `jerboa stop` writes to it as the guest unmounts it) is refused;
`--discard-volume-changes` puts the snapshot's copy back in each writable
volume first, discarding everything written to it since the snapshot.
VMs without a named network are rejected (`UNSUPPORTED_CAPABILITY: v1
snapshots require a VM attached to a named Jerboa network`), and so is every
VM on an ARM64 host whose VMs get a GICv2, such as a Raspberry Pi 4 or 5
(`... this host gives VMs a GICv2 interrupt controller, and Spark snapshots
only a GICv3`). Existing TCP
connections do not survive; snapshots are not portable backups and restore
only on the host, VMM version and CPU they were taken on. See
[VM snapshots]({% link snapshots.md %}) for quotas, compatibility and recovery.

### `jerboa run <image>`

Create and start a VM from:

- an image reference like `hello:latest` or `jerboa/traefik`. An image the
  daemon does not store is pulled first when it is a registry reference
  (`namespace/repository[:tag]`), with the same steps and signature check as
  `jerboa pull`; `--pull` changes that
- a disk image path on the daemon's filesystem. This is accepted only from a
  client connected through the daemon's Unix socket; the path must be
  absolute, name a regular file, and the file must belong to the calling user
  (root and the daemon's own user may name any). Over TCP, which is how the
  Linux installer sets the CLI up, and on Windows, it is refused with `image paths are
  accepted only from local clients; build or pull the image instead`.

Key flags:

| Flag | Description |
|---|---|
| `--memory` | VM memory, default `256M` |
| `--cpus` | vCPU count, default `1` |
| `-p, --port` | Port mapping `[bindaddr:]host:guest[/tcp\|udp]`; without a bind address the port publishes on all interfaces, `127.0.0.1:host:guest` restricts it to localhost |
| `-e, --env` | Repeatable environment variable |
| `--env-file` | Read env vars from file; explicit `-e` flags override matching keys |
| `--name` | Human-readable VM name |
| `--rm` | Auto-remove after stop |
| `-v, --volume` | Named volume mount `name:path[:ro]` |
| `--attach` | Stream serial console and block |
| `--raw` | With `--attach`, keep terminal control sequences in the console output |
| `-d, --detach` | Detached mode, default `true` |
| `--network` | Managed network name, or `none` for no network (Linux): image ports are then not published, with a notice. On Linux, a VM that publishes ports without `--network` joins the [`default` network](#the-default-network), and `--network default` works before that network exists |
| `--ip` | Static guest IP, requires `--network`; omitted, the daemon allocates one from the network's subnet |
| `--health-check` | `tcp:PORT` or `http:PORT:/path`. Probed every 10 s with a 3 s timeout; 3 failures in a row mark the VM unhealthy. An HTTP probe is healthy on any 2xx or 3xx status and does not follow redirects: a redirect is the answer |
| `--restart` | `never`, `on-failure`, `always[:max-retries]` |
| `--pull` | When to pull the image from its registry: `missing` (default; only when the daemon does not store it), `always` (pull the tag again first) or `never` (run only a stored image) |
| `--verify` | Signature verification mode: `off`, `warn`, `enforce` |
| `--cpu-shares` | CPU weight of the VM's Spark process, 1-10000. Linux: a cgroup v2 `cpu.weight`; macOS: process priority; Windows: refused |
| `--memory-max` | Memory limit of the VM's Spark process. Linux: a cgroup v2 `memory.max`; macOS: the VM is stopped when its resident memory exceeds it (checked every 100 ms); Windows: refused |
| `--emulate-x86` | Refused: Spark has no x86 emulation (`x86 emulation is not available`). An image runs only on a host of its own architecture |
| `--disk-iops` | Boot-disk IOPS throttle |
| `--disk-bps` | Boot-disk throughput throttle |
| `--disk-io-engine` | Host block I/O engine for every drive: `sync` (default). `async` is refused: Spark runs block I/O on its own workers |
| `--volume-cache` | Volume flush handling: `writeback` (default; a guest `fsync` reaches host storage). `unsafe` is refused: Spark always forwards guest flushes |

Notes:

- On Linux, `--cpu-shares` and `--memory-max` start Spark in a cgroup
  `vm-<id>` below the cgroup `jerboad` runs in, which must be delegated to it
  with the controllers asked for: the service `install.sh` writes has
  `Delegate=cpu memory`, and a daemon started by hand can run under
  `systemd-run --user -p Delegate=yes jerboad ...`. The daemon moves itself
  into the child cgroup `daemon` the first time a VM asks for a limit, as
  cgroup v2 requires. Without delegation the run fails and says which
  controllers are missing; it never starts the VM without its limits.
- `--attach` requests an opt-in framed `VM.Attach` stream: console bytes remain
  separate from a terminal result, so a failed VM makes the CLI exit nonzero.
  Older daemons still send raw console bytes and cannot report terminal status
  through attach. On Spark, a nonzero guest exit is signaled through
  pvpanic and currently surfaces as a generic error (CLI status 1), not the
  guest's exact exit code.
- On Linux, a published port reaches the VM through a managed
  network: without `--network`, the VM joins the
  [`default` network](#the-default-network). On macOS and native Windows each
  VM has its own userspace network, so `-p` needs no `--network` there.
- Every VM on a managed network gets a guest IP: `--ip` pins it, otherwise the daemon's IPAM allocates the next free address from the network's subnet.
- The daemon's userspace forwarder publishes TCP and UDP ports on every
  platform; see [Published ports on Linux](#published-ports-on-linux).
- On Windows the published port is served by Spark's user-mode network on the
  Windows host, on `0.0.0.0` unless a bind address is given, so it is
  reachable at `localhost`. See [Windows]({% link windows.md %}).

### `jerboa ps`

List the VMs the daemon knows, running and stopped.

### `jerboa status`

Summary view of daemon-side VM counts and restart/health state.

### `jerboa logs <id>`

Print buffered serial console output.

Flags:

- `-f, --follow`: poll and stream appended output until the VM stops
- `--raw`: print the output unfiltered. By default terminal control sequences
  (colors, cursor movement, window titles) are removed from guest output, as
  with `jerboa run --attach`, which also takes `--raw`

When the output contains a known guest failure signature (`popen failure`,
`error loading shared library`, `no space left on device`, …), an explanation
of the cause and the fix is printed after the logs. The same detection runs on
`jerboa run --attach` output. See
[Troubleshooting]({% link troubleshooting.md %}) for the full catalogue.

### `jerboa inspect <id>`

Return full VM detail as JSON.

### `jerboa stats <id>`

Show runtime stats. On Linux the memory figure is the resident memory of the
VM's Spark process on the host. With memory reclaim (on by default, see
`jerboad --memory-reclaim`) it goes down a few seconds after the program frees
memory. Without it, it stays at the most the VM has used.

Flags:

- `-w, --watch`: refresh continuously
- `-i, --interval`: refresh interval with `--watch` (default `2s`)

### `jerboa stop <id>`

Graceful stop by default. Idempotent: stopping a VM that is already stopped
(for example a program that ran to completion and exited on its own) is a no-op
that succeeds, matching `docker stop`.

A graceful stop asks the guest to power down: Spark raises a power button, on
which the kernel sends `SIGTERM` to the program, waits for it to exit, and
syncs its filesystems, including volumes, before powering off. The daemon
kills the VMM if the guest has not powered off within 40 seconds. When the
guest cannot take the request, the VMM is terminated at once, without a
guest-side sync.

Flag:

- `--force`: immediate kill

### `jerboa rm <id>`

Remove a stopped VM from the daemon registry.

### `jerboa exec <id>`

Send a signal through the daemon.

Flag:

- `--signal`, default `SIGTERM`

The signal is a name (`SIGTERM`, `SIGINT`, `SIGKILL`, `SIGHUP`, `SIGQUIT`,
`SIGUSR1`, `SIGUSR2`) or a number as the daemon's host numbers it.

---

## Image Commands

### `jerboa build <path>`

Build an image from a static ELF or a source directory.

Key flags:

| Flag | Description |
|---|---|
| `--name` | Image name (default: the binary's file name) |
| `--tag` | Image tag, default `latest` |
| `--memory` | Default memory baked into the image, default `256M` |
| `--cpus` | Default CPU count baked into the image, default `1` |
| `--pkg` | Include runtime package(s); appends to `[build] pkgs` from `unikernel.toml` |
| `--pkg-source` | `ops` (default) or `jerboa`; an explicit flag overrides `[build] pkg_source` |
| `--lang` | `go`, `node`, `python`, `rust`, `raw` |
| `--platform` | Cross-build target |
| `--port` | Declared service port; emits the guest network section in the build manifest |
| `-f, --file` | Path to the `unikernel.toml` to use (default: `<path>/unikernel.toml`) |
| `--no-preflight` | Skip the optional pre-build diagnostics of the CLI. The ELF/platform check and the final validation of the guest still run |
| `--size-report[=text\|json]` | Before assembling, print what the image will contain grouped by program, runtime package, npm module, Python distribution and top-level project path. `json` prints every group to stdout (the build summary then goes to stderr) |
| `--sbom <file>` | Also write the image's CycloneDX SBOM to `<file>`. Every build stores one with the image; `jerboa images sbom <ref>` prints it |
| `--smoke` | Boot the image once after building, scan serial output for known failure signatures, then stop and remove the test VM |
| `--allow-unsandboxed` | Honor `[build] sandbox = false` from `unikernel.toml`. Without it a project that sets it fails to build |
| `--allow-build-network` | Honor `[build] network = true` from `unikernel.toml`. Without it a project that sets it (and has `[build] run` commands) fails to build |

`unikernel.toml` is read automatically when present, or selected explicitly with
`-f/--file`. Relevant `[build]` keys:

| Key | Description |
|---|---|
| `lang` | Build driver: `go`, `node`, `python`, `rust`, `raw` |
| `entrypoint` | Override the default entrypoint |
| `run` | Shell commands to run before packaging (like a Dockerfile `RUN`) |
| `pkgs` | Packages to include (e.g. `["eyberg/postgresql:11.3.0"]`); `--pkg` flags append to this list |
| `pkg_source` | Package source: `ops` (default) or `jerboa`; an explicit `--pkg-source` flag wins |
| `disk_size` | Boot disk size each VM gets (e.g. `512M`, `1G`) for runtime scratch space. It is stored in the image manifest and applied when the VM starts; the image itself holds only its contents |
| `layout` | Ignored: it chose the layout of the C kernel's images, which Jerboa no longer builds |
| `include` | Allowlist of project paths to package for `node`, `python` and `raw` builds (e.g. `["server.js", "lib", "node_modules", "**/*.json"]`). Paths are relative to the project root; `*` matches within a path segment, `**` across segments, and a directory matches everything below it. It only narrows what `.unignore` lets through. Node builds package `node_modules` (the production dependencies the driver installs); other languages ignore it by default, and `.unignore` can exclude it explicitly. Python builds must list `packages` (pip dependencies). The build fails if the entrypoint is not included |
| `dirs` | Absolute directories to create empty in the image — volume mount points (a volume can only mount onto a directory that already exists in the image) and runtime scratch paths |
| `install_scripts` | `true` lets `npm` run dependencies' install scripts (`preinstall`, `install`, `postinstall`) on the build machine. Off by default: `npm` runs with `--ignore-scripts` |
| `sandbox` | `false` asks to run build steps directly on the build machine instead of confined (see below). Default `true`. Takes effect only with `--allow-unsandboxed` |
| `network` | `true` asks to let `[build] run` commands reach the network. Off by default; `npm`, `pip`, `cargo` and `go build` always may, to fetch dependencies. Takes effect only with `--allow-build-network` |

For `lang = "raw"`, `[program] path` names the runtime binary resolved from
package files; the program is executed from its real in-image path, so binaries
that locate their installation prefix relative to their own executable (e.g.
`postgres`, `mysqld`) and binaries with `$ORIGIN`-relative library paths resolve
correctly. When `[program]` is omitted entirely, the program and its arguments
are inherited from the ops package's own `package.manifest` (`Program`/`Args`),
so well-formed ops packages build with just `pkgs = [...]`.

Before assembling the image the build runs **preflight checks**: the program
must be a 64-bit Linux ELF for a supported architecture; if dynamically
linked, its interpreter and the full recursive `DT_NEEDED` shared-library
closure must resolve against the image contents; node/python entrypoints must
be among the packed files. Errors abort the build with a fix hint;
`--no-preflight` skips the checks. See
[Build Concepts]({% link build-concepts.md %}) for the background.

`[env]` keys are baked into the image environment (highest priority — they
override env supplied by packages or the language driver).

`[run]` keys are baked into the image manifest and inherited by `jerboa run`
unless overridden by a flag (precedence: run flag > `[run]` value > built-in
default):

| Key | Description |
|---|---|
| `memory` | Default VM memory (e.g. `512M`); applied unless `--memory` is given |
| `cpus` | Default vCPU count; applied unless `--cpus` is given |
| `ports` | `host:guest` publish maps; applied when no `-p` is given. On Linux a VM run without `--network` joins the [`default` network](#the-default-network) to publish them |

`[[stages]]` defines multi-stage builds: each stage has its own `lang`,
`entrypoint`, `args`, and `copy_from` (`stage`, `src`, `dst`) directives; the
final stage's output becomes the image binary.

Build driver behavior to know:

- Go builds add `-trimpath` and `-ldflags "-s -w"` by default to reduce guest
  binary and image size. If custom build args include `-ldflags`, those args are
  appended after the defaults and take precedence.
- Node builds reinstall production dependencies when manifests, lockfiles, runtime
  version or host platform change, or when `node_modules` is missing. If `package-lock.json` exists, the driver uses
  `npm ci --omit=dev --no-audit --no-fund --ignore-scripts`; otherwise it uses
  `npm install --omit=dev --no-audit --no-fund --ignore-scripts`. Set
  `[build] install_scripts = true` for dependencies that need their install scripts.
- Build steps (`[build] run`, `npm`, `pip`, `cargo`, `go build`) run without
  Jerboa's own credentials in their environment (`JERBOA_REGISTRY_TOKEN`,
  `JERBOA_AUTH_TOKEN` and every other `JERBOA_*` variable whose name holds
  `TOKEN` or `SECRET`, and `JERBOA_MINISIGN_SEED`), nor GitHub Actions'
  `ACTIONS_ID_TOKEN_REQUEST_*`, with which a job requests OIDC tokens, nor
  well-known tokens and keys: `GITHUB_TOKEN`, `GH_TOKEN`,
  `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_SECURITY_TOKEN`,
  `AWS_WEB_IDENTITY_TOKEN_FILE`, `GOOGLE_APPLICATION_CREDENTIALS`,
  `GOOGLE_CREDENTIALS`, `CLOUDSDK_AUTH_ACCESS_TOKEN`, `AZURE_CLIENT_SECRET`,
  `AZURE_CLIENT_CERTIFICATE_PASSWORD`, `AZURE_CLIENT_CERTIFICATE_PATH`,
  `AZURE_PASSWORD`, `AZURE_FEDERATED_TOKEN_FILE`, `AZURE_STORAGE_KEY`,
  `AZURE_STORAGE_CONNECTION_STRING`, `AZURE_STORAGE_SAS_TOKEN`,
  `VAULT_TOKEN`, `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_API_KEY`,
  `ANTHROPIC_API_KEY` and `OPENAI_API_KEY`. There is no setting that passes
  one of these through. A build that needs a token to fetch private
  dependencies gets it under the name its package manager reads, which is
  passed: for example `NODE_AUTH_TOKEN="$GITHUB_TOKEN" jerboa build .` with
  an `.npmrc` that uses `${NODE_AUTH_TOKEN}`, or `NPM_TOKEN`,
  `CARGO_REGISTRIES_<NAME>_TOKEN`, `~/.netrc` or `~/.git-credentials`.
- Build steps run in a sandbox: bubblewrap (`bwrap`) on Linux, `sandbox-exec`
  on macOS. A confined step reads the host but writes only to the project
  directory, a private temporary directory (`TMPDIR`) and caches that belong
  to Jerboa, not the tools' own: `npm`, `node-gyp`, `pip`, `go-build`,
  `go-mod`, `cargo` and `xdg` under
  `<user cache dir>/jerboa/build-sandbox/<project>/`, where `<project>` is
  derived from the project's real path (symlinks resolved) and directory
  (one created where a removed project was gets fresh caches; caches not
  used for 30 days are removed by the next build), and where the
  tools are pointed with `npm_config_cache`, `npm_config_devdir`,
  `PIP_CACHE_DIR`, `GOCACHE`, `GOMODCACHE`, `CARGO_HOME` and
  `XDG_CACHE_HOME`. Each project has caches of its own, so one project's
  build scripts cannot alter the modules or crates another project's build
  compiles. Your `~/.npm`, `~/.cargo` and Go caches are therefore neither
  written nor reused (the first confined build of each project downloads
  again), and your cargo configuration and registry credentials are copied
  in. A project's caches stay until you delete them. It cannot
  connect to the daemon's or the VMs' control sockets, and it cannot read `~/.jerboa`, `~/.aws`,
  `~/.azure`, `~/.config/gcloud`, `~/.kube`, `~/.docker`, `~/.gnupg`,
  `~/.config/gh`, `~/.config/hub`, `~/.vault-token`, `~/.terraform.d` or
  `~/.pypirc`. `~/.ssh`, `~/.netrc`, `~/.npmrc`, `~/.cargo/credentials*`
  and `~/.git-credentials` stay readable, for private dependencies; a git
  credential helper that reads `~/.config/gh` (`gh auth git-credential`)
  does not work in a build step, so fetch those over SSH or with
  `~/.git-credentials`.
  `[build] run` commands have no network unless `[build] network = true`;
  the language tools keep it to fetch dependencies. A step that writes
  elsewhere (for example straight to `/tmp`) fails: write under `TMPDIR` or
  the project, or set `[build] sandbox = false`. Confined steps cannot
  change the project's `unikernel.toml` or `.unignore`; a build whose steps
  changed or created one anyway (on Linux, a file that did not exist yet
  cannot be made read-only) fails, and a file they created is removed.
  Nor can they connect to the host services known
  to act for whoever asks: the D-Bus session and system buses, the systemd
  user manager, Docker, Podman, containerd, BuildKit, libvirt, LXD/Incus
  and snapd, X11, tmux and screen, and the GnuPG agent, at their usual
  socket paths (`DBUS_*_BUS_ADDRESS`, `DOCKER_HOST` and `CONTAINER_HOST`
  are removed from their environment). On macOS they cannot send Apple
  events. The SSH agent stays reachable, for dependencies fetched over SSH;
  other local sockets do too. Each confined step runs in a process group of
  its own (Linux and macOS), and whatever it leaves running in that group is
  killed when the step ends.
- Project files go into the image only as they were when the build listed
  them. A file that a build step replaces afterwards (for example with a
  link to a file outside the project), a source link that no longer leads to
  a file inside the project, and a build output (`go build`, `cargo build`)
  that is a link fail the build with
  `did a build step replace it?`. Rerun the build; if it fails again, check
  what the project's build steps do to that file.
- `unikernel.toml` comes with the project, as do the commands the sandbox
  confines, so it cannot switch the confinement off on its own:
  `[build] sandbox = false` needs `--allow-unsandboxed` and
  `[build] network = true` needs `--allow-build-network` on the command
  line, or the build fails before running anything and names the flag.
  Every build prints how its steps run. Without `bwrap` (install
  the `bubblewrap` package) or `sandbox-exec`, and on Windows, steps run
  directly with a private `TMPDIR`, and the build warns.
- The build context leaves out common credential files by default: `.env`,
  `.env.*`, `.npmrc`, `.pypirc`, `.netrc`, `.aws/`, `.ssh/`, `id_rsa`,
  `id_dsa`, `id_ecdsa`, `id_ed25519`, `*.pem` and `*.key`. Re-include one the
  image needs with a negated pattern in `.unignore`, e.g. `!certs/server.pem`.
- The daemon accepts a build context of at most 4 GiB and 1,000,000 entries
  (files, directories and links). Every entry counts 512 bytes toward the
  size, whatever it holds. The same limits apply to the package files
  `jerboa volume seed` sends.
- Python builds cache dependency installs. `pip install` runs only when
  `requirements.txt` or the Python version changes, tracked by
  `packages/.jerboa-deps-stamp`. Delete `packages/` or that stamp file to force
  a dependency reinstall. Changed dependencies are installed into a clean staging
  directory, then replace the old set only after installation succeeds. Removed
  requirements therefore disappear from the rebuilt image.

The daemon makes the image's disk with `burrow mkfs`, a Burrow file system
that the Rust kernel boots (manifest `schemaVersion` 2, `"kernel": "jerboa"`),
and the build warns of the system calls the program makes that the kernel
does not have. An image built for the C kernel by a release before 0.1.0
(manifest schema 1) is refused with a message to rebuild it.

### `jerboa init [path]`

Write a commented `unikernel.toml` scaffold into `path` (default `.`). The
language is auto-detected from marker files (`go.mod`, `Cargo.toml`,
`package.json`, `pyproject.toml`/`requirements.txt`); ambiguous or empty
directories get the generic template. The generated file documents every field
inline, including the raw-mode program-path pitfalls.

Flags:

| Flag | Description |
|---|---|
| `--lang` | Force the template: `go`, `node`, `python`, `rust`, `raw` |
| `--force` | Overwrite an existing `unikernel.toml` |

`init` is a purely local command — it never contacts the daemon.

### `jerboa images`

List images stored by the daemon.

### `jerboa rmi <ref>`

Remove an image from the daemon store. Refused with an error if any VM (running
or stopped) still references the image; remove those VMs first. This mirrors
`docker rmi` and prevents leaving a VM pointing at a disk that no longer exists.
Removing by digest removes all tags pointing to that image. Ambiguous digest
prefixes are rejected.

### `jerboa sign <image>`

Resolve the image through the daemon and sign its disk digest with the default Ed25519 key.

### `jerboa verify <image>`

Resolve the image through the daemon, hash its actual disk contents, and verify the
signature against that digest. `run --verify enforce` pins the verified digest:
the VM runs the named tag, with that tag's own defaults, and the daemon refuses
it if the tag no longer names the verified disk; the daemon verifies the
bytes while writing its private boot copy and starts the VM only if the digest
matches. A digest reference (`run sha256:…`) takes its defaults from the first
image stored with that disk; a later tag of the same disk (another repository's
recipe for it, say) does not change them. Signatures made before the `jerboa-ed25519-v1`
format are refused; run `jerboa sign <image>` again to replace them.

---

## Registry Commands

Images move between machines through an image registry, by default
`registry.jerboa.dev`. A push uploads the image's **recipe** and only the files
the registry does not already have; a pull fetches the chunks of the disk the
daemon lacks and assembles the disk locally, then verifies it byte-for-byte.
A recipe of the C kernel, which Jerboa no longer runs, is refused. See the [registry protocol]({% link registry-protocol.md %}).

| Command | Description |
|---|---|
| `login [registry]` | Log in with GitHub (device flow: approve the code shown in a browser). `--token-stdin` stores the personal access token read from the first line of standard input instead (`printf '%s\n' "$TOKEN" \| jerboa login --token-stdin`); a CI job can set `JERBOA_REGISTRY_TOKEN` and skip the login. `--token <pat>` still works but is deprecated and prints a warning: a token on the command line is visible in the process list and stays in the shell history |
| `logout [registry]` | Forget the stored credential |
| `tag <image> <target>` | Give a stored image another name, e.g. the reference to push it as |
| `push <[registry/]namespace/repository[:tag]>` | Push a tagged image; you may push to your GitHub user and to organizations you belong to. `push --index <target> <image>…` tags an image index of images already pushed, one per platform. A trusted publisher's push (GitHub Actions, with the job's OIDC token) is signed with Sigstore (provenance and SBOM attestations); `--sign=false` skips it |
| `pull <[registry/]namespace/repository[:tag\|@digest]>` | Pull an image into the daemon's store; for a tag published for several platforms, this host's, or `--platform linux/amd64\|linux/arm64`. Signed images are pulled only if their signatures verify, which is checked before anything is downloaded, against `--identity <owner/repo[/workflow[@ref]]>`, the rule of `~/.jerboa/policy.json` for the namespace (always one for `jerboa/`), the signer remembered for the repository, or the workflow the registry recorded; the first verified pull remembers the signer, and later pulls refuse another one or an unsigned image. `--verify` also refuses unsigned images |
| `registry pat create\|ls\|rm` | Manage personal access tokens for CI (`--registry`, on every `registry` subcommand, selects the host, default `registry.jerboa.dev`; `create` takes `--expires-in <days>`, `--namespace` and `--delete`) |
| `registry verify <ref>` | Check an image's signatures as a pull does, without pulling or remembering anything, and show its attestations (`--identity`, `--platform` for a tag of several platforms) |
| `registry signers` | List the signers pulls remember per repository (`~/.jerboa/signers.json`); `registry signers forget <repo>` forgets one, for a publisher that changed on purpose |
| `registry repo edit\|rm` | Set a repository's description, README or categories (`edit --description`, `--readme`, `--categories`); delete a tag (`rm ns/repo:tag`) or a repository with all its tags (`rm ns/repo`, which asks unless `--yes`) |

```sh
jerboa build . --name web
jerboa tag web:latest aitorcons/web:v1
jerboa login
jerboa push aitorcons/web:v1
jerboa pull aitorcons/web:v1   # on another machine
jerboa run aitorcons/web:v1
```

Credentials live in `~/.jerboa/credentials.json` (mode 0600) and stay with the
CLI: the daemon only receives a 15-minute push token per push.

## Package Commands

`jerboa pkg` manages runtime packages used during builds.

Subcommands:

| Command | Purpose |
|---|---|
| `pkg list` | List locally cached packages; with no `--source` it lists **both** the ops and jerboa sources (so `pkg create` packages are visible), `--source ops\|jerboa` filters to one |
| `pkg search <query>` | Search remote index |
| `pkg get <ref>` | Download package |
| `pkg remove <ref>` | Remove cached package |
| `pkg create <name>[:version] <binary>` | Create a local package |
| `pkg from-docker <name>[:version] <image>` | Extract a binary and libraries from a Docker image |
| `pkg push <name>:<version> <index-url>` | Push a local package to a remote index |
| `pkg load <package>` | Download a package, build an image from it, and run it in one step (`-d/--detach` runs in the background; `--raw` keeps terminal control sequences in the console output) |

Supported package sources (`--source`, default `ops`):

- `ops` — the [nanovms/ops](https://ops.city) ecosystem at `repo.ops.city`;
  refs are `<namespace>/<name>:<version>` (e.g. `eyberg/postgresql:11.3.0`)
- `jerboa` — the first-party index; also where `pkg create` and
  `pkg from-docker` store their local packages

`pkg list` and `pkg search` print JSON with `--output-json`. Every `pkg`
subcommand takes `--platform linux/arm64|linux/amd64` to select a variant.

`pkg from-docker` flags:

- `--file <path>` — the binary inside the image to package. **Optional**: when
  omitted, the program is derived from the image's `Entrypoint`/`Cmd` and
  resolved on the container's `PATH`. The shared-library closure is read from the
  image's exported filesystem (no `ldd`/`cat` inside the image), so it works on
  `scratch` and distroless images too, and every file is stored at its real
  absolute in-image path. Images whose entrypoint is a shell script
  (`docker-entrypoint.sh` and friends) cannot be derived — there is no shell in a
  unikernel — so pass `--file` with the real binary the script eventually launches.
- `--libs <path>` — additional library paths inside the container (repeatable).
- `--platform` — the Docker platform to export (default: this host's, `linux/arm64` or `linux/amd64`).
- `--description`, `--runtime` — metadata.

```sh
# redis is a shell-launcher image, so name the real binary with --file.
jerboa pkg from-docker redis:7.2 redis:7.2 --file /usr/local/bin/redis-server
# unikernel.toml: lang="raw", pkgs=["redis:7.2"], pkg_source="jerboa",
#                 [program] path="/usr/local/bin/redis-server"
jerboa build . --name redis
```

`pkg create` flags:

- `--platform linux/arm64|linux/amd64` — inferred from ELF when omitted; an explicit mismatch fails.
- `--program-path <guest-path>` — destination of the program inside the guest.
- `--map source=destination` — additional file at an explicit guest path (repeatable).
- `--libs` — additional files at their basenames (repeatable).
- `--description`, `--runtime` — metadata.
- `--missing-files` — report static dependency analysis; missing dependencies fail creation.
- `--sysroot <dir>` — resolve the loader and libraries within this rootfs, preserving guest paths.

`pkg create` resolves the libraries of the program and of every ELF passed
with `--map` or `--libs`. The archive is reproducible (sorted entries, root
ownership, modes 0755/0644, timestamps from `SOURCE_DATE_EPOCH`), and the
package records a `content_digest` of its files that images keep in their
package references. Build-time Python files (`test`, `idlelib`, `tkinter`,
`ensurepip`, `config-*` and similar, and optimized `.pyc`) are left out. See
[Package recipes]({% link package-recipes.md %}).

`pkg from-docker` and selection operations also accept `--platform`. Docker
imports record the requested reference, immutable image ID and available repository
digest. Local variants coexist and take precedence over the remote index.
`jerboa images inspect <ref>` displays image platform and integrated package
versions, hashes and provenance. See [ARM64 package workflow]({% link packages-arm64.md %})
for local sysroots, compatibility rules and reproducible Spark acceptance.

Every build is also recorded as a **recipe**: the image's disk cut into chunks
of 1 MiB, each named by its SHA-256, and the expected disk digest. The chunks
are kept once each in the daemon's blob store (`~/.jerboa/blobs`). A recipe
rebuilds the same disk byte-for-byte on any host, which is how registry pushes
and pulls transfer images. `jerboa images inspect`
shows the recipe digest and `jerboa images recipe <ref>` prints the recipe.
`jerboa images sbom <ref>` prints the image's software bill of materials, a
CycloneDX 1.6 document the build stores with the disk (see
[What a build produces]({% link build-concepts.md %}#software-bill-of-materials)).
Pulled images have none yet.

`pkg load` uses the root command's endpoint and authentication configuration,
including `--host` and `JERBOA_HOST`. Use `--source jerboa` for local packages.
`pkg push` without `--platform` prefers the default platform, then a legacy
package, then the sole downloaded variant; use the flag for explicit selection.

---

## Network And DNS Commands

### `jerboa network create <name>`

Flags:

- `--subnet`: an IPv4 subnet from /16 to /29 inside 10.0.0.0/8, 172.16.0.0/12,
  192.168.0.0/16 or 100.64.0.0/10. On Linux it must not overlap an address or
  route the host already has, nor hold the guest DNS address 10.53.0.53. The
  gateway is the subnet's first address. Without `--subnet`, a free /24 in
  10.100.0.0/16 is chosen.

Every network is the daemon's own userspace switch, on every platform, so
there is no driver to choose. The name `none` is reserved: `jerboa run
--network none` means no network.

### `jerboa network ls`

Prints `NAME`, `SUBNET` and `GATEWAY`; `--output json` prints `name`,
`subnet`, `gateway` and `created_at` for each network.

### `jerboa network inspect <name>`
### `jerboa network rm <name>`

### The default network

On Linux, a VM reaches its published ports through a
managed network. `jerboa run -p 8080:80 app` without `--network`, and a run of
an image with `[run] ports`, put the VM on a network called `default`, as
Docker's default bridge network does. The daemon creates it the first time a VM needs
it, with a free /24 in 10.100.0.0/16 chosen like `network create` without
`--subnet`, and reuses it afterwards. The daemon makes this choice, so it
holds for every client of the daemon, not only the CLI.

- It is an ordinary network: `network ls`, `inspect` and `rm` work on it, and
  a removed one is created again by the next run that needs it. Create it
  yourself first (`jerboa network create default --subnet ...`) to choose its
  subnet.
- VMs that publish no ports and name no network get no network at all, as
  before: no outbound access and no neighbors.
- The VMs on it can reach each other, as on any network. Give a VM its own
  network (`--network`) to keep it apart from the others.
- It is subject to the same outbound policy as every network: guests reach
  public addresses only, unless `jerboad --spark-security` says otherwise.
- A compose stack does not use it: the implicit `default` network of a
  compose file is created per stack, under a name scoped to the stack.
- On macOS and native Windows every VM has its own userspace network, so the
  daemon creates no `default` network there unless a run names it
  (`--network default`).
- `--network default` joins it explicitly, and creates it when it does not
  exist yet, with or without published ports.
- A run that creates it and then fails (a taken VM name, a VM that does not
  start) removes it again, unless a VM uses it.
- `--network none` runs a VM with no network at all, even when its image has
  `[run] ports`: those are not published, and `jerboa run` prints a notice
  saying so. `-p` and `--ip` are refused with `--network none`. `none` cannot
  be the name of a network (`network create none` is refused). macOS and
  Windows refuse `--network none`, because every VM there has its own
  userspace network.
- An entry of `[run] ports` that does not parse is skipped, and the daemon
  logs a warning naming the image and the entry; the other entries publish.

### `jerboa dns resolve <name>`
### `jerboa dns resolve-all <name>`
### `jerboa dns list`

Each DNS command accepts `--network` where relevant.

### Published ports on Linux

The daemon publishes a port (`-p`) with a userspace forwarder: it listens on
the host address and port, and carries each connection or datagram to the
guest over the network's switch. It needs no privileges, no firewall rules
and no kernel NAT, and works the same for TCP and UDP. The guest sees the
host's gateway as the source of forwarded traffic, not the client's address.

UDP is forwarded per client address: each client gets its own flow to the
guest, so the guest's replies go back to that client. A flow ends 30 seconds
after the guest last replied.

Because the forwarder is an ordinary process listening on the host, the
host's firewall applies to published ports as to any other listening socket:
a `ufw deny 8080` blocks a port published with `-p 8080:80`. A guest reaches
another guest by its address or name on a shared network, not through a port
published on the host.

---

## Volume Commands

### `jerboa volume create <name>`

Flags:

| Flag | Description |
|---|---|
| `--size` | Volume size, default `1G` |
| `--seed-pkg` | Package to seed the volume from right after creation (repeatable) |
| `--pkg-source` | Source for `--seed-pkg`: `ops` (default) or `jerboa` |
| `--src` | In-package subtree whose contents become the volume root (default `/`) |

Create and seed in one step:

```sh
jerboa volume create pgdata --size 1G \
  --seed-pkg eyberg/postgresql:11.3.0 --src /db
```

### `jerboa volume seed <name>`

Populate an existing volume with an initialized filesystem taken from one or
more packages, so the data is present the first time the volume is mounted.
Created volumes are empty; mounting an empty volume over a data directory
shadows whatever the image baked there. Seeding writes the package files into
the volume's filesystem (with `burrow mkfs` on the daemon) so the data persists
across VM lifecycles.

The canonical use is making a database persistent: a package such as
`eyberg/postgresql` ships a pre-initialized data directory (`initdb` cannot run
inside a unikernel — it fork/execs helper processes, which the kernel does
not support), which is seeded onto a volume and then mounted.

```sh
jerboa volume create pgdata --size 1G
jerboa volume seed pgdata --pkg eyberg/postgresql:11.3.0 --src /db
jerboa run postgresql -v pgdata:/db --network pgnet -p 5432:5432
```

Flags:

| Flag | Description |
|---|---|
| `--pkg` | Package providing the seed files (repeatable) |
| `--pkg-source` | `ops` (default) or `jerboa` |
| `--src` | In-package subtree whose contents become the volume root (default `/`); e.g. `/db` |

Notes:

- `--src /db` rebases the package's `/db` contents to the volume root, so
  mounting the volume at `/db` (`-v <name>:/db`) restores them in place.
- Re-running `volume seed` reformats and re-populates the volume, discarding any
  data written since the last seed — use it to reset a volume to a clean state.

### `jerboa volume migrate <name>`

Copy a legacy volume, one that an older CLI kept on the client side, into the
daemon's store. Stop every VM that uses the source first. The source is kept,
and an existing destination is never overwritten.

### `jerboa volume ls`
### `jerboa volume inspect <name>`
### `jerboa volume rm <name>`

Volume removal and seeding are rejected while any VM references the volume,
including stopped VMs. Remove those VMs first.

---

## Compose Commands

### `jerboa compose up <file>`
### `jerboa compose down <file>`
### `jerboa compose ps <file>`
### `jerboa compose logs <file> <service>`
### `jerboa compose ls`

Current behavior to know:

- the daemon runs the stack and keeps its state; the CLI sends it the compose
  file and prints the steps it took. `compose ls` lists every stack the daemon
  keeps (`--output json` for the full description)

- top-level volumes are auto-created on `compose up`
- declared networks are auto-created on `compose up`
- `compose down` stops **and removes** the stack's service VMs (no stopped
  remnants left behind), and removes the networks it created
- `compose down --volumes` additionally removes volumes created by that stack
- `compose down --force` sends SIGKILL at once instead of stopping the
  services gracefully, as `jerboa stop --force` does
- each compose file is its own stack, identified by its canonical path; the
  daemon keeps its state in `~/.jerboa/compose-projects` of the user running
  `jerboad`. State an earlier CLI kept on the client is handed to the daemon by
  the first compose command for that file if it passes the checks in
  [compose.md](compose.md)
- partial deployments retain state for cleanup; repeated `compose down` is
  safe, and `down` of a stack that is not up does nothing
- one `up` or `down` per stack runs at a time; another is refused as in progress
- `compose logs` is snapshot-only; there is no follow mode today
- `compose logs` removes terminal control sequences from guest output, as
  `jerboa logs` does; `--raw` prints it unfiltered
- a service `health_check` uses the same grammar as `run --health-check`:
  `tcp:PORT` or `http:PORT:/path` (e.g. `"tcp:8080"`, `"http:8080:/healthz"`)

---

## Maintenance Commands

### `jerboa doctor`

Checks that this machine, the daemon and everything the daemon stores are in order, and says what to do about each problem. It changes nothing and exits non-zero when it finds a problem (warnings and information do not fail it), so it can run in scripts.

```text
[ ok ] cli             jerboa v0.1.0 on linux/amd64
[ ok ] virtualization  /dev/kvm is present
[ ok ] daemon          running v0.1.0
[warn] disk space      only 3.1GB free of 250.0GB in /var/lib/jerboa
                       -> jerboa system df shows what takes the space; jerboa system prune frees it
[FAIL] images          image web:latest is corrupt: its disk no longer matches its digest
                       -> jerboa rmi web:latest, then build or pull it again
```

What it looks at: the CLI's config and credentials files, hardware virtualization (`/dev/kvm` on Linux, Apple Silicon on macOS, the Windows Hypervisor Platform on Windows, with how to turn it on when it is off), whether the daemon answers and runs the same version as the CLI, free disk space, the consistency of images, VMs, volumes, networks and snapshots (names that point at nothing, VMs whose image or volume is gone, records that cannot be read, leftovers of interrupted operations). An image built for the C kernel by a release before 0.1.0 is reported as an error with the `jerboa rmi` that removes it: such images are no longer listed or run, but their disks stay until removed.

| Flag | Meaning |
|---|---|
| `--deep` | Also re-reads every image disk and compares it with its digest. Finds silent corruption; reads every image, so it takes as long as that takes. |
| `--output json` | `{"ok": bool, "findings": [{check, severity, message, hint}]}`. Severities are `ok`, `info`, `warning` and `error`. |

When the daemon is not reachable, `doctor` still runs the local checks and reports the daemon as the problem, with the command that starts it on this platform.

### `jerboa system df`

Shows the disk space the daemon's data takes, by kind, and how much of it nothing uses.

```text
TYPE          TOTAL  ACTIVE  SIZE     RECLAIMABLE
Images        12     3       4.1GB    2.6GB (63%)
VMs           4      2       310.0MB  0B
Volumes       3      2       1.2GB    80.0MB (6%)
Build cache   418    260     900.0MB  310.0MB (34%)
```

Snapshots are listed as a row of their own when the daemon keeps any. Sizes are what the files occupy on disk: a 10 GB volume holding 80 MB counts as 80 MB. Images are counted per stored disk, so two tags of the same build are one. An image counts as active while any VM, running or stopped, was created from it.

### `jerboa system prune`

Removes what nothing refers to any more: images left without a name by a rebuild, names whose disk is gone, boot disks of VMs that no longer exist, build cache no image needs, and what interrupted operations left behind (after an hour, so a pull or import still running is never touched).

Nothing you can still name is removed unless you ask for it:

| Flag | Also removes |
|---|---|
| `--vms` | every stopped VM |
| `-a`, `--all` | every image that no VM uses |
| `--volumes` | every volume that no VM mounts. **Their data is lost.** |
| `--dry-run` | nothing: prints what would be removed |
| `-y`, `--yes` | skips the confirmation |

The command prints the exact list and asks before removing anything. `--dry-run` runs the same selection as the real command, so its list is what would go. With `--vms`, images and volumes that only stopped VMs were using become removable in the same run.

---

## Version Command

### `jerboa version`

Read-only readout of the installed CLI and the running daemon, alongside the latest published version of every component (CLI, daemon, desktop, and the Spark, kernel and burrow the release ships) taken from the signed release manifest. It never installs anything: on Windows Jerboa is updated through the Jerboa Desktop app; on Linux you reinstall the CLI/daemon yourself. (`jerboa --version` still prints just the CLI version.)

When no daemon answers (it is never started for this, and is given 2 seconds), its lines are left out. The latest versions are fetched with a 5-second limit, so an offline machine prints `Latest release: (unavailable — …)` instead of waiting.

Add `--channel beta` to query the beta channel instead of stable.

---

## Config Commands

### `jerboa config get <key>`
### `jerboa config set <key> <value>`
### `jerboa config unset <key>`
### `jerboa config list`

Read and change `~/.jerboa/config.toml`. `set` checks the value before it
writes anything, `unset` removes a key so its default applies again, `get`
prints one value (an empty line when it is not set) and `list` prints every
key. Keys of the `[daemon]` table may be given without `daemon.`
(`jerboa config set metrics_addr 127.0.0.1:9090`).

| Key | Value |
|---|---|
| `daemon.endpoint` | The daemon the CLI dials: `unix:///path/to.sock`, a bare socket path, or `tcp://host:port`. `JERBOA_HOST` and `--host` override it |
| `daemon.token` | The token the CLI authenticates with, and gives a daemon it starts. `JERBOA_AUTH_TOKEN` overrides it. Secret |
| `daemon.jerboad_path` | macOS and Windows: absolute path of the `jerboad` that `jerboa daemon start` runs (default: the one beside `jerboa`) |
| `daemon.metrics_addr` | `host:port` for Prometheus metrics, e.g. `127.0.0.1:9090`. An empty host (`:9090`) listens on every interface, where other hosts can try the token |
| `daemon.ui_addr` | `host:port` for the dashboard, e.g. `127.0.0.1:8080` |
| `daemon.trace_addr` | OTLP gRPC `host:port` to export traces to, e.g. `localhost:4317` |
| `daemon.log_format` | `text` or `json` |
| `daemon.observability_token` | The token that scraping metrics and opening the dashboard require. Generated when `metrics_addr` or `ui_addr` is set, here or with `jerboa daemon start`, and cannot be unset while either is. Secret |

The two tokens are read from the first line of standard input, never from the
command line, where other users and the shell history would see them. They are
shown masked (`********` and, for a long token, its last four characters), and
the file is written owner-only (`0600`):

```sh
openssl rand -hex 32 | jerboa config set daemon.token -
```

The `[daemon]` settings other than `endpoint` reach a daemon that jerboa
starts (macOS and Windows) the next time it starts it:
`jerboa daemon restart`. The `--metrics-addr`, `--ui-addr`, `--trace-addr` and
`--log-format` flags of `jerboa daemon start` write the same keys. A Linux
daemon run by systemd takes its own flags instead. Keys earlier versions
wrote and this one no longer reads (`[daemon] backend`, `[daemon] distro`) are
ignored.

---

## Daemon Commands

`jerboa daemon` manages the native daemon on macOS and on Windows, with
`start`, `stop`, `restart`, `status` and `logs`. On macOS the Desktop app
installs and removes it (see
[Using Jerboa on macOS]({% link macos-guide.md %}#the-daemon)); on Windows it
is a process of your user, detached from the terminal, and the first
daemon-backed command starts it when nothing answers (see
[Windows]({% link windows.md %}#use)). On Linux the
daemon is a systemd service, managed with `systemctl` and read with
`journalctl -u jerboad`: `daemon status` still reports whether it answers,
and the other subcommands say they are not available there.

### `jerboa daemon start`
### `jerboa daemon restart`
### `jerboa daemon stop`
### `jerboa daemon status`
### `jerboa daemon logs`

`jerboa daemon start` and `jerboa daemon restart` flags:

| Flag | Description |
|---|---|
| `--metrics-addr <addr>` | Serve Prometheus metrics on this address (e.g. `127.0.0.1:9090`) |
| `--ui-addr <addr>` | Serve the dashboard on this address (e.g. `127.0.0.1:8080`) |
| `--trace-addr <addr>` | Export OTLP traces to this address |
| `--log-format text\|json` | Daemon log format |

The four observability settings are persisted: a later `start` or `restart`
without them keeps the last values. See
[Observability]({% link observability.md %}).

`jerboa daemon status` prints whether the daemon answers, its endpoint and
version.

`jerboa daemon logs` flag:

- `-f, --follow`

`jerboa daemon dial-stdio` (hidden) relays its standard input and output to
the daemon's socket, for clients that cannot open a Unix socket on Windows,
such as Jerboa Desktop. It never starts the daemon.

The daemon runs as your user. The client persists rendezvous state (the daemon's endpoint and the token it gave it) in `~/.jerboa/daemon.json`.

---

## Native `jerboad` Flags

`jerboad` is the daemon binary. It runs every VM on Spark. On Linux it runs
unprivileged: it needs read and write access to `/dev/kvm` (membership of the
`kvm` group) and nothing else, and refuses to start when the host cannot run
Spark, saying why.

| Flag | Description |
|---|---|
| `-H, --host` | Listen endpoint |
| `--auth-token-file` | File (mode `0600`) holding the client auth token; alternatively set `JERBOA_AUTH_TOKEN`. Clients prove they hold it with an HMAC challenge, so the token is never sent, and the daemon proves it holds it before a client sends any request. On a TCP endpoint it must be at least 32 characters (`openssl rand -hex 32`) |
| `--auth-token` | Deprecated: a token on the command line is visible to other local users in `ps`. Use `--auth-token-file` or `JERBOA_AUTH_TOKEN` |
| `--insecure` | Allow serving a TCP endpoint, or metrics and the dashboard off loopback, without a token (unsafe). A TCP endpoint with no token is rejected at startup otherwise; a Unix socket needs no token (it is restricted to the owning user with `0600` permissions) |
| `--spark-bin` | Spark executable (default: `spark` on PATH, else beside `jerboad`) |
| `--jerboa-kernel` | The Rust kernel (an ELF for the host's architecture) that boots every image (default: `jkernel` beside `jerboad`). Required: the daemon does not start without it (`no kernel to boot: put jkernel beside jerboad or pass --jerboa-kernel PATH`) |
| `--burrow` | The `burrow` tool that builds images and formats volumes (default: `burrow` beside `jerboad`, else on PATH). Without it `build` and `volume seed` are refused with that reason |
| `--spark-security` | A JSON policy with the outbound and DNS permissions of guests, replacing the default (public addresses only). See [Using Jerboa on macOS]({% link macos-guide.md %}#restricting-or-widening-outbound-access) |
| `--snapshot-dir` | The private snapshot store |
| `--snapshot-max-count` | Maximum number of stored snapshots (default `16`; `0` disables the limit) |
| `--snapshot-max-bytes` | Maximum total bytes of stored snapshots (default 32 GiB; `0` disables the limit) |
| `--native-peering` | macOS networks: `auto` (default) links VMs of a network directly when the VMM supports it; `off` sends every frame through the daemon's switch |
| `--store` | Image store root directory (default `~/.jerboa/images`) |
| `--vm-disk-dir` | Directory for per-VM private boot disks (default `~/.jerboa/vm-disks`). Keep it on the image store's filesystem: on btrfs, XFS (reflink) and APFS each start clones the image instantly; elsewhere a sparse copy writes only the image's data blocks. Leftover disks from VMs that are no longer running are removed at startup |
| `--vm-store` | VM state store backend: `file` (default) or `sqlite` |
| `--vm-log-max-bytes` | Max in-memory serial log bytes retained per VM (`0` = 4 MiB default) |
| `--memory-reclaim` | Give the host back the memory guests free (default `true`). Each VM gets a virtio-balloon device with free page reporting: the guest kernel reports the 2 MiB pages it frees about 2 seconds later, and Spark releases their host memory. The balloon never takes memory a guest is using. `--memory-reclaim=false` attaches no balloon, so a VM keeps its peak memory |
| `--log-format` | Log format: `text` (default) or `json` |
| `--metrics-addr` | HTTP address for Prometheus metrics (e.g. `127.0.0.1:9090`); empty disables metrics. Off loopback it needs an observability token |
| `--ui-addr` | HTTP address for the web dashboard (e.g. `127.0.0.1:8080`); empty disables it. It needs an observability token, on loopback too |
| `--observability-token` | Deprecated, like `--auth-token`: use `--observability-token-file` or `JERBOA_OBSERVABILITY_TOKEN` |
| `--socket` | Deprecated: use `--host` |
| `--observability-token-file` | File (mode `0600`) with the read-only token for metrics and the dashboard (env: `JERBOA_OBSERVABILITY_TOKEN`). When metrics or the dashboard listen off loopback it must be at least 32 characters (`openssl rand -hex 32`), unless `--insecure` is passed |
| `--trace-addr` | OTLP gRPC address for trace export (e.g. `localhost:4317`); empty disables tracing |

The flags of the C kernel and the hypervisors before 0.1.0 are gone:
`--tools-dir` and `--spark-kernel` fail with `jerboad: unknown flag
--tools-dir: it served the C kernel, which Jerboa no longer runs`, and
`--hypervisor`, `--qemu`, `--fc-bin`, `--fc-kernel`, `--fc-metrics-dir` and
`--port-publish` are unknown flags.

Environment the daemon reads:

| Variable | Effect |
|---|---|
| `JERBOA_AUTH_TOKEN` | The client auth token, instead of `--auth-token-file` |
| `JERBOA_OBSERVABILITY_TOKEN` | The token of the flag of the same name |
| `JERBOA_DNS_UPSTREAM` | Resolver that guest questions for names the daemon does not own are forwarded to (default `1.1.1.1:53`). Set it empty to forward nothing |
| `JERBOA_SPARK_SECURITY` | macOS and Windows: the policy file of `--spark-security`, for a daemon started with `jerboa daemon start` |
| `JERBOA_PULL_MAX_BLOBS` | Most files one pulled image may list (default `100000`) |
| `JERBOA_PULL_MAX_BYTES` | Most bytes those files may add up to (default `64G`; a number of bytes, or with a `k`, `m` or `g` suffix) |
| `JERBOA_PULL_MAX_DISK_SIZE` | Largest disk a pulled image may have, and largest VM disk it may ask for (default `64G`) |

None of these reach the programs the daemon starts. Spark and `burrow` get only
`PATH`, `HOME`, `USER`, `LOGNAME`, `TMPDIR`, `TMP`, `TEMP`, `LANG`,
`LANGUAGE`, `LC_*` and `TZ` from the daemon's environment (on Windows also
the variables a Windows process needs to start). On Linux they are
started without any ambient capabilities the daemon was given.

Connections are limited before they authenticate: at most 64 handshakes
pending in total and 8 per peer, 5 seconds to complete one, and a 500 ms delay
after a failed one. A ninth connection from one peer closes that peer's oldest
pending one and takes its place, so idle connections cannot lock out a client
that authenticates promptly. When all 64 are taken, a client is answered
`daemon busy: too many connections waiting to authenticate; retry shortly`;
`jerboa` and `jerboa-agent` retry that four times within about two
seconds before reporting it.

Observability and store flags (`--metrics-addr`, `--ui-addr`, `--trace-addr`,
`--log-format`, `--vm-log-max-bytes`, `--vm-store`) are covered in more detail in
[Observability]({% link observability.md %}).

---

## Current Command Surface

Root commands currently exposed by the built CLI:

- `build`
- `completion` (shell completion scripts)
- `compose`
- `config`
- `daemon` (manages the daemon on Windows and macOS)
- `dns`
- `doctor`
- `exec`
- `images`
- `init`
- `inspect`
- `login`
- `logout`
- `logs`
- `network`
- `pkg`
- `ps`
- `pull`
- `push`
- `registry`
- `rm`
- `rmi`
- `run`
- `sign`
- `snapshot`
- `stats`
- `status`
- `stop`
- `system`
- `tag`
- `verify`
- `version`
- `volume`
