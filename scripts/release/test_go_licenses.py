"""THIRD_PARTY_LICENSES-go.txt covers the Go modules of every released binary and ships with them.

The regenerate-and-compare check (go-licenses.py check) needs the module
cache, so it runs in validate.yml's tidy-check job; these tests run offline.
"""
import importlib.util
import re
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
spec = importlib.util.spec_from_file_location('go_licenses', HERE / 'go-licenses.py')
g = importlib.util.module_from_spec(spec)
spec.loader.exec_module(g)

APACHE = 'Apache License\nVersion 2.0, January 2004\nhttp://www.apache.org/licenses/\n'
MIT = ('Copyright (c) 2020 Someone\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\n'
       'of this software ...\n')
BSD3 = ('Copyright (c) 2009 The Authors.\n\nRedistribution and use in source and binary forms, with or without\n'
        'modification, are permitted provided that the following conditions are met:\n'
        '   * Redistributions of source code must retain the above copyright notice, this list of conditions\n'
        '   * Neither the name of the authors may be used to endorse or promote products derived from this software\n')
GPL = 'GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n'
MPL = ('Mozilla Public License Version 2.0\n1.12. "Secondary License"\n    means either the GNU General Public License, '
       'Version 2.0, the GNU Lesser\n    General Public License, Version 2.1, the GNU Affero General Public\n'
       '    License, Version 3.0, or any later versions of those licenses.\n')

# Every packager of jerboa or jerboad must copy the file next to them: the
# copy itself, on an uncommented line of its own.
PACKAGERS = {
    'distro/build.sh': r'^cp "\$\{root\}/LICENSE" "\$\{root\}/NOTICE" "\$\{root\}/THIRD_PARTY_LICENSES-go\.txt" "\$\{ctx\}/"$',
    'distro/Dockerfile': r'^COPY LICENSE NOTICE THIRD_PARTY_LICENSES-go\.txt /usr/local/share/doc/jerboa/$',
    'scripts/package-macos-distribution.py': r'^    for name in \("LICENSE", "NOTICE", "THIRD_PARTY_LICENSES-go\.txt"\):$',
    '.github/workflows/release.yml':
        r'^ +node scripts/stage-candidate\.mjs \.\./cli/manifest\.json \.\./cli/jerboa-windows-amd64\.exe "\$VERSION" \.\.$',
    '.github/workflows/validate.yml': r'^ +run: python3 scripts/release/go-licenses\.py check$',
}


class ClassifyTests(unittest.TestCase):
    def test_permissive_licenses_are_recognised(self):
        self.assertEqual(g.classify(APACHE), ['Apache-2.0'])
        self.assertEqual(g.classify(MIT), ['MIT'])
        self.assertEqual(g.classify(BSD3), ['BSD-3-Clause'])
        self.assertEqual(g.classify(BSD3.replace('endorse or promote products', '')), ['BSD-2-Clause'])
        # A BSD-3 wording without "this list of conditions" is still BSD-3.
        self.assertEqual(g.classify(BSD3.replace('this list of conditions', 'these conditions')), ['BSD-3-Clause'])
        self.assertEqual(g.classify(MPL), ['MPL-2.0'])

    def test_restrictive_and_unknown_licenses_fail(self):
        with self.assertRaisesRegex(g.LicenseError, 'restrictive'):
            g.classify(GPL)
        # A GNU license next to a permissive one is still flagged.
        with self.assertRaisesRegex(g.LicenseError, 'restrictive'):
            g.classify(MIT + GPL)
        with self.assertRaisesRegex(g.LicenseError, 'restrictive'):
            g.classify(MPL + GPL)
        with self.assertRaisesRegex(g.LicenseError, 'not recognised'):
            g.classify('All rights reserved.\n')


class RenderTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.goroot = self.root / 'goroot'
        self.goroot.mkdir()
        (self.goroot / 'LICENSE').write_text(BSD3)

    def module(self, name, files, packages=('',)):
        module_dir = self.root / 'mod' / name
        for package in packages:
            (module_dir / package).mkdir(parents=True, exist_ok=True)
        for relative, text in files.items():
            (module_dir / relative).parent.mkdir(parents=True, exist_ok=True)
            (module_dir / relative).write_text(text)
        return [(name, 'v1.0.0', str(module_dir), str(module_dir / package)) for package in packages]

    def render(self, listing, builds=(('jerboa', 'linux', 'amd64', '0'),)):
        def lister(binary, goos, goarch, cgo):
            return listing.get((binary, goos), [])
        return g.render(g.collect(builds, lister), self.goroot, builds)

    def test_output_lists_modules_texts_and_builds(self):
        builds = (('jerboa', 'linux', 'amd64', '0'), ('jerboad', 'linux', 'amd64', '0'))
        a = self.module('example.com/a', {'LICENSE': APACHE, 'NOTICE': 'A notice\n'})
        b = self.module('example.com/b', {'LICENSE': MIT, 'sub/LICENSE': BSD3, 'license.go': 'package b\n'},
                        packages=('', 'sub'))
        main = [(g.MAIN_MODULE, '', str(self.root), str(self.root))]
        text = self.render({('jerboa', 'linux'): a + b + main, ('jerboad', 'linux'): a}, builds)
        self.assertIn('example.com/a v1.0.0\n    Apache-2.0; all builds\n', text)
        self.assertIn('example.com/b v1.0.0\n    BSD-3-Clause, MIT; jerboa linux/amd64\n', text)
        self.assertIn('example.com/a@v1.0.0/NOTICE (notice)\n', text)
        self.assertIn('example.com/b@v1.0.0/sub/LICENSE (BSD-3-Clause)\n', text)
        self.assertNotIn('license.go', text)
        self.assertNotIn(g.MAIN_MODULE + ' ', text)
        self.assertIn('The Go standard library and runtime', text)
        # Identical texts are written once, under every module that has them.
        c = self.module('example.com/c', {'LICENSE': APACHE})
        text = self.render({('jerboa', 'linux'): a + c})
        self.assertEqual(text.count('Version 2.0, January 2004'), 1)
        self.assertIn('example.com/a@v1.0.0/LICENSE (Apache-2.0)\nexample.com/c@v1.0.0/LICENSE (Apache-2.0)\n', text)

    def test_output_is_deterministic(self):
        a = self.module('example.com/a', {'LICENSE': APACHE})
        b = self.module('example.com/b', {'LICENSE': MIT})
        self.assertEqual(self.render({('jerboa', 'linux'): a + b}), self.render({('jerboa', 'linux'): b + a}))

    def test_license_of_a_parent_directory_counts_but_not_of_a_sibling(self):
        nested = self.module('example.com/n', {'LICENSE': MIT, 'other/LICENSE': GPL}, packages=('pkg/deep', 'other'))
        text = self.render({('jerboa', 'linux'): nested[:1]})
        self.assertIn('example.com/n@v1.0.0/LICENSE (MIT)', text)

    def test_module_without_a_license_fails(self):
        bare = self.module('example.com/bare', {'README': 'no license\n'})
        with self.assertRaisesRegex(g.LicenseError, 'example.com/bare@v1.0.0: no license file'):
            self.render({('jerboa', 'linux'): bare})
        notice_only = self.module('example.com/notice', {'NOTICE': 'a notice\n'})
        with self.assertRaisesRegex(g.LicenseError, 'example.com/notice@v1.0.0: no license file'):
            self.render({('jerboa', 'linux'): notice_only})

    def test_restrictive_license_fails_and_names_the_file(self):
        gpl = self.module('example.com/gpl', {'COPYING': GPL})
        with self.assertRaisesRegex(g.LicenseError, r'example.com/gpl@v1.0.0/COPYING: restrictive'):
            self.render({('jerboa', 'linux'): gpl})

    def test_only_listed_non_code_files_are_skipped(self):
        path, relative = sorted(g.NOT_LINKED)[0]
        skipped = self.module(path, {'LICENSE': MIT, relative: 'logo or docs terms\n'})
        self.assertNotIn(relative, self.render({('jerboa', 'linux'): skipped}))
        other = self.module('example.com/other', {'LICENSE': MIT, relative: 'logo or docs terms\n'})
        with self.assertRaisesRegex(g.LicenseError, 'not recognised'):
            self.render({('jerboa', 'linux'): other})

    def test_package_outside_its_module_fails(self):
        module_dir = self.root / 'mod' / 'x'
        module_dir.mkdir(parents=True)
        with self.assertRaisesRegex(g.LicenseError, 'not inside its module'):
            g.license_files(module_dir, self.root)


class ShippedTests(unittest.TestCase):
    def test_builds_match_the_release_builds(self):
        release = (ROOT / '.github/workflows/release.yml').read_text()
        matrix = set(re.findall(r'- goos: (\w+)\n {10}goarch: (\w+)', release))
        self.assertEqual(matrix, {('linux', 'amd64'), ('linux', 'arm64'), ('windows', 'amd64')})
        self.assertIn("if: matrix.goos == 'linux'", release.split('- name: Build jerboad', 1)[1].split('\n', 2)[1])
        self.assertIn('CGO_ENABLED: 0', release.split('- name: Build jerboa\n', 1)[1].split('run:', 1)[0])
        macos = (ROOT / 'scripts/build-macos.sh').read_text()
        for binary in ('jerboa', 'jerboad'):
            self.assertIn('CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build', macos)
            self.assertIn(f'./cmd/{binary}\n', macos)
        expected = {(b, o, a, '0') for o, a in matrix for b in ('jerboa', 'jerboad') if o == 'linux' or b == 'jerboa'}
        expected |= {('jerboa', 'darwin', 'arm64', '1'), ('jerboad', 'darwin', 'arm64', '1')}
        self.assertEqual(set(g.BUILDS), expected)

    def test_committed_file_is_a_generated_one(self):
        text = (ROOT / g.OUTPUT).read_text()
        self.assertTrue(text.startswith('Third-party licenses of the jerboa and jerboad binaries\n'))
        for module in ('google.golang.org/grpc', 'go.opentelemetry.io/otel', 'github.com/sigstore/sigstore-go',
                       'gvisor.dev/gvisor'):
            self.assertRegex(text, re.compile('^' + re.escape(module) + ' v', re.MULTILINE))

    def test_packaging_ships_the_file(self):
        for script, line in PACKAGERS.items():
            text = (ROOT / script).read_text().replace('\r\n', '\n')
            self.assertRegex(text, re.compile(line, re.MULTILINE), f'{script} does not ship {g.OUTPUT}')

    def test_notice_points_to_the_file(self):
        self.assertIn(g.OUTPUT, (ROOT / 'NOTICE').read_text())


if __name__ == '__main__':
    unittest.main()
