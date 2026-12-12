# Contributing

Thanks for contributing to Jerboa.

This project spans:

- Go CLI and daemon code
- Linux, macOS and Windows host integration
- VM lifecycle and networking on Spark
- the release protocol that signs and publishes what users install

The hypervisor and the kernel live in their own repositories:
[JerboaVM/Spark](https://github.com/JerboaVM/Spark) and
[JerboaVM/jerboa-kernel](https://github.com/JerboaVM/jerboa-kernel) (the Rust
kernel and `burrow`). This repository pins their releases in `spark.lock` and
`rust-kernel.lock`.

Keep changes narrow and technically defensible.

## Before You Start

Read first:

- [README.md](README.md)
- [CLAUDE.md](CLAUDE.md), which describes the layout and what a review looks for
- docs under `docs/`, in particular [Architecture](docs/architecture.md)

Make sure your change matches the current project posture. Small, concrete improvements are much easier to review than speculative expansion.

## Development Setup

Typical commands:

```bash
make build
make test
make lint
make tidy-check
```

Requires Go 1.27+ (`go.mod` pins the toolchain).

Additional suites:

```bash
make e2e                                                          # end-to-end, against dist/
python3 -m unittest discover -s scripts/release -p 'test_*.py'    # release protocol
python3 scripts/release/changelog.py check                        # CHANGELOG.md structure
```

The end-to-end suite needs Spark, the Rust kernel and `burrow` at the versions
the lock files pin (`scripts/spark.sh DIR` and `scripts/rust-kernel.sh DIR`
fetch them; `JERBOA_E2E_SPARK`, `JERBOA_E2E_KERNEL` and `JERBOA_E2E_BURROW`
name them, see `scripts/run-e2e.sh`) and a hypervisor: `/dev/kvm` on Linux
(as your user, in the `kvm` group; nothing needs root), Hypervisor.framework
on macOS 26+ on Apple Silicon, the Windows Hypervisor Platform on Windows.

## Change Scope

Preferred contributions:

- correctness fixes
- test coverage for existing behavior
- documentation corrections
- operational hardening
- small UX improvements with low ambiguity

Use more caution with:

- networking semantics
- daemon lifecycle changes on macOS (launchd) and Windows
- how the daemon drives Spark (`internal/vm`)
- changes of the pinned Spark (`spark.lock`) or Rust kernel and `burrow`
  (`rust-kernel.lock`)
- on-disk formats and state files (`internal/durable`, `internal/upgradetest`)
- broad CLI behavior changes

## Coding Expectations

- follow existing code patterns
- keep edits localized
- add tests proportional to risk
- avoid unrelated refactors in the same change
- update docs when behavior changes

## Performance Work

- Read [the macOS performance log](docs/benchmarks/macos-performance-log.md)
  before an experiment, and add its verdict to the log when it ends.
- Push your branch and open a draft pull request when you start, not when you
  finish. Kernel, VMM and daemon changes are measured against each other, and
  a branch that only exists on one machine cannot be seen by whoever is
  measuring the same area.
- Show the comparison (`scripts/benchmark-compare.py`) in the pull request.

## Pull Requests

A good PR should state:

1. what changed
2. why it changed
3. what you verified
4. what remains risky or unverified

If a change is platform-specific, say so explicitly.

## Documentation Changes

If you change:

- CLI flags
- daemon behavior
- networking behavior
- build behavior
- Windows workflows

then update the relevant docs in `docs/` and any root-level public docs affected by the change.

## Changelog

[CHANGELOG.md](CHANGELOG.md) records what changed for users in each version.
If your change is one a user would notice (a new or changed command, flag or
default, a fix, something removed, a security fix), add a line to the
`Unreleased` section under `Added`, `Changed`, `Deprecated`, `Removed`,
`Fixed` or `Security`, with the pull request number. Write what the user sees
and, when an existing setup is affected, what to do about it; put those
entries first. Refactors, tests, CI and dependency bumps need no entry. At
release time `Unreleased` is renamed to `## [X.Y.Z] - YYYY-MM-DD`, its link is
added at the end of the file, and a new empty `Unreleased` is opened;
`docs/releases/vX.Y.Z/` then records only the validation evidence and links to
that entry. `python3 scripts/release/changelog.py check` verifies the
structure, and CI runs it.

## Security

For sensitive issues, do not open a public bug with exploit details first. Follow [SECURITY.md](SECURITY.md).
