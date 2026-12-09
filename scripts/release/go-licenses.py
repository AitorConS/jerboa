#!/usr/bin/env python3
"""Generate or check THIRD_PARTY_LICENSES-go.txt, the license texts of the Go
modules linked into the released jerboa and jerboad binaries.

Usage: go-licenses.py generate | check

The module set is what `go list -deps` reports for each binary on each
platform release.yml builds it for, with the same GOOS, GOARCH and CGO
setting; go.sum pins the module bytes, so the output depends only on go.mod,
go.sum and the Go toolchain's own LICENSE. `check` regenerates the file and
fails when it differs from the committed one, when a linked package has no
license file, or when a license is not one of the permissive licenses below.
"""
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
OUTPUT = 'THIRD_PARTY_LICENSES-go.txt'
MAIN_MODULE = 'github.com/AitorConS/jerboa'

# (binary, GOOS, GOARCH, CGO_ENABLED) for every Go binary a release ships:
# build-release in release.yml (linux and windows, CGO off) and
# scripts/build-macos.sh (darwin, CGO on).
BUILDS = (
    ('jerboa', 'linux', 'amd64', '0'), ('jerboad', 'linux', 'amd64', '0'),
    ('jerboa', 'linux', 'arm64', '0'), ('jerboad', 'linux', 'arm64', '0'),
    ('jerboa', 'windows', 'amd64', '0'), ('jerboad', 'windows', 'amd64', '0'),
    ('jerboa', 'darwin', 'arm64', '1'), ('jerboad', 'darwin', 'arm64', '1'),
)

LICENSE_FILE = re.compile(r'^(licen[cs]e|copying|copyright|unlicense)([._-].*)?$', re.IGNORECASE)
NOTICE_FILE = re.compile(r'^(notice|patents)([._-].*)?$', re.IGNORECASE)

# Licenses that allow redistributing the binaries with their texts attached.
# Each is recognised by phrases of its own text, after lowercasing and
# collapsing whitespace.
PERMISSIVE = {
    'Apache-2.0': (('apache license', 'version 2.0'),),
    'MIT': (('permission is hereby granted, free of charge, to any person obtaining a copy',),),
    'BSD-3-Clause': (('redistribution and use in source and binary forms', 'endorse or promote products'),),
    'BSD-2-Clause': (('redistribution and use in source and binary forms', 'this list of conditions'),),
    'ISC': (('permission to use, copy, modify, and/or distribute this software for any purpose',),
            ('permission to use, copy, modify, and distribute this software for any purpose',)),
    'MPL-2.0': (('mozilla public license', 'version 2.0'),),
    'public-domain': (('dedicated to the public domain',), ('released into the public domain',)),
}
# Licenses whose terms reach the whole binary (or forbid commercial use): a
# module under one of these stops the release until someone decides.
RESTRICTIVE = ('gnu general public license', 'gnu lesser general public license',
               'gnu library general public license', 'gnu affero general public license',
               'server side public license', 'business source license', 'commons clause',
               'noncommercial')
# MPL-2.0 names the GNU licenses as its "Secondary Licenses"; that sentence is
# not a GNU license grant.
MPL_SECONDARY = ('means either the gnu general public license, version 2.0, the gnu lesser general public license, '
                 'version 2.1, the gnu affero general public license, version 3.0, or any later versions of those licenses')


# License files that cover something no binary contains, by module path and
# path inside the module. They are left out of the output; anything else that
# is not recognised stops the check.
NOT_LINKED = {
    ('github.com/opencontainers/go-digest', 'LICENSE.docs'): 'CC-BY-SA-4.0 for the documentation',
    ('modernc.org/memory', 'LICENSE-LOGO'): 'source of the logo image',
}


class LicenseError(Exception):
    pass


def normalize(text):
    return ' '.join(text.lower().split())


def classify(text):
    """Return the license identifiers a text matches, or raise for a restrictive or unknown one."""
    flat = normalize(text)
    found = [name for name, variants in PERMISSIVE.items()
             if any(all(phrase in flat for phrase in variant) for variant in variants)]
    if 'BSD-3-Clause' in found and 'BSD-2-Clause' in found:
        found.remove('BSD-2-Clause')
    restrictive = [term for term in RESTRICTIVE if term in flat.replace(MPL_SECONDARY, '')]
    if restrictive:
        raise LicenseError('restrictive license (' + ', '.join(restrictive) + ')')
    if not found:
        raise LicenseError('license not recognised')
    return found


def go_list(binary, goos, goarch, cgo):
    env = {**os.environ, 'GOOS': goos, 'GOARCH': goarch, 'CGO_ENABLED': cgo, 'GOFLAGS': '-mod=readonly'}
    out = subprocess.run(['go', 'list', '-deps', '-f',
                          '{{if not .Standard}}{{with .Module}}{{with .Replace}}{{.Path}}\t{{.Version}}\t{{.Dir}}'
                          '{{else}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}\t{{end}}{{$.Dir}}{{end}}',
                          './cmd/' + binary], cwd=ROOT, env=env, check=True, capture_output=True, text=True).stdout
    for line in out.splitlines():
        if not line:
            continue
        fields = line.split('\t')
        if len(fields) != 4:
            raise LicenseError(f'package outside any module in the {binary} {goos}/{goarch} build: {line}')
        yield fields


