"""scripts/rust-kernel.sh and scripts/spark.sh on each host, without the network.

Each script runs from a copy of itself beside a lock file of the test's own,
with curl and uname replaced: curl serves the bytes the lock pins, and uname
says which host it is.
"""
import hashlib, io, os, shutil, subprocess, sys, tarfile, tempfile, unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
HOSTS = {'windows': ('MINGW64_NT-10.0-20348', 'x86_64'), 'linux': ('Linux', 'x86_64'), 'darwin': ('Darwin', 'arm64')}


def spark_archive(exe):
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode='w:gz') as tar:
        for name, data in [('./LICENSE', b'Spark license\n'), ('./' + exe, b'spark binary for ' + exe.encode())]:
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    return out.getvalue()


class Fetch:
    def __init__(self, script, lock, assets, host):
        self.tmp = Path(tempfile.mkdtemp())
        (self.tmp / 'scripts').mkdir()
        shutil.copy(ROOT / 'scripts' / script, self.tmp / 'scripts' / script)
        served = self.tmp / 'served'
        served.mkdir()
        lines = ['repo=JerboaVM/test', 'version=0.2.0', 'commit=' + 'a' * 40]
        for name, data in assets.items():
            (served / name).write_bytes(data)
            lines.append(f'asset {name} {hashlib.sha256(data).hexdigest()}')
        (self.tmp / lock).write_text('\n'.join(lines) + '\n')
        fake = self.tmp / 'bin'
        fake.mkdir()
        system, machine = HOSTS[host]
        (fake / 'uname').write_text(f'#!/bin/sh\ncase "$1" in -s) echo {system} ;; -m) echo {machine} ;; esac\n')
        # curl -fsSL --retry 3 -o OUT URL: the file named by the URL's last part.
        (fake / 'curl').write_text(f'#!/bin/sh\nfor a; do url=$a; done\nwhile [ "$1" != -o ]; do shift; done\n'
                                   f'cp "{served}/${{url##*/}}" "$2"\n')
        # GNU sha256sum: a file name with a backslash in it is printed escaped,
        # and the line then starts with a backslash; standard input is "-".
        (fake / 'sha256sum').write_text(
            f'#!/bin/sh\nexec "{sys.executable}" -c \'import hashlib, sys\n'
            'if len(sys.argv) < 2:\n    print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest() + "  -")\n'
            'else:\n    p = sys.argv[1]; h = hashlib.sha256(open(p, "rb").read()).hexdigest()\n'
            '    print("\\\\" + h + "  " + p.replace("\\\\", "\\\\\\\\") if "\\\\" in p else h + "  " + p)\n'
            '\' "$@"\n')
        for f in fake.iterdir():
            f.chmod(0o755)
        self.script = self.tmp / 'scripts' / script
        self.env = {'PATH': f'{fake}:/usr/bin:/bin', 'HOME': str(self.tmp)}

    def run(self, *args):
        return subprocess.run(['bash', str(self.script), *args], env=self.env, capture_output=True, text=True)

    def close(self):
        shutil.rmtree(self.tmp)


