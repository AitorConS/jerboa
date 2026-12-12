---
layout: default
title: Release operations
description: "How jerboa releases are built, validated and published: candidates, native macOS evidence, promotion and the signed stable channel."
nav_order: 14
---

# Release operations

The engine repository owns product publication. Desktop builds packages; the website
consumes signed published metadata. A VERSION.md edit alone never publishes anything.

## Daily validation

`main.yml` is a small entry point with one required status, **CI required**. It calls
`validate.yml`; the final check fails on missing, failed or cancelled selected jobs.
Documentation-only PRs skip code validation. Changes of the pinned Rust kernel
(`rust-kernel.lock`), of the pinned Spark (`spark.lock`), workflows and integration/E2E tests run the full
validation suite even on PRs. Main pushes and release candidates run full
validation. Other PRs run tidy, lint, unit/race/coverage, vulnerability and release
protocol checks. Keep the `kvm` environment review for code that will run on owned
machines. Do not weaken that review to shorten the queue.

Do not reuse outputs across incompatible architecture/libc/toolchain combinations. `ci-timings`
records actual job execution durations. GitHub does not expose a reliable ready-for-
runner timestamp in that API; queue and approval latency are explicitly unknown, not
calculated by subtracting workflow creation time. Compare p50/p95 over a representative
sample before claiming the 3–5 minute PR target has been achieved.

### Self-hosted KVM runner access

The `if:` guards (head repository must be this one) and `environment: kvm` on the
KVM jobs are lines of workflow files that a `pull_request` run takes from the pull
request itself: a fork can delete them, or add a workflow naming
`[self-hosted, linux, kvm]`. They document intent; they do not enforce it. What
enforces it is outside the pull request's reach:

