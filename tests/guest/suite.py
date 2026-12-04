#!/usr/bin/env python3
"""Build and run the storage guest tests, each boot and reboot check.

  suite.py build --out DIR [--cc CC]
  suite.py run --bin DIR --kernel K --mkfs M --firecracker F --work DIR [--only NAME,...]

`build` compiles every program of CASES as a static executable for the guest
(on Linux, the host's own architecture; elsewhere pass a cross compiler with
--cc). `run` boots each case with run.py on a fresh disk, then boots the same
disk again for its restart check, and removes the disk before the next case:
only the console logs stay in the work directory. It prints one line per boot
and fails if any boot fails. CI runs it on the KVM runner with the kernel of
the change under test (see validate.yml, job guest-tests).
"""
import argparse
from pathlib import Path
import shutil
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent

# name, source, run.py arguments, program arguments, expected marker per boot.
# Every boot after the first reuses the first boot's disk.
CASES = [
    ("random_write", "random_write.c", ["--memory", "256", "--disk-size", "2G"], [],
     ["RANDOM WRITE PASS", "RANDOM RESTART PASS"]),
    ("truncate", "truncate.c", ["--memory", "128", "--disk-size", "2G"], [],
     ["TRUNCATE PASS", "TRUNCATE RESTART PASS"]),
    ("truncate_enospc", "truncate_enospc.c", ["--memory", "128", "--disk-size", "64M"], [],
     ["TRUNCATE ENOSPC PASS", "TRUNCATE ENOSPC RESTART PASS"]),
    ("large_write", "large_write.c", ["--memory", "2048", "--disk-size", "2G"], [],
     ["LARGE WRITE PASS", "LARGE WRITE RESTART PASS"]),
    ("disk_pressure", "disk_pressure.c", ["--memory", "256", "--disk-size", "2G"], [],
     ["DISK WRITE PASS", "DISK FULL PASS"]),
    ("concurrent_append", "concurrent_append.c", ["--memory", "2048", "--disk-size", "6G"], [],
     ["CONCURRENT APPEND PASS", "CONCURRENT APPEND RESTART PASS"]),
    ("sparse_random_write", "sparse_random_write.c",
     ["--memory", "2048", "--disk-size", "6G"], [],
     ["SPARSE RANDOM WRITE PASS", "SPARSE RANDOM WRITE RESTART PASS"]),
    # 400 000 scattered writes: one extent each without the windows of
    # tfs_sparse_window(), more than the kernel has memory to publish.
    ("sparse_random_write_many", "sparse_random_write.c",
     ["--memory", "2048", "--disk-size", "6G", "--timeout", "300"], ["100000"],
     ["SPARSE RANDOM WRITE PASS", "SPARSE RANDOM WRITE RESTART PASS"]),
    ("sparse_window", "sparse_window.c", ["--memory", "512", "--disk-size", "1G"], [],
     ["SPARSE WINDOW PASS", "SPARSE WINDOW RESTART PASS"]),
    ("extend_gap", "extend_gap.c", ["--disk-size", "256M"], ["clean"],
     ["EXTEND GAP PASS", "EXTEND GAP RESTART PASS"]),
    # 256 MiB: the program holds two 64 MiB images, so its fsyncs run short of
    # memory on x86. A kernel whose sync fails instead of reclaiming memory
    # fails them with ENOMEM.
    ("uninit_integrity", "uninit_integrity.c", ["--memory", "256", "--disk-size", "512M"], ["full"],
     ["UNINIT INTEGRITY PASS", "UNINIT INTEGRITY RESTART PASS"]),
    ("uninit_post", "uninit_integrity.c", ["--memory", "256", "--disk-size", "512M"], ["post"],
     ["UNINIT POST PASS", "UNINIT POST RESTART PASS"]),
    ("pagecache_mapped_pressure", "pagecache_mapped_pressure.c",
     ["--memory", "128", "--disk-size", "1G"], ["full"],
     ["MAPPED PRESSURE PASS", "MAPPED PRESSURE RESTART PASS"]),
    ("pub_enomem", "pub_enomem.c",
     ["--disk-size", "256M", "--option", "tfs_fail_pub_entries:1"], [],
     ["PUB ENOMEM PASS", "PUB ENOMEM RESTART PASS"]),
    ("pub_enomem_exhaust", "pub_enomem.c",
     ["--disk-size", "256M", "--option", "tfs_fail_pub_entries:1000000"], ["exhaust"],
     ["PUB ENOMEM EXHAUST PASS"]),
    ("commit_chunks", "commit_chunks.c",
     ["--disk-size", "256M", "--option", "pagecache_fail_commit_ops:2"], [],
     ["COMMIT CHUNKS PASS", "COMMIT CHUNKS RESTART PASS"]),
    ("pub_halt", "pub_halt.c",
     ["--disk-size", "256M", "--option", "tfs_halt_on_pub_entry:64", "--any-exit"], [],
     ["tfs: test halt with the filesystem lock held", "PUB HALT RESTART PASS"]),
    ("signal_exit_abort", "signal_exit.c",
     ["--cpus", "1", "--memory", "128", "--disk-size", "1G", "--option", "expected_exit_code:6"],
     ["abort"], ["RAISING SIGNAL 6", "SIGNAL RESTART PASS"]),
]


