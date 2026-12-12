#!/usr/bin/env python3
"""Security regressions for macOS distribution handling."""

from __future__ import annotations

import importlib.util
import hashlib
import io
import json
import pathlib
import re
import shutil
import subprocess
import tarfile
import tempfile
import unittest


SCRIPT_DIR = pathlib.Path(__file__).resolve().parent


def load_script(name: str):
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), SCRIPT_DIR / name)
    module = importlib.util.module_from_spec(spec)
    assert spec.loader
    spec.loader.exec_module(module)
    return module


VERIFY = load_script("verify-macos-distribution.py")
SIGNING = load_script("update-macos-signing-metadata.py")
PACKAGE = load_script("package-macos-distribution.py")


class ExtractSecurityTests(unittest.TestCase):
    def archive(self, members):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        path = pathlib.Path(temporary.name) / "input.tar.gz"
        with tarfile.open(path, "w:gz") as output:
            for info, content in members:
                output.addfile(info, io.BytesIO(content) if content is not None else None)
        return path, pathlib.Path(temporary.name) / "extract"

    @staticmethod
    def directory(name):
        info = tarfile.TarInfo(name)
        info.type = tarfile.DIRTYPE
        return info, None

    @staticmethod
    def file(name, content=b"ok"):
        info = tarfile.TarInfo(name)
        info.size = len(content)
        return info, content

    def rejected_without_extraction(self, members, message):
        archive, target = self.archive(members)
        target.mkdir()
        sentinel = target / "sentinel"
        sentinel.write_text("untouched")
        with self.assertRaisesRegex(SystemExit, message):
            VERIFY.safe_extract(archive, target)
        self.assertEqual(list(target.iterdir()), [sentinel])
        self.assertEqual(sentinel.read_text(), "untouched")

    def test_fifo_rejected(self):
        fifo = tarfile.TarInfo("root/fifo")
        fifo.type = tarfile.FIFOTYPE
        self.rejected_without_extraction([self.directory("root"), (fifo, None)], "not a regular")

    def test_device_rejected(self):
        device = tarfile.TarInfo("root/device")
        device.type = tarfile.CHRTYPE
        self.rejected_without_extraction([self.directory("root"), (device, None)], "not a regular")

    def test_symlink_rejected(self):
        link = tarfile.TarInfo("root/link")
        link.type = tarfile.SYMTYPE
        link.linkname = "/tmp/outside"
        self.rejected_without_extraction([self.directory("root"), (link, None)], "not a regular")

    def test_duplicate_rejected(self):
        self.rejected_without_extraction(
            [self.directory("root"), self.file("root/file", b"one"), self.file("root/file", b"two")],
            "duplicate",
        )

    def test_empty_path_rejected(self):
        self.rejected_without_extraction([(tarfile.TarInfo(""), b"")], "empty")

    def test_parent_path_rejected(self):
        self.rejected_without_extraction([self.directory("root"), self.file("root/../outside")], "unsafe")