- **Runner job-started hook.** Install `scripts/release/kvm-runner-guard.py` and
  its launcher `kvm-runner-guard.sh` on the runner, with the launcher as the
  `ACTIONS_RUNNER_HOOK_JOB_STARTED` script (the runner accepts only `.sh`, `.ps1`
  and `.js` hooks) and `JERBOA_KVM_REPOSITORY=JerboaVM/jerboa` (see the
  script's header). Before any step
  of a job it refuses pull requests whose head is another repository, events other
  than push, pull_request, workflow_dispatch and schedule, and workflows other than
  `main.yml`, `release.yml` and `nightly.yml`. Push, `workflow_dispatch` and
  schedule jobs run only when both the ref and the workflow file are
  `refs/heads/main`: they wait for no review (the nightly KVM jobs carry no
  `environment: kvm`, so the scheduled run never waits for a person), and a
  dispatch can name any branch. Test a branch on the runner through its pull
  request, whose jobs wait for the `kvm` review. The check only takes effect
  once the guard is reinstalled on the runner. Reinstall it from main when it
  changes: a candidate's run of the E2E job compares the installed copy with the
  revision being released (`kvm-runner-guard.py check-installed`) and fails with
  the install command when they differ. A unit test fails when a workflow with
  KVM jobs is missing from its list.
- **Settings > Actions > General:** "Require approval for all external
  contributors" for fork pull request workflows.
- **Environment `kvm`:** required reviewer (the owner), so same-repository pull
  request jobs wait for a review of the revision they run.
- **Runner:** dedicated to this repository, not shared with other repositories;
  preferably ephemeral (`--ephemeral`, re-registered per job). While it is
  persistent, a job can leave state for the next one, which is why release
  assembly trusts no artifact a KVM job could replace (see
  [Promote](#promote)).

The E2E job of `validate.yml` runs on the self-hosted KVM runner with the
Spark, Rust kernel and `burrow` that `spark.lock` and `rust-kernel.lock` pin
(`scripts/spark.sh`, `scripts/rust-kernel.sh`, digests checked). Windows has
its own end-to-end suite on the Windows Hypervisor Platform, `windows-e2e.yml`,
on a self-hosted WHP runner behind the `whp` environment: it runs on pushes to
main, nightly and on dispatch, never for a pull request, and a candidate does
not run it. Native Mac validation remains manual (see
[Prepare a candidate](#prepare-a-candidate), step 7).

### Upgrade tests

Two layers show that an installed machine survives the next release.

**State compatibility, with the unit tests.** `internal/upgradetest/testdata`
holds what released versions left on disk: `scripts/upgrade/make-fixture.py`
runs the released `jerboa` and `jerboad` (downloaded and checked against that
release's signed manifest) through a fixed scenario and packs their home
directories together with what that version reported about them. The tests in
`internal/upgradetest`, `internal/release` and `cmd/jerboad` restore that state
and require the current stores, daemon and CLI to show the same images, names,
VMs, volumes, networks, snapshots, compose project, credentials and settings,
also after a first start interrupted at every write, a half-finished migration
and damaged files. A fixture is restored where it was recorded
(`/var/tmp/jerboa-upgrade-fixture`), because the state names absolute paths.

Record a fixture for every release, once it is published, on both
platforms. The recorder downloads the release's `jerboa`, `jerboad`, Spark,
Rust kernel and `burrow` and checks them against its signed manifest; it runs
as an ordinary user and needs `go`, `zstd`, `curl`, and `minisign` or the Go
toolchain:

```sh
scripts/upgrade/make-fixture-docker.sh v0.1.0      # Linux x86_64 with /dev/kvm, in a container
python3 scripts/upgrade/make-fixture.py --version v0.1.0 \
    --out internal/upgradetest/testdata             # Linux x86_64 with /dev/kvm, or macOS 26 on Apple Silicon
```

The Linux fixture needs KVM, because Spark runs the guests: record it on the
KVM runner's host or another Linux x86_64 machine with `/dev/kvm`, not in
Docker Desktop on a Mac.

The fixtures of v0.55.1 to v0.63.0 are of the line before the restart (the C
kernel on QEMU and Firecracker). That line is not an upgrade source, but its
homes stay: given one, the current code refuses its images by name, with the
way out (rebuild them), opens the rest (VMs, volumes, networks, compose
project, settings) and deletes nothing. A fixture records which line it is of (`kernel` in its
`fixture.json`), and the tests order and select by line before version.
`TestFixturesCoverTheLatestRelease` fails once `VERSION.md` is more than one
minor version ahead of the newest Linux fixture, so the version bump of the
release after a forgotten one does not pass CI. Until a Linux fixture of the
0.1 line is committed it accepts only 0.1.0, so the bump to 0.1.1 needs the
Linux fixture of 0.1.0.

There is no end-to-end upgrade test of an installed machine: Jerboa
restarted at 0.1.0 with Spark as its only hypervisor, and nothing installed
before that is upgraded in place.

## Prepare a candidate

1. Merge validated engine and Desktop changes. Choose the exact 40-character
   Desktop commit. Spark and the Rust kernel are the ones `spark.lock` and
   `rust-kernel.lock` pin in the commit being released: change them in a
   pull request, not at dispatch. The candidate refuses a Spark commit that
   is not on the main branch of `JerboaVM/Spark` or whose check runs did not
   all succeed.
2. Run `python3 scripts/release/prepare-release.py X.Y.Z` and merge the result.
   It names the `Unreleased` section of `CHANGELOG.md` after the version (dated
   today in UTC, or `--date`), opens a new empty `Unreleased`, adds the version's
   link definition and writes `VERSION.md`. Use a **new** version whenever the
   intended stable bytes differ from an already-published version. Merging does
   not publish. The changelog entry is the release's notes: the candidate refuses
   a version without one, naming this command, and carries the entry as
   `releases/<v>/notes.md` in its signed inventory.
3. Dispatch **Build release candidate** (`release.yml`) on `main` with its two
   inputs: `version` (as in `VERSION.md`, e.g. `v0.1.0`) and `desktop_sha` (the
   40-character `JerboaVM/JerboaDesktop` commit). The `inputs` job
   (`candidate.py lock`) checks and records them.
4. Approve the `kvm` environment for the E2E job of the full validation
   (`validate.yml` on the self-hosted KVM runner) after reviewing the source
   revisions, and the `release` environment for the macOS, Windows and
   assembly jobs.
5. Wait for the jobs:
   - **validate**: the full suite, the KVM end-to-end tests among them;
   - **build-release**: `jerboa` and `jerboad` for Linux amd64 and arm64 and
     Windows amd64, each linked with the stable floor;
   - **build-macos** (`macos-26`): builds and tests the native CLI and daemon,
     fetches the pinned Spark, Rust kernel and `burrow` with
     `REQUIRE_PROVENANCE=1`, packages and verifies the relocatable runtime, and
     builds the Desktop DMG and the app ZIP (`macos-app`) with all of them in
     `Resources/bin`;
   - **windows**: stages the run's Windows CLI and daemon (with their
     version/hash manifests), Spark, `burrow.exe` and the x86_64 kernel into the
     Desktop installer, signs it when `CSC_LINK` is configured, and checks every
     file the installer carries. It never fetches stable to decide what to
     package;
   - **assemble**: checks every artifact against the digest its producing job
     recorded, fetches the pinned runtime (`candidate.py runtime`), and signs
     the candidate manifest and inventory (`candidate.py assemble`).
6. Download `release-candidate` and `macos-app` from the run. The candidate includes a
   manifest signed for the `candidate` channel, a signed inventory with source
   revisions, exact payload hashes, and a generated Windows update feed. Stable
   remains unchanged: clients and `install.sh` only accept a manifest whose channel
   is `stable`, and only promotion signs one, so an unpromoted or rejected candidate
   cannot be served to them as a release.
7. Run native Mac tests on the candidate app using `scripts/release/native-macos.sh`.
   Commit the JSON result as `docs/releases/<version>/native-macos.json` on main
   (with its log and the record of the release, which links to the changelog
   entry instead of repeating the notes). Promotion reads it from there. A hosted
   Mac VM does not provide Hypervisor.framework.

### What the candidate decides by itself

Nothing below is entered or remembered by the operator; the `inputs` job
(`candidate.py lock`) does it and the later jobs enforce it.

- **Stable floor.** `lock` downloads the live stable manifest, verifies its
  signature and records its `generated` time as `min_stable_generated`. Every
  `jerboa` and `jerboad` of the candidate is linked with
  `-X …/internal/release.MinStableGenerated=<that time>`, so a released client
  with no state of its own refuses any stable manifest older than the one that
  was live when its release was built. Assembly looks for the value in each CLI
  and daemon binary of each platform and refuses one that lacks it; the signed
  inventory records it. `lock` fails if the value committed in
  `internal/release/freshness.go` (the fallback of builds from source) is later
  than the live manifest, which would make source builds refuse stable: lower it
  in a pull request and build again. When the origin answers that
  `channels/stable.json` does not exist (a 404, nothing else), no release is
  live, as before the first release of the line restarted at 0.1.0: `lock`
  then uses the committed value as the floor. That value is later than every
  manifest the old line signed, so its binaries refuse a replay of any of them.
- **Pipeline generation.** The inventory records `candidate.PIPELINE`. Promotion
  accepts only candidates of its own generation, so one assembled before a
  pipeline change is rebuilt instead of being promoted by mistake. Whoever
  changes what a candidate must contain bumps the number; a test pins the
  inventory's fields to it and fails when they change without a bump.
- **Release notes.** The changelog entry of the version (see step 2).
- **Runtime.** A release ships the Spark, Rust kernel and burrow its lock
  files pin, and names them in its signed manifest as the `spark`, `kernel`
  and `burrow` components (Spark and burrow per platform, the kernel per
  architecture), re-hosted beside the release. Assembly (`candidate.py
  runtime`) downloads each file from the GitHub release of its repository,
  refuses one whose SHA-256 is not the one its lock pins, and requires a
  build-provenance attestation from that repository's release workflow at
  the pinned tag (`gh attestation verify --signer-workflow --source-ref`). The Mac package carries the
  kernel (`bin/jkernel`, aarch64) and burrow beside `jerboad`, fetched the
  same way by `scripts/rust-kernel.sh` with `REQUIRE_PROVENANCE=1`; its Spark
  is built from source at `spark.lock`'s commit, which `candidate.py lock`
  requires to be the commit of the Spark release tag.
- **Restart.** Promotion refuses a version lower than the live one, except
  once: the stable manifest of v0.64.0, the last release before the restart
  at 0.1.0, may be replaced by a 0.1.x release.
- **Runner guard.** See [Self-hosted KVM runner access](#self-hosted-kvm-runner-access).
- A version that is not newer than the published one only gets a warning: such a
  candidate can be built to exercise the pipeline, and promotion refuses it.

Candidates currently retain artifacts for 30 days (platform intermediates use the
repository default unless overridden). Expired candidates must be rebuilt and
revalidated. Never pretend a rebuilt binary is the old candidate. R2 release artifacts
are retained; these workflows contain no automated deletion.

## Promote

Dispatch **Promote release** (`promote.yml`) on main with its two inputs:
`candidate_run`, the ID of the successful candidate run, and `macos_evidence`, an
HTTPS link to the native Mac test evidence (the release record under
`docs/releases/<version>/`, for example). The `release` environment must require
an owner review. `candidate.py authorize` refuses a run that is not a successful
`workflow_dispatch` of `release.yml` on `main`, and an evidence link that is not
HTTPS. Promotion itself checks that
`docs/releases/<version>/native-macos.json` in its checkout names this candidate
run, the hash of its app archive (`inventory.native_macos_app.sha256`), its
version and `"result": "pass"`, and refuses to publish otherwise; the reviewer
judges what the report says was tested. Running the native tests remains a
manual step, not an automated claim of native validation.

The coordinator rejects a failed/non-main candidate, wrong workflow, mixed versions,
missing platforms, invalid signatures, changed bytes, an older version, or a previously
published version with another manifest. Production paths remain compatible with old
clients, including `desktop/jerboa-desktop-setup-X.Y.Z.exe`.

It also rejects, before writing anything and with a message that says to
rebuild the candidate (dispatch **Build release candidate** again on main, repeat
the native Mac validation on the new run, promote that run):

- a candidate of another pipeline generation, or without a recorded stable floor
  or release notes;
- a candidate whose stable floor is older than the live stable manifest, that is,
  one built before the release that is now live was promoted: its binaries would
  accept a replay of the manifests that release replaced. A retry of the same
  candidate after a partial promotion is exempt.

Promotion signs the stable manifest only after its checks pass: the candidate's
manifest with its channel changed to `stable` and nothing else (the generation time
stays the candidate's, so a retry re-creates the same bytes and signature). It
uploads immutable objects, including that manifest as `releases/<v>/manifest.json`
and the candidate's as `releases/<v>/candidate-manifest.json`, records a signed
receipt, verifies public artifact downloads, then updates `channels/stable.json`,
its detached signature, and `desktop/latest.yml`. The release notes are published as
`releases/<v>/notes.md`. The final step (`candidate.py website`) dispatches
`release-sync.yml` of `JerboaVM/Jerboa_Docs` on `main` with the version, which
checks signed published metadata, verifies both download URLs, preserves existing
editorial notes and commits generated metadata. Verify the website workflow and Vercel
status separately; successful dispatch means queued, not deployed.

Public documentation is maintained in `JerboaVM/Jerboa_Public_Docs`, with its own
CI and scheduled/manual sync workflow. Product promotion does not dispatch a
documentation deployment. The old engine `Deploy Docs` workflow has been removed;
keep `docs/` as an input to the public documentation sync.

Artifacts of a run share one namespace, which the run's self-hosted KVM jobs can
also write to, and are downloaded by name. Each GitHub-hosted job that uploads an
artifact a later trusted job uses therefore records its digest
(`scripts/release/artifact-digest.py record`) as a job output, which no other job
can set, and the consumer checks the download against it before using, executing
or signing anything (`verify`). Assembly downloads every artifact by its own
name, never by pattern.

Every workflow downloads each artifact into a directory of its own outside the
checkout, `${{ runner.temp }}/artifacts/<name>`, never over the checkout: an
artifact unpacked there could replace `scripts/release/` before the scripts
that check it and sign the release run. The download is verified where it
lands, and only then `artifact-digest.py copy` puts its files where the
scripts read them (`release-lock.json`, `dist/`, ...).
`copy` refuses symlinks and special files, never overwrites a file, never
writes outside the working directory or into what the job runs or builds from
(`scripts/`, `.github/`, `cmd/`, `internal/`, `go.mod`, `go.sum`,
`Makefile`, `bin/`, ...), and, given file names, refuses an artifact that holds
anything else. `test_workflows.py` fails on a
download step whose `path` is anything else. A missing or
different digest fails the job; rebuild the candidate rather than re-running only
the consumer. The release binaries assembly runs for their version check get an
environment without the signing seed or other credentials.

## Reattempts and partial failures

- Before channel promotion: stable stays at the previous version. Re-run the failed
  promotion using the original successful candidate. Identical objects are skipped.
- During the manifest/signature transition: existing clients can temporarily fail
  signature verification. This is fail-closed. Re-run promotion immediately; a
  same-version resume is accepted only for the identical signed manifest.
- After stable, before Windows feed/web: re-run promotion. It verifies/reuses the same
  immutable objects and completes the remaining pointers; it never rebuilds.
- Web only: re-run `release-sync.yml` with the current stable version. It rejects an
  old version and updates no installer binaries.
- Existing version with different bytes: do not overwrite. Cut a new patch version.

Multi-object R2 updates and a Vercel deployment are not a transaction. A future client
protocol can use a single reference to a signed release envelope; preserve compatibility
with older clients while migrating. Do not describe current promotion as atomic.

## Rollback and signing

The automated promoter intentionally rejects downgrades. For broken application
behavior, publish a corrected patch (possibly based on the previous source). Repointing
stable backwards does not automatically downgrade already-updated Electron clients.
An emergency rollback requires a reviewed client/downgrade policy and restoration of
the complete old manifest/signature/feed set; never modify historic binary contents.

Every assembled manifest carries `generated`, its UTC creation time. The promoter
refuses to publish a manifest generated before the live one, and clients record, per
release origin and channel, the newest `generated` they accepted (in
`~/.jerboa/release-state.json`) and refuse an older manifest, or one without the
field once a dated one was seen. A restored old manifest is therefore refused by
clients that saw a newer one: an emergency rollback means re-signing the old content
as a new candidate, not republishing the old manifest bytes.

Clients with no state of their own (a first run, or `~/.jerboa` lost) still have a
floor for the stable channel: `release.MinStableGenerated`, compiled into the binary,
and the generation time `install.sh` recorded in `/etc/jerboa/release-state.json`,
whichever is newer. A stable manifest older than that floor, or without
`generated`, is refused. Release binaries get the floor from the candidate
workflow: the generation time of the stable manifest that was live when the
candidate was built (see
[What the candidate decides by itself](#what-the-candidate-decides-by-itself)).
Nobody raises it by hand. The value committed in `internal/release/freshness.go`
only reaches builds from source; it is the engine commit time of a promoted
release (`TZ=UTC git log -1 --date=iso-strict-local --format=%cd <sha>`) and may
be raised to that of a newer one, never beyond the live stable manifest's
`generated` (the candidate workflow refuses that). There is no maximum age:
releases are irregular and a floor that expired would stop offline mirrors and
old installs.

In `release.yml` the Mac app is signed ad hoc (`-c.mac.identity=-`), and Spark
keeps the ad-hoc signature with the Hypervisor entitlement that Spark's release
workflow gave it. Nothing in these workflows Developer ID signs or notarizes
the app: 0.1.0 was published signed ad hoc, and the docs tell users how to
allow its first launch. Production Developer ID/notarization requires a certificate and Apple credentials;
`sign-notarize-macos.sh` contains the runtime signing procedure. Windows uses
`CSC_LINK`/`CSC_KEY_PASSWORD` when configured. Configure and test these identities before
claiming signed/notarized distribution. Do not remove Spark's hypervisor
entitlement when signing nested binaries. Native-runner provisioning and commercial
signing credentials are external prerequisites, not fabricated by CI.

## Package releases

`packages.yml` runs independently on changed recipes or a manual package selection.
Builds use isolated hosted Linux machines and `fail-fast: false`. Package failures do
not turn a successful product promotion red. Pushes validate recipes without publishing. The index is updated only when selected
builds succeed on a manual run with `publish: true`. The publish job extends only the
index whose serial equals the repository variable `PKG_INDEX_MIN_SERIAL` and records
the new serial there afterwards, or stops the next publish until it is recorded
(see [Package recipes]({% link package-recipes.md %})). Existing package-index storage is retained; migrating package archives
to immutable per-recipe revisions is a separate format migration, not a product-release
side effect.

## Migration checklist

- Install the Desktop staging script and website sync workflow first.
- Validate the new engine workflow on its working branch with no stable promotion.
- Switch branch protection to **CI required** only after observing it pass; preserve
  strict/up-to-date protection and the KVM environment review.
- Configure the **release** environment with owner review and main-only deployment.
- Merge the new engine workflows; the previous main publisher and standalone Desktop
  publisher must both be disabled. Confirm there are no other stable writers.
- Build a candidate on main, validate native Mac evidence and review the inventory.
- Promote only a new release when it is intended for users. Implementing this migration
  does not itself require shipping a new application version.

### Bootstrap installer provenance

Candidate assembly includes `scripts/install.sh` as
`releases/<version>/install.sh` in the signed inventory. After promotion verifies
the release, it updates `https://releases.jerboa.dev/install.sh` from those exact
candidate bytes with `Cache-Control: no-cache`, then verifies the public download.
The `jerboa.dev/install.sh` redirect therefore receives installer fixes alongside
the release, including the daemon service capabilities needed for guest DNS.
Promotion never substitutes the installer from its own checkout. Retrying a
legacy candidate without a tracked installer leaves the bootstrap alias alone;
publish a new candidate to update it.

### License texts

Candidate assembly also publishes, from its checkout, `LICENSE`, `NOTICE` and
`THIRD_PARTY_LICENSES-go.txt` at
`releases/<version>/<same path>` in the signed inventory
(`candidate.RELEASE_LICENSES`); promotion serves them as `text/plain`. The
manifest cannot name them, because released clients reject unknown manifest
fields, so clients check them against the inventory instead: its signature, a
trusted comment `candidate:<run> version:<version>` naming the release, and the
SHA-256 it records. `install.sh` installs them in `/usr/local/share/doc/jerboa`.
A release published before these files existed has none in its inventory, and
the installer goes on without them.

## Image registry operations

The image registry (`registry.jerboa.dev`, [user guide]({% link registry.md %}),
[protocol]({% link registry-protocol.md %})) server and its operations live in
a private repository. The Go client and the protocol stay here; the server's
CI runs this repository's `tests/registry` end to end on every change and
daily against `main`, so a client change that breaks the protocol fails there
within a day.
