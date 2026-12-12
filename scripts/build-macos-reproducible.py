#!/usr/bin/env python3
"""Rebuild the macOS ARM64 bundle release.yml builds, from a commit, and compare builds.

Subcommands:

  build    Clone a commit into a new build root, install the Go toolchain the
           lock pins (checked against its official SHA-256), fetch the Spark,
           Rust kernel and burrow that spark.lock and rust-kernel.lock pin
           (scripts/spark.sh and scripts/rust-kernel.sh check their digests),
           then build, package and verify the bundle with the commands and
           flags of release.yml's build-macos job, and record what it made.
  compare  Compare two build records: signed bytes and pre-signature bytes.

Jerboa compiles only jerboa and jerboad; every other file of the bundle is a
pinned release. The build runs in a clean clone, so uncommitted changes are
not part of it and the binaries carry the same VCS stamp as the release's.
It never signs with an identity, notarizes, installs or publishes.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import platform
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
import zlib

SCRIPT = pathlib.Path(__file__).resolve()
JERBOA = SCRIPT.parents[1]
DEFAULT_LOCK = SCRIPT.with_name("macos-reproducible-lock.json")
SYSTEM_PATH = "/usr/bin:/bin:/usr/sbin:/sbin"


# --------------------------------------------------------------------------- utils

def sha256_file(path: pathlib.Path) -> str:
    value = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def output(*argv, env=None, cwd=None) -> str:
    return subprocess.check_output([str(a) for a in argv], text=True, env=env, cwd=cwd,
                                   stderr=subprocess.STDOUT).strip()


class Log:
    def __init__(self, path: pathlib.Path):
        self.handle = path.open("a")

    def run(self, argv, env, cwd=None):
        argv = [str(a) for a in argv]
        self.handle.write(f"$ (cwd={cwd}) {' '.join(argv)}\n")
        self.handle.flush()
        result = subprocess.run(argv, env=env, cwd=cwd, stdout=self.handle, stderr=subprocess.STDOUT)
        if result.returncode:
            raise SystemExit(f"command failed ({result.returncode}): {' '.join(argv)}; see {self.handle.name}")


def is_macho(path: pathlib.Path) -> bool:
    with path.open("rb") as source:
        magic = source.read(4)
    return magic in (b"\xcf\xfa\xed\xfe", b"\xfe\xed\xfa\xcf", b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca")


def unsigned_sha256(path: pathlib.Path) -> str:
    """Hash of the Mach-O bytes with the code signature removed (pre-signature bytes)."""
    with tempfile.TemporaryDirectory(prefix="jerboa-unsigned-") as temporary:
        copy = pathlib.Path(temporary) / path.name
        shutil.copyfile(path, copy)
        subprocess.run(["/usr/bin/codesign", "--remove-signature", str(copy)], check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        return sha256_file(copy)


def inventory(root: pathlib.Path) -> dict:
    """Per-file signed/pre-signature hashes of a tree (regular files only)."""
    result = {}
    for path in sorted(p for p in root.rglob("*") if p.is_file() and not p.is_symlink()):
        relative = path.relative_to(root).as_posix()
        entry = {"sha256": sha256_file(path), "mode": oct(stat.S_IMODE(path.stat().st_mode))}
        if is_macho(path):
            entry["unsigned_sha256"] = unsigned_sha256(path)
        result[relative] = entry
    return result


# --------------------------------------------------------------------------- lock

def load_lock(path: pathlib.Path) -> dict:
    lock = json.loads(path.read_text())
    go = lock.get("go") if isinstance(lock, dict) else None
    if lock.get("format_version") != 2 or not isinstance(go, dict):
        raise SystemExit(f"{path}: not a format 2 toolchain lock")
    version, sha256 = go.get("version", ""), go.get("sha256", "")
    if not version or "/" in version or len(sha256) != 64 or any(c not in "0123456789abcdef" for c in sha256):
        raise SystemExit(f"{path}: the go entry needs a version and a SHA-256")
    return lock


def go_archive_name(lock: dict) -> str:
    return f"go{lock['go']['version']}.darwin-arm64.tar.gz"


def required_toolchain(go_mod: str) -> str:
    """The Go version go.mod asks for: its toolchain line, else its go line."""
    found = {}
    for line in go_mod.splitlines():
        words = line.split("//", 1)[0].split()
        if len(words) == 2 and words[0] in ("go", "toolchain"):
            found[words[0]] = words[1]
    if found.get("toolchain", "").startswith("go"):
        return found["toolchain"][2:]
    if "go" in found:
        return found["go"]
    raise SystemExit("go.mod names no go version")


def check_lock_matches(lock: dict, go_mod: str) -> None:
    # GOTOOLCHAIN=local would refuse a newer requirement anyway; this says
    # which file to update instead of failing inside the build.
    wanted = required_toolchain(go_mod)
    if wanted != lock["go"]["version"]:
        raise SystemExit(f"go.mod of the commit wants Go {wanted}, the lock pins {lock['go']['version']}; "
                         "update scripts/macos-reproducible-lock.json with the official SHA-256 of that release")


# -------------------------------------------------------------------------- build

def fetch_go(lock: dict, root: pathlib.Path, archive: pathlib.Path | None) -> pathlib.Path:
    """Unpack the locked Go toolchain into root/go, refusing any other bytes."""
    name = go_archive_name(lock)
    if archive is None:
        archive = root / "downloads" / name
        archive.parent.mkdir()
        with urllib.request.urlopen(f"https://go.dev/dl/{name}") as response, archive.open("xb") as target:
            shutil.copyfileobj(response, target)
    got = sha256_file(archive)
    if got != lock["go"]["sha256"]:
        raise SystemExit(f"{archive} has SHA-256 {got}, the lock pins {lock['go']['sha256']}")
    with tarfile.open(archive) as source:
        members = source.getmembers()
        for member in members:
            parts = pathlib.PurePosixPath(member.name).parts
            if member.name.startswith("/") or ".." in parts or not parts or parts[0] != "go" \
                    or not (member.isfile() or member.isdir()):
                raise SystemExit(f"unexpected member in {name}: {member.name}")
        source.extractall(root, members=members)
    goroot = root / "go"
    if not (goroot / "VERSION").read_text().startswith(f"go{lock['go']['version']}\n"):
        raise SystemExit(f"{name} does not hold Go {lock['go']['version']}")
    return goroot


def clone(source: pathlib.Path, revision: str, target: pathlib.Path, log: Log, env: dict) -> str:
    commit = output("git", "-C", source, "rev-parse", "--verify", f"{revision}^{{commit}}")
    log.run(["git", "clone", "--quiet", "--no-local", "--no-checkout", source, target], env)
    log.run(["git", "-C", target, "checkout", "--quiet", "--detach", commit], env)
    return commit


def environment(env: dict) -> dict:
    """What, besides the locked Go, decides the bytes: the C toolchain cgo links
    with, the host, and the zlib that compresses the archive."""
    return {
        "macos": output("sw_vers", "-productVersion"),
        "macos_build": output("sw_vers", "-buildVersion"),
        "machine": platform.machine(),
        "clang": output("clang", "--version", env=env).splitlines()[0],
        "sdk_version": output("xcrun", "--show-sdk-version", env=env),
        "sdk_build": output("xcrun", "--show-sdk-build-version", env=env),
        "python": platform.python_version(),
        "zlib": zlib.ZLIB_RUNTIME_VERSION,
    }


def cmd_build(args) -> None:
    if platform.system() != "Darwin" or platform.machine() != "arm64":
        raise SystemExit("the macOS bundle builds only on macOS ARM64")
    lock_file = args.lock.resolve()
    lock = load_lock(lock_file)
    root = args.work.resolve()
    if root.exists():
        raise SystemExit(f"build root already exists (refusing to reuse objects): {root}")
    root.mkdir(parents=True)
    for name in ("home", "tmp", "toolbin"):
        (root / name).mkdir()
    log = Log(root / "build.log")
    goroot = root / "go"
    # gh checks the build provenance of Spark, the kernel and burrow; it is
    # the one tool taken from the caller's PATH, and it builds nothing.
    gh = shutil.which("gh")
    if gh:
        (root / "toolbin/gh").symlink_to(gh)
    env = {
        "PATH": f"{goroot}/bin:{root / 'toolbin'}:{SYSTEM_PATH}",
        "HOME": str(root / "home"),
        "TMPDIR": str(root / "tmp"),
        "LANG": "C", "LC_ALL": "C", "TZ": "UTC",
        # As release.yml's build-macos job.
        "MACOSX_DEPLOYMENT_TARGET": lock["macosx_deployment_target"],
        # GOROOT pins the compiler and linker even if a PATH entry that
        # scripts/build-macos.sh adds holds another go; GOTOOLCHAIN=local
        # forbids switching to a downloaded one.
        "GOROOT": str(goroot), "GOTOOLCHAIN": "local", "GOENV": "off", "GOTELEMETRY": "off",
        "GOPATH": str(root / "gopath"), "GOCACHE": str(root / "gocache"), "GOMODCACHE": str(root / "gomodcache"),
        # Leaves the module cache deletable with the build root; it does not
        # reach the compiler or the linker.
        "GOFLAGS": "-modcacherw",
    }
    for name in ("GH_TOKEN",):
        if name in os.environ:
            env[name] = os.environ[name]
    if args.require_provenance:
        env["REQUIRE_PROVENANCE"] = "1"
    # Release candidates link the floor their lock records (release.yml passes
    # JERBOA_MIN_STABLE_GENERATED to scripts/build-macos.sh); without it the
    # binaries keep the value committed in the source.
    if args.min_stable_generated:
        env["JERBOA_MIN_STABLE_GENERATED"] = args.min_stable_generated

    src = root / "src/jerboa"
    commit = clone(args.source.resolve(), args.commit, src, log, env)
    check_lock_matches(lock, (src / "go.mod").read_text())
    fetch_go(lock, root, args.go_archive.resolve() if args.go_archive else None)
    if output(goroot / "bin/go", "version", env=env) != f"go version go{lock['go']['version']} darwin/arm64":
        raise SystemExit("the unpacked Go does not report the locked version")

    # The steps of release.yml's build-macos job, from the commit's own scripts.
    spark, runtime = root / "spark", root / "rust-kernel"
    log.run(["bash", "scripts/spark.sh", spark], env, cwd=src)
    log.run(["bash", "scripts/rust-kernel.sh", runtime], env, cwd=src)
    log.run(["sh", "scripts/build-macos.sh"], env, cwd=src)
    version = (src / "VERSION.md").read_text().strip()
    epoch = output("git", "show", "-s", "--format=%ct", "HEAD", env=env, cwd=src)
    log.run([sys.executable, "scripts/package-macos-distribution.py", "--jerboa-dir", "dist/macos-arm64",
             "--spark-dir", spark, "--runtime-dir", runtime,
             "--output-dir", "dist/macos-distribution", "--version", version,
             "--source-date-epoch", epoch], env, cwd=src)
    dist = src / "dist/macos-distribution"
    bundle = dist / f"jerboa-{version}-macos-arm64"
    log.run([sys.executable, "scripts/verify-macos-distribution.py", bundle, "--mode", "adhoc"], env, cwd=src)
    for name in ("jerboa", "jerboad"):
        built = output(goroot / "bin/go", "version", bundle / "bin" / name, env=env)
        if not built.endswith(f": go{lock['go']['version']}"):
            raise SystemExit(f"bin/{name} was not built by the locked Go: {built}")

    archive = dist / f"{bundle.name}.tar.gz"
    recipe = {name: sha256_file(path) for name, path in (
        ("scripts/build-macos-reproducible.py", SCRIPT), ("lock", lock_file))}
    record = {
        "format_version": 2,
        "version": version,
        "commit": commit,
        "min_stable_generated": args.min_stable_generated or None,
        "build_root": str(root),
        "recipe_sha256": recipe,
        "go_archive_sha256": lock["go"]["sha256"],
        "environment": environment(env),
        "archive": str(archive),
        "archive_sha256": sha256_file(archive),
        "components": {"bundle": inventory(bundle)},
    }
    (root / "build-record.json").write_text(json.dumps(record, indent=2, sort_keys=True) + "\n")
    print(json.dumps({"build_root": str(root), "archive": str(archive), "archive_sha256": record["archive_sha256"]}))


# ------------------------------------------------------------------------ compare

def compare_records(first: dict, second: dict) -> dict:
    differences = []
    for component in sorted(set(first["components"]) | set(second["components"])):
        a, b = first["components"].get(component, {}), second["components"].get(component, {})
        for name in sorted(set(a) | set(b)):
            left, right = a.get(name), b.get(name)
            if left is None or right is None:
                differences.append({"component": component, "file": name, "kind": "missing",
                                    "first": left is not None, "second": right is not None})
                continue
            for key in ("sha256", "unsigned_sha256", "mode"):
                if left.get(key) != right.get(key):
                    differences.append({"component": component, "file": name, "kind": key,
                                        "first": left.get(key), "second": right.get(key)})
    inputs = ("version", "commit", "min_stable_generated", "recipe_sha256", "go_archive_sha256")
    same_inputs = all(first.get(key) == second.get(key) for key in inputs)
    same_environment = first.get("environment") == second.get("environment")
    distinct_roots = first["build_root"] != second["build_root"]
    counts = {c: len(first["components"].get(c, {})) for c in first["components"]}
    macho = sorted({f"{c}/{n}" for c in first["components"] for n, e in first["components"][c].items() if "unsigned_sha256" in e})
    return {
        "same_inputs": same_inputs,
        "same_environment": same_environment,
        "distinct_build_roots": distinct_roots,
        "archive_sha256": {"first": first["archive_sha256"], "second": second["archive_sha256"]},
        "archive_equal": first["archive_sha256"] == second["archive_sha256"],
        "files_compared": counts,
        "macho_files": macho,
        "differences": differences,
        "reproducible": (same_inputs and same_environment and distinct_roots and not differences
                         and first["archive_sha256"] == second["archive_sha256"]),
        "scope": ("signed ad-hoc bytes (sha256) and pre-signature Mach-O bytes (unsigned_sha256) compared per file; "
                  "valid only for the recorded commit, locked Go and C toolchain/host environment"),
    }


def cmd_compare(args) -> None:
    first = json.loads((args.first / "build-record.json").read_text())
    second = json.loads((args.second / "build-record.json").read_text())
    report = compare_records(first, second)
    text = json.dumps(report, indent=2, sort_keys=True) + "\n"
    if args.output:
        args.output.write_text(text)
    print(text, end="")
    if not report["reproducible"]:
        raise SystemExit(1)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    build = sub.add_parser("build")
    build.add_argument("--work", type=pathlib.Path, required=True, help="new build root; must not exist")
    build.add_argument("--commit", default="HEAD", help="revision of --source to build (default: HEAD)")
    build.add_argument("--source", type=pathlib.Path, default=JERBOA,
                       help="Jerboa repository to clone the commit from (default: this checkout)")
    build.add_argument("--lock", type=pathlib.Path, default=DEFAULT_LOCK)
    build.add_argument("--go-archive", type=pathlib.Path,
                       help="an already downloaded Go archive of the lock; checked against its SHA-256")
    build.add_argument("--min-stable-generated",
                       help="stable-manifest floor to link, as the release's signed inventory records it")
    build.add_argument("--require-provenance", action="store_true",
                       help="fail unless gh and GH_TOKEN check the build provenance of Spark, the kernel and burrow")
    build.set_defaults(func=cmd_build)
    compare = sub.add_parser("compare")
    compare.add_argument("first", type=pathlib.Path)
    compare.add_argument("second", type=pathlib.Path)
    compare.add_argument("--output", type=pathlib.Path)
    compare.set_defaults(func=cmd_compare)
    args = parser.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
