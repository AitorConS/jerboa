# Jerboa v0.1.0

Validation evidence. The [changelog entry](../../../CHANGELOG.md#010---2026-12-10) says what changes; 0.1.0 restarts Jerboa on Spark and the Rust kernel, with no upgrade from 0.64.0 or earlier.

Candidate: [48827718033](https://github.com/JerboaVM/jerboa/actions/runs/48827718033).

- Engine: `fe9df16a9a0e22b35872a48add327a07bf6e91ce`
- Desktop: `10a63c84ca795ac7b6d68ffade940c9bd580f84e`
- Spark: 0.2.1, `888ad52ea72ad8ac12f0fc9b7994148f51f6ec37` (`spark.lock`)
- Rust kernel and burrow: 0.2.0 (`rust-kernel.lock`)
- Product: `v0.1.0`

## Native Mac

The actual candidate app ZIP passed `scripts/release/native-macos.sh` on a physical Apple Silicon Mac (M5) running macOS 27.2.1, from a checkout of the candidate engine commit, with an isolated daemon and temporary VM state.

App: `jerboa-desktop-0.1.0-macos-arm64.zip`.

SHA-256: `45ac931fc9373747b576b6ddc3099425cdcc14ce33ce3de758bba32685392e73`. It matches `native_macos_app.sha256` in the candidate's signed inventory.

- [Machine-readable result](native-macos.json)
- [Test output](native-macos.log)

The script runs four suites: start and stop (with published-port collisions, which Spark 0.2.1 now refuses), networks and Compose, statistics, and snapshots (including a VM with volumes). These are functional checks, not throughput benchmarks.

An earlier candidate of this version found that Spark 0.2.0 left a VM running without a published port another VM held; Spark 0.2.1 fails that start instead (JerboaVM/Spark#69).

**Not exercised:**
- Jerboa Desktop itself was not opened; only the binaries inside the packaged app were run.

## Linux

The candidate ran the validation suites on the KVM runner: unit, integration and end-to-end, with Spark and the Rust kernel the locks pin. There is no upgrade test from the previous stable release: nothing before 0.1.0 is an upgrade source.

## Windows

The candidate packaged the Desktop installer with the native engine (`jerboad.exe`, Spark, `burrow.exe` and the x86_64 Rust kernel) and checked every piece it carries. No VM was started on Windows by this run; the Windows Hypervisor Platform end-to-end suite runs on main.