class TreeSecurityTests(unittest.TestCase):
    def test_file_symlink_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            (root / "real").write_text("data")
            (root / "link").symlink_to(root / "real")
            with self.assertRaisesRegex(SystemExit, "symlink"):
                VERIFY.validate_regular_tree(root)

    def test_directory_symlink_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary) / "bundle"
            outside = pathlib.Path(temporary) / "outside"
            root.mkdir()
            outside.mkdir()
            (root / "linkdir").symlink_to(outside, target_is_directory=True)
            with self.assertRaisesRegex(SystemExit, "symlink"):
                VERIFY.validate_regular_tree(root)

    def test_checksum_parent_rejected_before_read(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary) / "bundle"
            root.mkdir()
            outside = pathlib.Path(temporary) / "outside"
            outside.write_text("secret")
            (root / "SHA256SUMS").write_text("0" * 64 + "  ../outside\n")
            with self.assertRaisesRegex(SystemExit, "invalid checksum"):
                VERIFY.verify_checksums(root)

    def test_checksum_symlink_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary) / "bundle"
            root.mkdir()
            outside = pathlib.Path(temporary) / "outside"
            outside.write_text("secret")
            (root / "link").symlink_to(outside)
            (root / "SHA256SUMS").write_text(hashlib.sha256(b"secret").hexdigest() + "  link\n")
            with self.assertRaisesRegex(SystemExit, "escapes bundle"):
                VERIFY.verify_checksums(root)

    def test_packaging_input_directory_symlink_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary) / "input"
            outside = pathlib.Path(temporary) / "outside"
            root.mkdir()
            outside.mkdir()
            (root / "linkdir").symlink_to(outside, target_is_directory=True)
            with self.assertRaisesRegex(SystemExit, "symlink"):
                PACKAGE.validate_input_tree(root, "test input")

    def test_different_installer_payload_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = pathlib.Path(temporary)
            bundle = base / "bundle"
            installed = base / "payload/usr/local/libexec/jerboa"
            bundle.mkdir()
            installed.mkdir(parents=True)
            (bundle / "binary").write_bytes(b"reviewed")
            (installed / "binary").write_bytes(b"different")
            with self.assertRaisesRegex(SystemExit, "bytes differ"):
                VERIFY.compare_installer_payload(bundle, base / "payload")

    @unittest.skipUnless(shutil.which("pkgbuild") and shutil.which("pkgutil"), "macOS package tools required")
    def test_pkgbuild_payload_matches_bundle(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = pathlib.Path(temporary)
            bundle = base / "bundle"
            bundle.mkdir()
            (bundle / "bin").mkdir()
            executable = bundle / "bin/tool"
            executable.write_bytes(b"tool")
            executable.chmod(0o755)
            (bundle / "metadata").write_text("reviewed")
            package_root = base / "root/usr/local/libexec"
            package_root.mkdir(parents=True)
            shutil.copytree(bundle, package_root / "jerboa")
            package = base / "probe.pkg"
            subprocess.run(
                ["pkgbuild", "--root", str(base / "root"), "--identifier", "dev.jerboa.payload-test",
                 "--version", "0.0.0", str(package)], check=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            )
            expanded = base / "expanded"
            subprocess.run(["pkgutil", "--expand-full", str(package), str(expanded)], check=True)
            self.assertEqual(VERIFY.compare_installer_payload(bundle, expanded / "Payload"), 2)


REPRO = load_script("build-macos-reproducible.py")


class ReproducibleBuildTests(unittest.TestCase):
    ROOT = SCRIPT_DIR.parent

    def test_lock_pins_the_go_release_builds_with(self):
        # A stale lock (Go 1.26 against a go.mod that needs 1.27) is what
        # broke this build once: the lock, go.mod and release.yml move together.
        lock = REPRO.load_lock(REPRO.DEFAULT_LOCK)
        go_mod = (self.ROOT / "go.mod").read_text()
        self.assertEqual(REPRO.required_toolchain(go_mod), lock["go"]["version"])
        REPRO.check_lock_matches(lock, go_mod)
        release = (self.ROOT / ".github/workflows/release.yml").read_text()
        self.assertEqual(set(re.findall(r"go-version: (\S+)", release)), {lock["go"]["version"]})
        self.assertIn(f"MACOSX_DEPLOYMENT_TARGET: '{lock['macosx_deployment_target']}'", release)

    def test_required_toolchain(self):
        self.assertEqual(REPRO.required_toolchain("module m\n\ngo 1.27.0\n\ntoolchain go1.27.5\n"), "1.27.5")
        self.assertEqual(REPRO.required_toolchain("module m\ngo 1.27.0 // comment\n"), "1.27.0")
        with self.assertRaisesRegex(SystemExit, "no go version"):
            REPRO.required_toolchain("module m\n")
        lock = {"go": {"version": "1.26.0"}}
        with self.assertRaisesRegex(SystemExit, "wants Go 1.27.5, the lock pins 1.26.0"):
            REPRO.check_lock_matches(lock, "go 1.27.0\ntoolchain go1.27.5\n")

    def test_lock_rejects_a_go_entry_without_a_digest(self):
        with tempfile.TemporaryDirectory() as directory:
            path = pathlib.Path(directory) / "lock.json"
            for go in ({"version": "1.27.5"}, {"version": "1.27.5", "sha256": "ab"}, {"sha256": "a" * 64}):
                path.write_text(json.dumps({"format_version": 2, "go": go}))
                with self.subTest(go=go), self.assertRaisesRegex(SystemExit, "version and a SHA-256"):
                    REPRO.load_lock(path)
            path.write_text(json.dumps({"format_version": 1, "fingerprint": {}}))
            with self.assertRaisesRegex(SystemExit, "format 2"):
                REPRO.load_lock(path)

    def go_archive(self, directory, members):
        path = pathlib.Path(directory) / "go.tar.gz"
        with tarfile.open(path, "w:gz") as output:
            for info, content in members:
                output.addfile(info, io.BytesIO(content) if content is not None else None)
        return path

    @staticmethod
    def member(name, content=b"x"):
        info = tarfile.TarInfo(name)
        info.size = len(content)
        return info, content

    def test_go_archive_is_refused_unless_it_is_the_locked_one(self):
        with tempfile.TemporaryDirectory() as directory:
            archive = self.go_archive(directory, [self.member("go/VERSION", b"go1.27.5\ntime x\n")])
            locked = {"go": {"version": "1.27.5", "sha256": hashlib.sha256(archive.read_bytes()).hexdigest()}}
            other = {"go": {"version": "1.27.5", "sha256": "0" * 64}}
            root = pathlib.Path(directory) / "refused"
            root.mkdir()
            with self.assertRaisesRegex(SystemExit, "the lock pins"):
                REPRO.fetch_go(other, root, archive)
            self.assertEqual(list(root.iterdir()), [])
            root = pathlib.Path(directory) / "accepted"
            root.mkdir()
            self.assertEqual(REPRO.fetch_go(locked, root, archive), root / "go")
            wrong = {"go": {"version": "1.27.6", "sha256": locked["go"]["sha256"]}}
            root = pathlib.Path(directory) / "wrong-version"
            root.mkdir()
            with self.assertRaisesRegex(SystemExit, "does not hold Go 1.27.6"):
                REPRO.fetch_go(wrong, root, archive)

    def test_go_archive_members_stay_inside_go(self):
        link = tarfile.TarInfo("go/link")
        link.type = tarfile.SYMTYPE
        link.linkname = "/etc"
        for members in ([self.member("go/../outside")], [self.member("/go/abs")], [self.member("other/file")],
                        [(link, None)]):
            with tempfile.TemporaryDirectory() as directory:
                archive = self.go_archive(directory, members)
                lock = {"go": {"version": "1.27.5", "sha256": hashlib.sha256(archive.read_bytes()).hexdigest()}}
                root = pathlib.Path(directory) / "root"
                root.mkdir()
                with self.subTest(member=members[0][0].name), self.assertRaisesRegex(SystemExit, "unexpected member"):
                    REPRO.fetch_go(lock, root, archive)
                self.assertEqual(list(root.iterdir()), [])
                self.assertFalse((pathlib.Path(directory) / "outside").exists())

    @staticmethod
    def record(root, files, environment="e", archive="a", commit="c"):
        return {"build_root": root, "version": "v", "commit": commit, "min_stable_generated": None,
                "recipe_sha256": {"r": "1"}, "go_archive_sha256": "g", "environment": {"clang": environment},
                "archive_sha256": archive, "components": {"bundle": files}}

    def test_compare_equal_independent_builds(self):
        files = {"bin/x": {"sha256": "s", "unsigned_sha256": "u", "mode": "0o755"}}
        report = REPRO.compare_records(self.record("/a", files), self.record("/b", dict(files)))
        self.assertTrue(report["reproducible"])
        self.assertEqual(report["macho_files"], ["bundle/bin/x"])

    def test_compare_distinguishes_signature_only_difference(self):
        left = {"bin/x": {"sha256": "s", "unsigned_sha256": "u", "mode": "0o755"}}
        right = {"bin/x": {"sha256": "other", "unsigned_sha256": "u", "mode": "0o755"}}
        report = REPRO.compare_records(self.record("/a", left), self.record("/b", right))
        self.assertFalse(report["reproducible"])
        self.assertEqual([d["kind"] for d in report["differences"]], ["sha256"])

    def test_compare_refuses_same_root_other_environment_or_commit(self):
        files = {"bin/x": {"sha256": "s", "unsigned_sha256": "u", "mode": "0o755"}}
        self.assertFalse(REPRO.compare_records(self.record("/a", files), self.record("/a", files))["reproducible"])
        report = REPRO.compare_records(self.record("/a", files), self.record("/b", files, environment="other clang"))
        self.assertFalse(report["same_environment"])
        self.assertFalse(report["reproducible"])
        report = REPRO.compare_records(self.record("/a", files), self.record("/b", files, commit="d"))
        self.assertFalse(report["same_inputs"])
        self.assertFalse(report["reproducible"])

    def test_compare_reports_missing_file(self):
        files = {"bin/x": {"sha256": "s", "unsigned_sha256": "u", "mode": "0o755"}}
        report = REPRO.compare_records(self.record("/a", files), self.record("/b", {}))
        self.assertEqual(report["differences"][0]["kind"], "missing")
        self.assertFalse(report["reproducible"])

    def test_unsigned_hash_ignores_adhoc_signature(self):
        if not (shutil.which("clang") and shutil.which("codesign")):
            self.skipTest("clang/codesign required")
        with tempfile.TemporaryDirectory() as directory:
            base = pathlib.Path(directory)
            (base / "main.c").write_text("int main(void){return 0;}\n")
            binary = base / "probe"
            subprocess.run(["clang", "-o", str(binary), str(base / "main.c")], check=True)
            other = base / "probe-other"
            shutil.copyfile(binary, other)
            # Same signing path, different signature content: pre-signature bytes must match.
            for path, identifier in ((binary, "one.identity"), (other, "another.identity")):
                subprocess.run(["codesign", "--force", "--sign", "-", "--timestamp=none", "--identifier", identifier,
                                str(path)], check=True, capture_output=True)
            self.assertNotEqual(hashlib.sha256(binary.read_bytes()).digest(), hashlib.sha256(other.read_bytes()).digest())
            self.assertEqual(REPRO.unsigned_sha256(binary), REPRO.unsigned_sha256(other))
            self.assertTrue(REPRO.is_macho(binary))
            self.assertFalse(REPRO.is_macho(base / "main.c"))


class SigningMetadataTests(unittest.TestCase):
    def test_signature_is_recorded_and_checksums_rewritten(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            (root / "bin").mkdir()
            (root / "bin/spark").write_bytes(b"signed")
            (root / "distribution-manifest.json").write_text('{"version":"test"}')
            (root / "SHA256SUMS").write_text("old-root")
            old_argv = SIGNING.sys.argv
            self.addCleanup(setattr, SIGNING.sys, "argv", old_argv)
            SIGNING.sys.argv = ["update-macos-signing-metadata.py", str(root)]
            SIGNING.main()
            manifest = (root / "distribution-manifest.json").read_text()
            self.assertIn('"actual_signing": "developer-id"', manifest)
            sums = (root / "SHA256SUMS").read_text()
            self.assertIn(f"{hashlib.sha256(b'signed').hexdigest()}  bin/spark\n", sums)
            self.assertIn(f"{hashlib.sha256(manifest.encode()).hexdigest()}  distribution-manifest.json\n", sums)


if __name__ == "__main__":
    unittest.main()