def license_files(module_dir, package_dir):
    """License and notice files in the package's directory and each parent up to the module root."""
    module_dir, here = Path(module_dir), Path(package_dir)
    if here != module_dir and module_dir not in here.parents:
        raise LicenseError(f'{here} is not inside its module {module_dir}')
    found = []
    while True:
        for entry in sorted(here.iterdir()):
            if entry.is_file() and not entry.name.endswith('.go') and \
                    (LICENSE_FILE.match(entry.name) or NOTICE_FILE.match(entry.name)):
                found.append(entry)
        if here == module_dir:
            return found
        here = here.parent


def collect(builds=BUILDS, lister=go_list):
    """Map each linked module to its version, the builds it is in and its license files."""
    modules = {}
    for binary, goos, goarch, cgo in builds:
        for path, version, module_dir, package_dir in lister(binary, goos, goarch, cgo):
            if path == MAIN_MODULE:
                continue
            module = modules.setdefault(path, {'version': version, 'dir': module_dir, 'builds': set(), 'files': set()})
            module['builds'].add(f'{binary} {goos}/{goarch}')
            module['files'].update(license_files(module_dir, package_dir))
    return modules


def render(modules, goroot, builds=BUILDS):
    """Return the file's text; raise LicenseError listing every module that fails."""
    errors = []
    sections = {}  # text -> [(label, kind)]
    rows = []
    every = {f'{b} {o}/{a}' for b, o, a, _ in builds}
    for path in sorted(modules):
        module = modules[path]
        ids = set()
        has_license = False
        for f in sorted(module['files']):
            relative = f.relative_to(module['dir']).as_posix()
            if (path, relative) in NOT_LINKED:
                continue
            text = f.read_text(encoding='utf-8', errors='replace')
            label = f'{path}@{module["version"]}/{relative}'
            kind = 'notice'
            if LICENSE_FILE.match(f.name):
                has_license = True
                try:
                    kind = ' AND '.join(classify(text))
                    ids.add(kind)
                except LicenseError as e:
                    errors.append(f'{label}: {e}')
                    continue
            sections.setdefault(text.strip() + '\n', []).append((label, kind))
        if not has_license:
            errors.append(f'{path}@{module["version"]}: no license file in the linked packages or their parents')
        where = 'all builds' if module['builds'] == every else ', '.join(sorted(module['builds']))
        rows.append(f'{path} {module["version"]}\n    {", ".join(sorted(ids)) or "?"}; {where}')
    if errors:
        raise LicenseError('\n'.join(errors))
    go_license = (Path(goroot) / 'LICENSE').read_text(encoding='utf-8')
    if classify(go_license) != ['BSD-3-Clause']:
        raise LicenseError('the Go toolchain LICENSE is not the BSD-3-Clause text')
    rule = '=' * 80
    out = [
        'Third-party licenses of the jerboa and jerboad binaries',
        '',
        'jerboa and jerboad are written in Go and statically link the Go standard',
        'library and runtime and the Go modules listed below. This file holds their',
        'license texts and notices. It is generated from go.mod and go.sum by',
        'scripts/release/go-licenses.py; do not edit it by hand.',
        '',
        'Builds: ' + ', '.join(f'{b} {o}/{a}' for b, o, a, _ in builds) + '.',
        '',
        'Modules (path, version; license; builds that link it):',
        '',
        *rows,
        '',
        rule,
        'The Go standard library and runtime (https://go.dev), BSD-3-Clause',
        rule,
        go_license.strip(),
        '',
    ]
    for text, labels in sorted(sections.items(), key=lambda item: sorted(item[1])[0]):
        out += [rule, *(f'{label} ({kind})' for label, kind in sorted(labels)), rule, text.rstrip('\n'), '']
    return '\n'.join(out)


def goroot():
    return subprocess.run(['go', 'env', 'GOROOT'], cwd=ROOT, check=True, capture_output=True, text=True).stdout.strip()


def main(argv):
    if argv not in (['generate'], ['check']):
        sys.exit(__doc__)
    try:
        text = render(collect(), goroot())
    except LicenseError as e:
        sys.exit(f'Go module licenses:\n{e}')
    target = ROOT / OUTPUT
    if argv[0] == 'generate':
        target.write_text(text, encoding='utf-8')
        return
    if not target.is_file() or target.read_text(encoding='utf-8') != text:
        sys.exit(f'{OUTPUT} does not match go.mod/go.sum: run python3 scripts/release/go-licenses.py generate '
                 'and commit the result')


if __name__ == '__main__':
    main(sys.argv[1:])
