---
layout: default
title: macOS Spark distribution
description: "The macOS distribution of jerboa: one relocatable ARM64 bundle with the CLI, the daemon, Spark, the Rust kernel and burrow for Apple Silicon."
parent: macOS Apple Silicon
nav_order: 11
---

# macOS Spark distribution

The distribution is one relocatable ARM64 bundle containing `jerboa`,
`jerboad`, Spark (Jerboa's virtual machine monitor, which runs on
Hypervisor.framework on macOS), the Rust kernel and `burrow`. It targets Apple
Silicon and macOS 26 or newer. Jerboa builds only `jerboa` and `jerboad`: Spark
is the release `spark.lock` pins (0.2.1) and the kernel and `burrow` the
release `rust-kernel.lock` pins (0.2.0), each checked against the SHA-256 its
lock records.

## CI and the public R2 release channel

The `release.yml` workflow builds a complete product candidate on explicit
request. `build-macos` runs on the GitHub-hosted `macos-26` Apple Silicon
runner and is required before candidate assembly. It installs Go 1.27.5.
The Desktop commit is an explicit immutable input recorded in the signed
inventory. Spark is the release `spark.lock` pins: `scripts/spark.sh` fetches
its `spark-aarch64-apple-darwin.tar.gz`, checks the pinned SHA-256 and requires
its build provenance from Spark's release workflow at the tag. That archive
holds one self-contained executable, ad-hoc signed with the Hypervisor
entitlement, and its `LICENSE`: the same bytes every platform's release ships.

The job fetches Spark, the Rust kernel and `burrow` (`scripts/rust-kernel.sh`,
with the same digest and provenance checks), builds Jerboa, runs the Go tests
and installer/package regressions, then packages the relocatable bundle and
verifies it in ad-hoc mode. It stages the same native build, Spark, kernel and
`burrow` into JerboaDesktop (checked out with the `DESKTOP_REPO_TOKEN` secret),
builds the self-contained DMG and checks the packaged app: a valid seal,
Spark's intact Hypervisor entitlement, the bundled engine version, and
`--version` of the CLI, daemon and Spark run from inside
`Contents/Resources/bin`.

GitHub-hosted macOS runners expose no Hypervisor.framework, so CI boots no VMs.
Before promoting a candidate, run `scripts/release/native-macos.sh APP_ZIP
CANDIDATE_RUN OUTPUT_JSON` on an Apple Silicon Mac with macOS 26 or newer,
against the candidate's app ZIP. It runs the Spark functional suites
(`test-spark-macos.py`, `test-spark-network.py`, `test-spark-stats.py` and
`test-jerboa-snapshots.py`) with the binaries inside the app and records the
candidate run and the app archive's hash.
The separate `promote.yml` workflow requires that evidence and a release review,
verifies all platforms and only then updates stable and the website. See
[release operations]({% link release-process.md %}).

Releases are not Developer ID signed or notarized yet. Every Mach-O keeps its
ad-hoc signature and the DMG is unsigned, so Gatekeeper blocks the first launch
of a downloaded copy until it is allowed in System Settings → Privacy &
Security. No installer package is published, so the macOS path of `install.sh`
rejects these releases. R2 receives:

| Object | Purpose |
| --- | --- |
| `cli/vVERSION/jerboa-darwin-arm64` (and `.zst`) | Native CLI (ad-hoc signed) |
| `daemon/vVERSION/jerboad-darwin-arm64` (and `.zst`) | Native daemon (ad-hoc signed) |
| `desktop/vVERSION/jerboa-desktop-VERSION-macos-arm64.dmg` | Self-contained Desktop app with the complete runtime |
| `spark/vSPARK/spark-aarch64-apple-darwin.tar.gz` | The pinned Spark release archive |
| `kernel/vKERNEL/jerboa-kernel-KERNEL-aarch64.boot` | The pinned ARM64 Rust kernel |
| `burrow/vKERNEL/burrow-KERNEL-darwin-aarch64` | The pinned `burrow` for macOS |
| `releases/vVERSION/manifest.json` and `.minisig` | Signed metadata for pinned installations |
| `channels/stable.json` and `.minisig` | Signed current release metadata |