def build(a):
    a.out.mkdir(parents=True, exist_ok=True)
    built = set()
    for _, source, _, _, _ in CASES:
        if source in built:
            continue
        built.add(source)
        exe = a.out / Path(source).stem
        subprocess.run([a.cc, "-O2", "-Wall", "-Wextra", "-static", "-pthread",
                        str(HERE / source), "-o", str(exe)], check=True)
        print(f"built {exe}")


def run(a):
    only = set(a.only.split(",")) if a.only else None
    unknown = (only or set()) - {c[0] for c in CASES}
    if unknown:
        sys.exit(f"unknown cases: {', '.join(sorted(unknown))}")
    a.work.mkdir(parents=True, exist_ok=True)
    failed = []
    for name, source, opts, args, expects in CASES:
        if only and name not in only:
            continue
        work = a.work / name
        shutil.rmtree(work, ignore_errors=True)
        for boot, expect in enumerate(expects):
            cmd = [sys.executable, str(HERE / "run.py"), "--kernel", str(a.kernel),
                   "--mkfs", str(a.mkfs), "--firecracker", str(a.firecracker),
                   "--program", str(a.bin / Path(source).stem), "--work", str(work),
                   "--timeout", str(a.timeout), "--expect", expect, *opts]
            if boot:
                cmd.append("--reuse-disk")
            cmd += ["--", *args] if args else []
            start = time.monotonic()
            result = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                    text=True, errors="replace")
            took = time.monotonic() - start
            log = a.work / f"{name}.{boot}.log"
            log.write_text(result.stdout)
            ok = result.returncode == 0
            print(f"{'PASS' if ok else 'FAIL'} {name} boot {boot} ({expect}) {took:.0f}s",
                  flush=True)
            if not ok:
                failed.append(f"{name} boot {boot}")
                print("\n".join(result.stdout.splitlines()[-40:]), flush=True)
                break
        # Disks are up to several GiB: keep only the logs.
        for disk in ("root.img", "volume.img"):
            (work / disk).unlink(missing_ok=True)
    if failed:
        sys.exit("failed: " + ", ".join(failed))


def main():
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)
    b = sub.add_parser("build")
    b.add_argument("--out", type=Path, required=True)
    b.add_argument("--cc", default="cc")
    r = sub.add_parser("run")
    for name in ("bin", "kernel", "mkfs", "firecracker", "work"):
        r.add_argument("--" + name, type=Path, required=True)
    r.add_argument("--timeout", type=int, default=300, help="seconds per boot")
    r.add_argument("--only", help="comma-separated case names")
    a = p.parse_args()
    build(a) if a.command == "build" else run(a)


if __name__ == "__main__":
    main()
