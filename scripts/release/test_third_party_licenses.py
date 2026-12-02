"""kernel/THIRD_PARTY_LICENSES covers the kernel's third-party code and ships with it."""
import re
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LICENSES = ROOT / 'kernel' / 'THIRD_PARTY_LICENSES'

# Development helpers that are never built into an artifact.
NOT_SHIPPED = {'kernel/LICENSE', 'kernel/scripts/apply-format', 'kernel/scripts/git-pre-commit-format'}

# Every build that packages the kernel or mkfs must copy the license texts.
PACKAGERS = ['distro/build.sh', 'scripts/build-macos.sh', 'scripts/build-macos-reproducible.py']


class ThirdPartyLicensesTests(unittest.TestCase):
    def setUp(self):
        self.text = LICENSES.read_text()

    def test_every_vendored_dependency_has_its_license(self):
        makefile = (ROOT / 'kernel' / 'Makefile').read_text()
        repos = re.findall(r'\.vendored:\s*GITFLAGS=.*?https://github\.com/[^/\s]+/([^/\s]+?)\.git', makefile)
        self.assertEqual(sorted(repos), ['acpica', 'lwip', 'mbedtls'], 'vendored dependencies changed: update THIRD_PARTY_LICENSES')
        for repo in repos:
            self.assertTrue(f'/{repo}' in self.text.lower(), f'{repo} has no section in kernel/THIRD_PARTY_LICENSES')

    def test_every_licensed_source_file_is_listed(self):
        files = subprocess.run(['git', 'ls-files', 'kernel'], cwd=ROOT, check=True, capture_output=True,
                               text=True).stdout.split()
        for name in files:
            if name in NOT_SHIPPED or name == 'kernel/THIRD_PARTY_LICENSES':
                continue
            try:
                head = '\n'.join((ROOT / name).read_text(errors='replace').splitlines()[:40])
            except IsADirectoryError:
                continue
            if re.search(r'Copyright \(c\)|Copyright [A-Z]|SPDX-License-Identifier', head):
                self.assertTrue(name in self.text, f'{name} carries its own license: add it to kernel/THIRD_PARTY_LICENSES')

    def test_packaging_copies_the_license_texts(self):
        for script in PACKAGERS:
            self.assertIn('THIRD_PARTY_LICENSES', (ROOT / script).read_text(), f'{script} does not ship the kernel license texts')


if __name__ == '__main__':
    unittest.main()