`SPARK` and `KERNEL` are the versions `spark.lock` and `rust-kernel.lock` pin.
The standalone CLI and daemon assets do not include Spark, the Rust kernel or
`burrow`; the DMG's app does, and the release manifest names the pinned
`spark`, `kernel` and `burrow` as components of their own. The `desktop`
component names the macOS DMG and the Windows installer. Promotion uploads every
versioned artifact and downloads and hashes each public download before it
updates the stable channel. A successful PR check alone does not publish to R2.

## Development bundle

The packaging command stages bytes but never builds, signs, installs, submits or
publishes them. It writes a complete bundle checksum inventory
(`SHA256SUMS`), a `distribution-manifest.json` with the digest of every input,
and a deterministic `tar.gz` with its `.sha256`. Spark comes from `scripts/spark.sh` and the Rust
kernel and burrow from `scripts/rust-kernel.sh`; each fetches the files its
lock pins and checks their digests:

```sh
epoch=$(git show -s --format=%ct HEAD)
scripts/spark.sh dist/spark
scripts/rust-kernel.sh dist/rust-kernel
sh scripts/build-macos.sh
python3 scripts/package-macos-distribution.py \
  --jerboa-dir dist/macos-arm64 \
  --spark-dir dist/spark \
  --runtime-dir dist/rust-kernel \
  --output-dir dist/macos-distribution/v0.0.0-dev \
  --version 0.0.0-dev \
  --source-date-epoch "$epoch"
python3 scripts/verify-macos-distribution.py \
  dist/macos-distribution/v0.0.0-dev/jerboa-0.0.0-dev-macos-arm64.tar.gz \
  --mode adhoc
```

The layout puts `jerboa`, `jerboad`, `spark`, the Rust kernel (`jkernel`) and
`burrow` together under `bin/`, which matches Jerboa's relative lookup. Every
executable links only system libraries, so the bundle has no `lib/`. Spark's
license is `share/spark/LICENSE`; Jerboa's `LICENSE`, `NOTICE` and
`THIRD_PARTY_LICENSES-go.txt` are at the top of the bundle.

Given identical input bytes, version, Git commit, script and
`SOURCE_DATE_EPOCH`, staging and archive bytes are deterministic. This claim is
limited to packaging: the example reuses prebuilt Jerboa inputs and the
released Spark, kernel and `burrow`.

## Reproducible source build