class RustKernelFetch(unittest.TestCase):
    ASSETS = {'jerboa-kernel-0.2.0-x86_64.boot': b'x86 kernel', 'jerboa-kernel-0.2.0-aarch64.boot': b'arm kernel',
              'burrow-0.2.0-windows-x86_64.exe': b'MZ burrow', 'burrow-0.2.0-linux-x86_64': b'ELF burrow',
              'burrow-0.2.0-darwin-aarch64': b'Mach-O burrow'}

    def fetch(self, host):
        f = Fetch('rust-kernel.sh', 'rust-kernel.lock', self.ASSETS, host)
        self.addCleanup(f.close)
        out = f.tmp / 'out'
        result = f.run(str(out))
        self.assertEqual(result.returncode, 0, result.stderr)
        return out

    def test_windows_takes_burrow_exe_and_copies_the_short_names(self):
        out = self.fetch('windows')
        self.assertEqual((out / 'burrow-0.2.0-windows-x86_64.exe').read_bytes(), b'MZ burrow')
        for short, data in [('burrow.exe', b'MZ burrow'), ('jkernel-x86_64.boot', b'x86 kernel'),
                            ('jkernel-aarch64.boot', b'arm kernel')]:
            self.assertFalse((out / short).is_symlink(), short)
            self.assertEqual((out / short).read_bytes(), data, short)
        self.assertFalse((out / 'burrow').exists())
        self.assertEqual(sorted(p.name for p in out.iterdir() if p.name.endswith('.part')), [])

    def test_unix_hosts_link_the_short_names(self):
        for host, burrow in [('linux', 'burrow-0.2.0-linux-x86_64'), ('darwin', 'burrow-0.2.0-darwin-aarch64')]:
            with self.subTest(host=host):
                out = self.fetch(host)
                self.assertEqual(os.readlink(out / 'burrow'), burrow)
                self.assertEqual(os.readlink(out / 'jkernel-x86_64.boot'), 'jerboa-kernel-0.2.0-x86_64.boot')
                self.assertFalse((out / 'burrow.exe').exists())

    def test_a_directory_with_a_backslash_is_checked_by_digest(self):
        # The runner's temporary directory on Windows is a path such as
        # C:\\a\\_temp, which GNU sha256sum prints escaped.
        f = Fetch('rust-kernel.sh', 'rust-kernel.lock', self.ASSETS, 'windows')
        self.addCleanup(f.close)
        out = f.tmp / 'run\\temp'
        result = f.run(str(out))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((out / 'burrow.exe').read_bytes(), b'MZ burrow')

    def test_bytes_the_lock_does_not_pin_are_refused(self):
        f = Fetch('rust-kernel.sh', 'rust-kernel.lock', self.ASSETS, 'windows')
        self.addCleanup(f.close)
        (f.tmp / 'served' / 'burrow-0.2.0-windows-x86_64.exe').write_bytes(b'MZ other')
        result = f.run(str(f.tmp / 'out'), 'burrow-0.2.0-windows-x86_64.exe')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('the lock pins', result.stderr)
        self.assertEqual(list((f.tmp / 'out').iterdir()), [])


class SparkFetch(unittest.TestCase):
    def fetch(self, host, name, exe):
        f = Fetch('spark.sh', 'spark.lock', {name: spark_archive(exe)}, host)
        self.addCleanup(f.close)
        out = f.tmp / 'out'
        result = f.run(str(out))
        self.assertEqual(result.returncode, 0, result.stderr)
        return out

    def test_windows_extracts_spark_exe_and_its_license(self):
        out = self.fetch('windows', 'spark-x86_64-pc-windows-msvc.tar.gz', 'spark.exe')
        self.assertEqual((out / 'spark.exe').read_bytes(), b'spark binary for spark.exe')
        self.assertEqual((out / 'LICENSE').read_bytes(), b'Spark license\n')
        self.assertFalse((out / 'spark').exists())

    def test_a_directory_with_a_backslash_is_checked_by_digest(self):
        f = Fetch('spark.sh', 'spark.lock', {'spark-x86_64-pc-windows-msvc.tar.gz': spark_archive('spark.exe')}, 'windows')
        self.addCleanup(f.close)
        out = f.tmp / 'run\\temp'
        result = f.run(str(out))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((out / 'spark.exe').read_bytes(), b'spark binary for spark.exe')

    def test_unix_extracts_spark_and_its_license(self):
        out = self.fetch('linux', 'spark-x86_64-unknown-linux-musl.tar.gz', 'spark')
        self.assertTrue(os.access(out / 'spark', os.X_OK))
        self.assertEqual((out / 'LICENSE').read_bytes(), b'Spark license\n')


if __name__ == '__main__':
    unittest.main()
