# Jerboa v0.64.0

Validation evidence. The [changelog entry](../../../CHANGELOG.md#0640---2026-12-04) says what changes and what to do when upgrading.

Candidate: [47348239554](https://github.com/AitorConS/jerboa/actions/runs/47348239554).

- Engine: `3a0d1180021b6610e396f1a8c788755d6184196f`
- Desktop: `0b47235537313fd642bfa4444f7b706d06426cc2`
- Spark: `7b2126b9a760e4b2ed6ac47fb14d77ac0173c857` (the same commit as v0.63.0)
- Product: `v0.64.0`
- Linux kernel toolset: `v0.2.6`, built and validated by this candidate run.

## Native Mac

The actual candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 26.6.2. The checkout matched the candidate engine commit. The test used an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.64.0-macos-arm64.zip`.

SHA-256: `8616fc189f5e4cc46fa1a16e82706fe6fc8fe780528e3665a5886b4c51435b3c`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs four suites: start and stop, networks and Compose, statistics, and snapshots. These are functional checks, not throughput benchmarks.

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.
- `experiments/hvf/ci/hvf.sh` of the Spark repository was not run for this release.

## Linux

The candidate ran the full validation on the KVM runner:
- the unit, integration, end-to-end and guest storage suites;
- the upgrade from the live stable release (v0.63.0) to this build.

It built the kernel toolset v0.2.6 from the engine commit and booted it under QEMU/KVM 10.2.1 and Firecracker 1.17.0. The [kernel report](kernel-boot.json) is the candidate inventory's `kernel_boot` record. It binds both results to the engine commit, the candidate run and the SHA-256 of each toolset file.

## Windows

The signed installer passed the full installer smoke on a Windows machine started for this run only.

Every job of this run passed on its first attempt.