`scripts/build-macos-reproducible.py build` rebuilds, from a commit, the bundle
the `build-macos` job of `release.yml` packages. It clones the commit into a new
build root (uncommitted changes are not part of it, and the binaries carry the
same Git stamp as the release's), installs the Go toolchain
`scripts/macos-reproducible-lock.json` pins (Go 1.27.5, the version
`release.yml` and `go.mod` name, refused unless the archive has the SHA-256
go.dev publishes for it), and then runs the job's steps from the commit's own
scripts: `scripts/spark.sh` and `scripts/rust-kernel.sh` fetch the Spark, kernel
and `burrow` the locks pin, `scripts/build-macos.sh` builds `jerboa` and
`jerboad`, and the packaging and ad-hoc verification commands run with the
job's flags. Only `jerboa` and `jerboad` are compiled; nothing else of the
bundle is built from source. `compare` checks two build records file by file,
signed and pre-signature bytes:

```sh
export GH_TOKEN=$(gh auth token)   # optional: also checks build provenance
python3 scripts/build-macos-reproducible.py build --work /tmp/jerboa-repro-a --require-provenance
python3 scripts/build-macos-reproducible.py build --work /tmp/jerboa-repro-b --require-provenance
python3 scripts/build-macos-reproducible.py compare /tmp/jerboa-repro-a /tmp/jerboa-repro-b
```

`--commit` picks another revision (`HEAD` by default) and `--go-archive`
reuses a Go archive already downloaded, still checked against the lock. A
release links the stable-manifest floor its signed inventory records as
`min_stable_generated`; pass it with `--min-stable-generated` to rebuild that
release's `jerboa` and `jerboad`, which are published as
`cli/vVERSION/jerboa-darwin-arm64` and `daemon/vVERSION/jerboad-darwin-arm64`.
Each build root holds `build.log` and `build-record.json`; the bundle and its
archive are under `src/jerboa/dist/macos-distribution`.

`jerboa` and `jerboad` link C code through cgo, so their bytes also depend on
the Apple clang and SDK, and the archive's on the zlib of the Python that runs
the script. The record notes them, and `compare` calls two builds reproducible
only when those match as well. Two builds of one commit on the same Mac, in
different build roots, produce the same archive byte for byte; a build matches
the release's binaries only where its clang and SDK are the ones of the
`macos-26` runner that built them.

When `go.mod` moves to a new Go, update the lock with the SHA-256 that
`https://go.dev/dl/?mode=json` lists for `goVERSION.darwin-arm64.tar.gz`, and
`release.yml` with it: the build and `scripts/test_macos_distribution.py`
refuse a lock that disagrees with them.

## Verification

The ad-hoc verifier checks every checksum, the Mach-O ARM64 architecture and
strict code signature of `jerboa`, `jerboad`, `spark` and `burrow`, that Spark
carries exactly the Hypervisor entitlement and the others none, that every
dynamic library is a system one, and that `bin/jkernel` is an ARM64 ELF. It
extracts an archive to a new temporary directory and runs only `--version` for
Jerboa, the daemon and Spark. It does not start or replace the managed daemon, boot a VM, install
under `/usr/local`, or contact Apple.

Run the functional smoke against the relocated bundle as a separate acceptance
step. The test creates its own short-lived HOME, daemon socket, image store,
ports and VMs, then builds an ARM64 fixture and proves HTTP from the guest:

```sh
# Go must be on PATH: the test builds its guest with it.
bundle="$PWD/dist/macos-distribution/v0.0.0-dev/jerboa-0.0.0-dev-macos-arm64"
JERBOA_TEST_BIN="$bundle/bin" \
JERBOA_SPARK_BIN="$bundle/bin/spark" \
python3 scripts/test-spark-macos.py
```

## Developer ID and notarized release

Ad-hoc signing is suitable for local development evidence, not public release.
A distributable release needs a trusted `Developer ID Application` identity for
every Mach-O, a `Developer ID Installer` identity for the installer, Hardened
Runtime, the Spark Hypervisor entitlement, successful Apple notarization,
and a stapled ticket. Use a copy of the reviewed bundle:

```sh
scripts/sign-notarize-macos.sh \
  --input dist/macos-distribution/v1.2.3/jerboa-1.2.3-macos-arm64 \
  --output dist/macos-distribution/v1.2.3/jerboa-1.2.3-macos-arm64-signed \
  --application-identity 'Developer ID Application: Example Corp (TEAMID)' \
  --pkg dist/macos-distribution/v1.2.3/jerboa-1.2.3-macos-arm64.pkg \
  --installer-identity 'Developer ID Installer: Example Corp (TEAMID)'
```

That command signs locally and creates a signed installer, but does not contact
Apple. Only an explicitly authorized run may add:

```sh
  --notarize --notary-profile jerboa-notary
```

This invokes `notarytool submit --wait`, staples and validates the ticket, then
asks Gatekeeper to assess the installer. Never put Apple credentials in command
arguments or the repository; create the named Keychain profile separately.
The signing helper regenerates the bundle checksum inventory after changing the
Mach-O bytes and records `actual_signing` in the distribution manifest.
After notarization, verify both the signed bundle and the stapled
installer (this deliberately fails for an unstapled or ad-hoc artifact):

```sh
python3 scripts/verify-macos-distribution.py \
  dist/macos-distribution/v1.2.3/jerboa-1.2.3-macos-arm64-signed \
  --mode release \
  --installer-pkg dist/macos-distribution/v1.2.3/jerboa-1.2.3-macos-arm64.pkg
```

Release verification expands the installer without installing it and compares
every payload path, byte hash and file mode with the already verified signed
bundle. Installer scripts and payload files outside
`/usr/local/libexec/jerboa` are rejected, so an unrelated validly notarized
package cannot satisfy release verification.

Also run the isolated Spark functional suites documented in
[Spark on macOS]({% link macos-spark.md %}).

Preserve the license material and publish the final checksum file through an
authenticated release channel.
