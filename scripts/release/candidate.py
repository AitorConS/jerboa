#!/usr/bin/env python3
"""Release protocol: build immutable candidates; promote the SAME verified bytes.

No command other than promote writes public release artifacts or channel pointers.
The promotion workflow serializes writers. Existing immutable keys must match exactly.
"""
import argparse
import base64
import datetime
import hashlib
import importlib.util
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import tempfile
import tarfile
from urllib.parse import urlparse

BASE = 'https://releases.jerboa.dev'
KERNEL_FILES = {'mkfs': 'mkfs-linux-amd64', 'dump': 'dump-linux-amd64',
                'boot.img': 'boot.img', 'kernel.img': 'kernel.img',
                'kernel-fc.img': 'kernel-fc.img'}

# License texts the WSL rootfs must carry next to what it redistributes
# (distro/build.sh, distro/Dockerfile): the kernel's third-party code (lwIP,
# ACPICA and others), jerboa's own license and those of the Go modules in
# jerboad, Firecracker's, and the Ubuntu packages' copyright files, of which
# base-files stands for all of them since the same cleanup step keeps or
# deletes every one.
ROOTFS_LICENSES = ('root/.jerboa/tools/THIRD_PARTY_LICENSES',
                   'usr/local/share/doc/jerboa/LICENSE', 'usr/local/share/doc/jerboa/NOTICE',
                   'usr/local/share/doc/jerboa/THIRD_PARTY_LICENSES-go.txt',
                   'usr/local/share/doc/firecracker/LICENSE', 'usr/local/share/doc/firecracker/NOTICE',
                   'usr/local/share/doc/firecracker/THIRD-PARTY',
                   'usr/share/doc/base-files/copyright')

# jerboa's license, notice, the license texts of the Go modules linked into
# jerboa and jerboad and those of the kernel's third-party code, published from
# the checkout at releases/<version>/<same path> beside the installer. The
# Linux binaries and kernel files are downloaded one file at a time through the
# signed manifest, which released clients parse strictly, so the texts are
# signed through the inventory like the installer and the notes: install.sh
# installs the first three in /usr/local/share/doc/jerboa, and the CLI puts the
# kernel's next to the kernel files it downloads (internal/tools). A release
# that reuses a published kernel (kernel_source: stable) ships the kernel texts
# of this checkout, which name every vendored dependency the kernel can have
# (test_third_party_licenses.py).
RELEASE_LICENSES = ('LICENSE', 'NOTICE', 'THIRD_PARTY_LICENSES-go.txt', 'kernel/THIRD_PARTY_LICENSES')

# Host tools published beside each newly built kernel, so a client can run the
# mkfs of the exact toolset an image recipe names. linux-amd64 is the kernel
# component's own mkfs; the others come from their native build jobs.
TOOLSET_MKFS = {'linux-arm64': Path('mkfs-linux-arm64') / 'mkfs',
                'darwin-arm64': Path('mkfs-darwin-arm64') / 'mkfs'}

# Candidates are signed for their own channel. No client fetches it, and the
# Go client and install.sh refuse a manifest whose channel is not the one they
# asked for, so an assembled but unpromoted (or rejected) candidate is never
# accepted as stable. promote() signs the stable manifest once its checks pass.
CANDIDATE_CHANNEL = 'candidate'
STABLE_CHANNEL = 'stable'

# Generation of the release pipeline, recorded in every inventory. Promotion
# refuses a candidate of another generation, so a candidate assembled before a
# pipeline change is rebuilt, never promoted by mistake. Bump it whenever
# promotion needs something older candidates do not have; test_kernel_candidate
# pins the inventory's fields to this number and fails when one changes
# without a bump.
PIPELINE = 2
REBUILD = ('rebuild the candidate: dispatch "Build release candidate" again on main, '
           'repeat the native Mac validation on the new run and promote that run')

# The stable-manifest floor compiled into every released jerboa and jerboad
# (release.MinStableGenerated): lock() takes it from the live stable manifest
# and every release build sets it with this linker flag.
FLOOR_SOURCE = Path('internal/release/freshness.go')
FLOOR_FLAG = '-X github.com/AitorConS/jerboa/internal/release.MinStableGenerated='
RUNTIME_REPOSITORY = 'AitorConS/Spark'
CHANGELOG_SCRIPT = Path(__file__).with_name('changelog.py')

REQUIRED = {'cli': {'windows-amd64', 'linux-amd64', 'linux-arm64', 'darwin-arm64'},
            'daemon': {'linux-amd64', 'darwin-arm64'},
            'desktop': {'windows-amd64', 'darwin-arm64'}}


def run(*args, **kwargs):
    return subprocess.check_output([str(a) for a in args], **kwargs)


def built_binary_env():
    """Environment for running a downloaded release binary.

    assemble runs in the step that holds the signing seed; the binaries it
    executes to check their version do not need it, or any other credential."""
    return {k: v for k, v in os.environ.items()
            if k != 'JERBOA_MINISIGN_SEED' and not re.search(r'TOKEN|SECRET|PASSWORD|_KEY$', k)}


def write_json(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + '\n')


def version(value):
    if not re.fullmatch(r'v\d+\.\d+\.\d+', value):
        raise ValueError('Expected stable version vMAJOR.MINOR.PATCH')
    return value


def version_tuple(value):
    return tuple(map(int, version(value)[1:].split('.')))


def sha(value):
    if not re.fullmatch(r'[0-9a-f]{40}', value):
        raise ValueError('Source revisions must be complete commit SHAs')
    return value


def safe_path(value):
    p = PurePosixPath(value)
    if p.is_absolute() or '..' in p.parts or '\\' in value or not value or str(p) != value:
        raise ValueError(f'Unsafe artifact path: {value}')
    return value


def digest(path):
    h = hashlib.sha256()
    with Path(path).open('rb') as f:
        while b := f.read(1024 * 1024):
            h.update(b)
    return {'sha256': h.hexdigest(), 'size': Path(path).stat().st_size}


def download(url, path):
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    run('curl', '--fail', '--silent', '--show-error', '--location', '--retry', '3',
        '--max-time', '240', '--output', path, url)


def build_verifier():
    if not Path('bin/jerboa-verify').exists():
        run('go', 'build', '-o', 'bin/jerboa-verify', './cmd/jerboa-verify')


def verify_signature(path):
    build_verifier()
    run('bin/jerboa-verify', path)


def sign(path, comment):
    run('bin/jerboa-sign', '-in', path, '-key-id', os.environ['KEY_ID'], '-comment', comment)
    verify_signature(path)


def notes_key(v):
    return f'releases/{v}/notes.md'


def release_notes(v, changelog='CHANGELOG.md'):
    """The release notes of a version: its CHANGELOG.md section.

    A version nobody wrote an entry for is not released. The entry is made at
    release time by prepare-release.py, which names the Unreleased section
    after the version; the notes travel in the signed candidate."""
    n = version(v)[1:]
    spec = importlib.util.spec_from_file_location('changelog', CHANGELOG_SCRIPT)
    module = importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
    try:
        return module.extract(Path(changelog).read_text(encoding='utf-8'), n)
    except (OSError, module.ChangelogError) as e:
        raise ValueError(
            f'{changelog} has no usable entry for {n} ({e}). Run `python3 scripts/release/prepare-release.py {n}`, '
            'which names the Unreleased section after the version and writes VERSION.md, merge that pull request '
            'and build the candidate again') from e


def timestamp(value):
    if not isinstance(value, str) or not re.fullmatch(r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ', value):
        raise ValueError(f'Expected a UTC time like 2026-01-31T12:00:00Z, got {value!r}')
    return value


def live_stable(directory):
    """Download the live stable manifest, verify it and return it."""
    path = Path(directory) / 'stable.json'
    download(BASE + '/channels/stable.json', path)
    download(BASE + '/channels/stable.json.minisig', str(path) + '.minisig')
    verify_signature(path)
    manifest = json.loads(path.read_text())
    if manifest.get('channel') != STABLE_CHANNEL:
        raise ValueError('Published manifest is not signed for the stable channel')
    return manifest


def committed_floor():
    found = re.findall(r'(?m)^var MinStableGenerated = "([^"]*)"$', FLOOR_SOURCE.read_text())
    if len(found) != 1:
        raise ValueError(f'{FLOOR_SOURCE} has no MinStableGenerated declaration to read')
    return timestamp(found[0])


def stable_floor(manifest):
    """The floor this candidate's binaries are built with: the live manifest's time.

    A released client then refuses every stable manifest older than the one
    that was live when its release was built, with no state of its own. The
    value committed in the source is only the fallback of builds from source;
    it must never be later, or those builds would refuse the live manifest."""
    floor = timestamp(manifest.get('generated'))
    committed = committed_floor()
    if committed > floor:
        raise ValueError(
            f'MinStableGenerated in {FLOOR_SOURCE} is {committed}, later than the live stable manifest ({floor}): '
            f'a jerboa built from this source refuses the stable channel. Set it to {floor} or earlier '
            '(the engine commit time of a promoted release) in a pull request, merge it and build the candidate again')
    return floor


def dependabot_update(run):
    """Dependabot's version-update jobs report on whatever commit main points at
    when they run. They check dependency manifests for updates, not the
    commit, so their result says nothing about whether it passed."""
    return run.get('name') == 'Dependabot' and (run.get('app') or {}).get('slug') == 'github-actions'


def check_runtime(revision):
    """The hypervisor commit must be on its repository's main with green checks."""
    compare = api(f'repos/{RUNTIME_REPOSITORY}/compare/{revision}...main')
    if compare.get('status') not in ('identical', 'ahead'):
        raise ValueError(f'runtime_sha {revision} is not on the main branch of {RUNTIME_REPOSITORY}; '
                         'use a commit of main (gh api repos/' + RUNTIME_REPOSITORY + '/commits/main --jq .sha)')
    runs = [r for r in api(f'repos/{RUNTIME_REPOSITORY}/commits/{revision}/check-runs?per_page=100').get('check_runs', [])
            if not dependabot_update(r)]
    bad = sorted({f'{r.get("name")}: {r.get("conclusion") or r.get("status")}' for r in runs
                  if r.get('status') != 'completed' or r.get('conclusion') not in ('success', 'skipped', 'neutral')})
    if bad or not any(r.get('conclusion') == 'success' for r in runs):
        raise ValueError(f'runtime_sha {revision} has not passed the checks of {RUNTIME_REPOSITORY} '
                         f'({", ".join(bad) or "no successful check run"}); wait for them, or choose a commit of main that passed')


def lock():
    v = version(os.environ['VERSION'])
    if v != 'v' + Path('VERSION.md').read_text().strip():
        raise ValueError('Candidate version must match VERSION.md')
    kernel_source = os.environ['KERNEL_SOURCE']
    if kernel_source not in ('build', 'stable'):
        raise ValueError('Kernel source must be build or stable')
    kernel_version = version(os.environ['KERNEL_VERSION'])
    if kernel_source == 'build' and kernel_version != 'v' + Path('kernel/VERSION').read_text().strip():
        raise ValueError('Built kernel version must match kernel/VERSION')
    value = {'kernel_source': kernel_source, 'version': v, 'engine_sha': sha(os.environ['GITHUB_SHA']),
             'desktop_sha': sha(os.environ['DESKTOP_SHA']),
             'runtime_sha': sha(os.environ['RUNTIME_SHA']),
             'kernel_version': version(os.environ['KERNEL_VERSION']),
             'run_id': os.environ['GITHUB_RUN_ID'], 'repository': os.environ['GITHUB_REPOSITORY'],
             'toolchains': {'go': '1.27.4', 'node': '22', 'rust': '1.97.0'}}
    release_notes(v)
    check_runtime(value['runtime_sha'])
    with tempfile.TemporaryDirectory() as tmp:
        stable = live_stable(tmp)
    value['min_stable_generated'] = stable_floor(stable)
    # What kernel-stage compares a newly built kernel with, before anything
    # is built on top of it.
    published = stable['components']['kernel']
    value['stable_kernel'] = {'version': version(published['version']),
                              'files': {KERNEL_FILES[name]: {'sha256': f['sha256'], 'size': f['size']}
                                        for name, f in published['files'].items() if name in KERNEL_FILES}}
    live = stable['components']['cli']['version']
    if version_tuple(live) >= version_tuple(v):
        print(f'::warning::{v} is not newer than the published {live}: this candidate cannot be promoted. '
              'Raise VERSION.md first if it is meant for users.')
    write_json('release-lock.json', value)
    with open(os.environ['GITHUB_OUTPUT'], 'a') as out:
        for k in ['version', 'desktop_sha', 'runtime_sha', 'kernel_version', 'kernel_source', 'min_stable_generated']:
            out.write(f'{k}={value[k]}\n')


def cli(args):
    # This manifest is authenticated by the same GitHub run's artifact boundary.
    # Production manifests are additionally signed during assembly.
    write_json(args.out, {'version': version(args.version), 'file': Path(args.file).name,
                         **digest(args.file)})


def assert_manifest(manifest, expected):
    version(expected)
    components = manifest['components']
    for name in ['cli', 'daemon', 'desktop', 'distro']:
        if components[name]['version'] != expected:
            raise ValueError(f'Version mismatch: {name}')
    for name, platforms in REQUIRED.items():
        if not platforms <= set(components[name].get('platforms', {})):
            raise ValueError(f'Missing required platforms: {name}')
    if components['distro']['kernel'] != components['kernel']['version']:
        raise ValueError('Kernel compatibility mismatch')
    for asset in assets(manifest):
        if not asset['url'].startswith(BASE + '/') or not re.fullmatch('[0-9a-f]{64}', asset['sha256']) or asset['size'] <= 0:
            raise ValueError('Malformed release asset')
        safe_path(asset['url'][len(BASE)+1:])


def assets(manifest):
    for component in manifest['components'].values():
        yield from (component.get('platforms') or component.get('files') or {'file': component}).values()


# CLI and daemon binaries are also published zstd-compressed at <url>.zst
# (about a third of the size). The manifest is unchanged, because released
# clients reject unknown manifest fields: a client derives the URL, and checks
# the decompressed binary against the manifest's SHA-256 and size. The .zst
# files are in the signed inventory and uploaded with every other asset.
ZSTD_SUFFIX = '.zst'


def zstd_variant(source, target):
    target = Path(target)
    target.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(['zstd', '-19', '-q', '-f', str(source), '-o', str(target)], check=True)
    return target


def verify_zstd_variants(manifest, payload):
    for name in ['cli', 'daemon']:
        for asset in manifest['components'][name]['platforms'].values():
            packed = payload / (asset['url'][len(BASE)+1:] + ZSTD_SUFFIX)
            if not packed.is_file():
                raise ValueError('Missing zstd variant: ' + packed.name)
            data = subprocess.run(['zstd', '-dc', str(packed)], check=True, capture_output=True).stdout
            if {'sha256': hashlib.sha256(data).hexdigest(), 'size': len(data)} != {'sha256': asset['sha256'], 'size': asset['size']}:
                raise ValueError('zstd variant differs from its binary: ' + packed.name)


def verify_floor_embedded(manifest, payload, floor):
    """Every released jerboa and jerboad must carry the candidate's stable floor.

    Binaries of other platforms cannot be run here; the linker stores the -X
    value as it is, so its bytes are looked for instead."""
    needle = timestamp(floor).encode()
    for name in ['cli', 'daemon']:
        for platform, asset in sorted(manifest['components'][name]['platforms'].items()):
            if needle not in (payload / asset['url'][len(BASE)+1:]).read_bytes():
                raise ValueError(f'{name} {platform} was not built with the stable floor {floor}: its build must pass '
                                 f'-ldflags "{FLOOR_FLAG}{floor}" (see build-release and build-macos in release.yml)')
    if manifest['generated'] < floor:
        raise ValueError(f'Candidate manifest ({manifest["generated"]}) is older than its own stable floor ({floor})')


def check_published_kernel(spec, record):
    """Fail before boot tests and packaging when a built kernel cannot be promoted."""
    published = spec.get('stable_kernel')
    if not published:
        return
    if version_tuple(published['version']) > version_tuple(spec['kernel_version']):
        raise ValueError(f'Kernel {spec["kernel_version"]} is older than the published {published["version"]}; '
                         'raise kernel/VERSION above it')
    if published['version'] == spec['kernel_version'] and published['files'] != record['files']:
        raise ValueError(f'Kernel {spec["kernel_version"]} is already published with different bytes: raise kernel/VERSION '
                         'to a new version in a pull request and pass it as kernel_version, or choose kernel_source: stable '
                         'to reuse the published kernel')


def verify_linux_versions(manifest, payload, expected):
    # This job runs on Linux amd64. Check actual release binary contents, not
    # just filenames/metadata, including the daemon embedded in the WSL rootfs.
    for name in ['cli', 'daemon']:
        asset = manifest['components'][name]['platforms']['linux-amd64']
        binary = payload / asset['url'][len(BASE)+1:]
        binary.chmod(0o755)
        output = run(binary.resolve(), '--version', text=True, env=built_binary_env())
        if expected not in output.split():
            raise ValueError('Binary version mismatch: ' + output)
    distro = manifest['components']['distro']['url'][len(BASE)+1:]
    with tarfile.open(payload/distro) as archive, tempfile.TemporaryDirectory() as tmp:
        for name, asset in manifest['components']['kernel']['files'].items():
            path = 'root/.jerboa/tools/' + name
            entries = [m for m in archive.getmembers() if m.name.removeprefix('./') == path]
            if len(entries) != 1 or not entries[0].isfile():
                raise ValueError('Distro kernel tool missing or non-regular: ' + name)
            target = Path(tmp) / name
            with archive.extractfile(entries[0]) as source, target.open('wb') as dest:
                shutil.copyfileobj(source, dest)
            if digest(target) != {'sha256': asset['sha256'], 'size': asset['size']}:
                raise ValueError('Distro kernel differs from tested toolset: ' + name)
        for path in ROOTFS_LICENSES:
            licenses = [m for m in archive.getmembers() if m.name.removeprefix('./') == path]
            if len(licenses) != 1 or not licenses[0].isfile() or licenses[0].size == 0:
                raise ValueError('Distro license texts missing: ' + path)
        members = [m for m in archive.getmembers() if m.name.lstrip('./') == 'usr/local/bin/jerboad']
        if len(members) != 1 or not members[0].isfile():
            raise ValueError('Distro daemon missing, duplicated or non-regular')
        binary=Path(tmp)/'jerboad'
        with archive.extractfile(members[0]) as source:
            binary.write_bytes(source.read())
        binary.chmod(0o755)
        output=run(binary,'--version',text=True,env=built_binary_env())
        if expected not in output.split():
            raise ValueError('Distro binary version mismatch: ' + output)


def host_binary_platform(path):
    """Return '<os>-<arch>' from an ELF or Mach-O header, or None."""
    head = Path(path).read_bytes()[:20]
    if head[:4] == b'\x7fELF' and len(head) >= 20:
        machine = int.from_bytes(head[18:20], 'little')
        return {62: 'linux-amd64', 183: 'linux-arm64'}.get(machine)
    if head[:4] == b'\xcf\xfa\xed\xfe' and len(head) >= 8:
        cpu = int.from_bytes(head[4:8], 'little')
        return {0x0100000c: 'darwin-arm64', 0x01000007: 'darwin-amd64'}.get(cpu)
    return None


def stage_toolset(stage, kernel_component, payload, kernel_version):
    """Publish mkfs for every host and the signed toolset document listing them."""
    mkfs = {'linux-amd64': kernel_component['files']['mkfs']}
    for platform, source in TOOLSET_MKFS.items():
        if host_binary_platform(source) != platform:
            raise ValueError(f'mkfs for {platform} is not a {platform} binary')
        mkfs[platform] = stage(source, f'kernel/{kernel_version}/mkfs-{platform}')
    doc = payload / 'kernel' / kernel_version / 'toolset.json'
    write_json(doc, {'version': kernel_version, 'mkfs': mkfs})
    sign(doc, f'toolset:{kernel_version}')
    return doc


def verify_kernel_evidence(record, boot, spec):
    for key in ('engine_sha', 'run_id', 'kernel_version', 'kernel_source'):
        if record[key] != spec[key]:
            raise ValueError('Kernel provenance mismatch: ' + key)
    if record['kernel_source'] not in ('build', 'stable'):
        raise ValueError('Unknown kernel source')
    version(record['kernel_version']); sha(record['engine_sha'])
    if set(record['files']) != set(KERNEL_FILES.values()):
        raise ValueError('Incomplete kernel toolset')
    if boot is not None:
        if boot.get('toolset') != record or boot.get('checks') != {'qemu': 'pass', 'firecracker': 'pass'}:
            raise ValueError('Kernel boot evidence does not match toolset')


def verify_kernel_toolset(directory, spec, require_boot=False):
    directory = Path(directory)
    record = json.loads((directory / 'toolset.json').read_text())
    boot = json.loads((directory / 'boot-validation.json').read_text()) if require_boot else None
    verify_kernel_evidence(record, boot, spec)
    for filename, expected in record['files'].items():
        file = directory / filename
        if file.is_symlink() or not file.is_file() or digest(file) != expected:
            raise ValueError('Kernel toolset bytes changed: ' + filename)
        if expected['size'] <= 0:
            raise ValueError('Empty kernel artifact: ' + filename)
    return record, boot


def verify_selected_kernel(validated='kernel-candidate', selected='kernel-selected'):
    """The boot-validated toolset must be the selected one, byte for byte.

    kernel-stage selects the toolset on a GitHub-hosted runner; kernel-test
    boots it on the self-hosted KVM runner and uploads it again with its boot
    report. Only that report may differ: everything else is taken from the
    selected upload, so the KVM runner cannot change what gets released."""
    validated, selected = Path(validated), Path(selected)
    def files(root):
        out = {}
        for p in sorted(root.rglob('*')):
            if p.is_symlink() or not (p.is_file() or p.is_dir()):
                raise ValueError('Unexpected kernel artifact entry: ' + str(p))
            if p.is_file():
                out[p.relative_to(root).as_posix()] = digest(p)
        return out
    want, got = files(selected), files(validated)
    if not want or 'boot-validation.json' in want:
        raise ValueError('Selected kernel toolset is incomplete')
    report = got.pop('boot-validation.json', None)
    if report is None or got != want:
        raise ValueError('Boot-validated kernel differs from the selected toolset')


def selected():
    verify_selected_kernel()


def kernel():
    """Stage the selected toolset once; boot validation and assembly reuse it."""
    spec = json.loads(Path('release-lock.json').read_text())
    root = Path('kernel-candidate'); root.mkdir(exist_ok=False)
    source = spec['kernel_source']
    provenance = {}
    if source == 'build':
        if spec['kernel_version'] != 'v' + Path('kernel/VERSION').read_text().strip():
            raise ValueError('Built kernel version must match kernel/VERSION')
        output = Path('kernel/output')
        paths = {'mkfs-linux-amd64': output / 'tools/bin/mkfs',
                 'dump-linux-amd64': output / 'tools/bin/dump',
                 'boot.img': output / 'platform/pc/boot/boot.img',
                 'kernel.img': output / 'platform/pc/bin/kernel.img'}
        for filename, path in paths.items():
            shutil.copyfile(path, root / filename)
        run('strip', '-g', output / 'platform/pc/bin/kernel.elf', '-o', root / 'kernel-fc.img')
    elif source == 'stable':
        # Reuse is explicit and still needs boot checks. Never silently replace
        # a requested build with the currently published kernel.
        manifest = root / 'source-manifest.json'
        download(BASE + '/channels/stable.json', manifest)
        download(BASE + '/channels/stable.json.minisig', str(manifest) + '.minisig')
        verify_signature(manifest)
        published = json.loads(manifest.read_text())
        if published.get('channel') != STABLE_CHANNEL:
            raise ValueError('Published manifest is not signed for the stable channel')
        component = published['components']['kernel']
        if component['version'] != spec['kernel_version'] or set(component['files']) != set(KERNEL_FILES):
            raise ValueError('Published kernel does not match requested toolset')
        provenance = {'stable_manifest': digest(manifest)}
        for name, filename in KERNEL_FILES.items():
            asset = component['files'][name]
            if asset['url'] != f'{BASE}/kernel/{spec["kernel_version"]}/{filename}':
                raise ValueError('Kernel URL outside selected version')
            download(asset['url'], root / filename)
            if digest(root / filename) != {'sha256': asset['sha256'], 'size': asset['size']}:
                raise ValueError('Published kernel checksum mismatch')
    else:
        raise ValueError('Unknown kernel source')
    for filename in ('mkfs-linux-amd64', 'dump-linux-amd64'):
        (root / filename).chmod(0o755)
    record = {key: spec[key] for key in ('engine_sha', 'run_id', 'kernel_version', 'kernel_source')}
    record.update(provenance)
    record['files'] = {filename: digest(root / filename) for filename in KERNEL_FILES.values()}
    write_json(root / 'toolset.json', record)
    verify_kernel_toolset(root, spec)
    if source == 'build':
        check_published_kernel(spec, record)


# The Mac app's guest boot files for explicitly emulated linux/amd64 images:
# the candidate's own selected x86 toolset, never whatever stable serves.
X86_TOOLS = ('boot.img', 'kernel.img')


def x86_tools_record(kernel_record):
    return {'version': kernel_record['kernel_version'],
            'files': {name: kernel_record['files'][name] for name in X86_TOOLS}}


def check_x86_tools(directory, expected):
    directory = Path(directory)
    names = {p.name for p in directory.iterdir()} if directory.is_dir() else set()
    if names != {*X86_TOOLS, 'kernel-version.txt'}:
        raise ValueError(f'Unexpected x86 guest tools in {directory}: {sorted(names)}')
    if (directory / 'kernel-version.txt').read_text() != expected['version'] + '\n':
        raise ValueError('x86 guest kernel version differs from the candidate')
    for name, want in expected['files'].items():
        file = directory / name
        if file.is_symlink() or not file.is_file() or digest(file) != want:
            raise ValueError('x86 guest file differs from the candidate toolset: ' + name)


def x86(args):
    """Stage (or, with --check, re-check) the Mac x86 guest boot files in --out."""
    spec = json.loads(Path('release-lock.json').read_text())
    record, _ = verify_kernel_toolset('kernel-selected', spec)
    expected = x86_tools_record(record)
    dest = Path(args.out)
    if not args.check:
        dest.mkdir(parents=True, exist_ok=False)
        for name in X86_TOOLS:
            shutil.copyfile(Path('kernel-selected') / name, dest / name)
        (dest / 'kernel-version.txt').write_text(expected['version'] + '\n')
    check_x86_tools(dest, expected)
    print('x86 guest tools match candidate kernel', expected['version'], 'in', dest)


def assemble():
    spec = json.loads(Path('release-lock.json').read_text())
    v = version(spec['version']); n = v[1:]
    root = Path('candidate'); root.mkdir(exist_ok=True)
    payload = root / 'payload'
    # Clients refuse a manifest generated before one they already accepted, so
    # an older signed manifest cannot be replayed to them.
    manifest = {'channel': CANDIDATE_CHANNEL, 'generated': generated_now(), 'components': {}}
    components = manifest['components']
    def stage(source, key):
        key = safe_path(key); target = payload / key
        target.parent.mkdir(parents=True, exist_ok=True); shutil.copyfile(source, target)
        return {'url': BASE + '/' + key, **digest(target)}
    verify_selected_kernel()
    kernel_record, kernel_boot = verify_kernel_toolset('kernel-candidate', spec, require_boot=True)
    components['kernel'] = {'version': spec['kernel_version'], 'files': {
        name: stage(Path('kernel-candidate') / filename, f'kernel/{spec["kernel_version"]}/{filename}')
        for name, filename in KERNEL_FILES.items()}}
    # A reused kernel already shipped its toolset document with its first release.
    if spec['kernel_source'] == 'build':
        stage_toolset(stage, components['kernel'], payload, spec['kernel_version'])
    for component, platforms in REQUIRED.items():
        components[component] = {'version': v, 'platforms': {}}
        for platform in sorted(platforms):
            if component == 'desktop':
                name = f'jerboa-desktop-setup-{n}.exe' if platform == 'windows-amd64' else f'jerboa-desktop-{n}-macos-arm64.dmg'
                source = Path('desktop-windows' if platform == 'windows-amd64' else 'desktop-macos') / name
                key = f'desktop/{name}' if platform == 'windows-amd64' else f'desktop/{v}/{name}'
            else:
                name = ('jerboa' if component == 'cli' else 'jerboad') + '-' + platform + ('.exe' if platform.startswith('windows') else '')
                source = Path('dist') / name; key = f'{component}/{v}/{name}'
                stage(zstd_variant(source, root / 'zst' / (name + '.zst')), key + ZSTD_SUFFIX)
            components[component]['platforms'][platform] = stage(source, key)
    components['distro'] = {'version': v, 'kernel': spec['kernel_version'], **stage('distro-rootfs/jerboa-rootfs-amd64.tar.gz', f'distro/{v}/jerboa-rootfs-amd64.tar.gz')}
    # Keep bootstrap bytes in the signed candidate inventory; promotion must
    # never read an installer from a newer checkout.
    stage(pin_installer(Path('scripts/install.sh'), root / 'install.sh', manifest['generated']), f'releases/{v}/install.sh')
    for name in RELEASE_LICENSES:
        stage(Path(name), f'releases/{v}/{name}')
    # The release notes are the changelog entry of the engine revision that
    # was built; promotion publishes these bytes beside the release.
    (root / 'notes.md').write_text(release_notes(v), encoding='utf-8')
    stage(root / 'notes.md', notes_key(v))
    installer = f'jerboa-desktop-setup-{n}.exe'
    stage(Path('desktop-windows') / (installer + '.blockmap'), 'desktop/' + installer + '.blockmap')
    # Generate the updater feed ourselves from the staged final installer bytes.
    binary = payload / 'desktop' / installer
    h = hashlib.sha512(binary.read_bytes()).digest(); h = base64.b64encode(h).decode()
    date = datetime.datetime.now(datetime.timezone.utc).date().isoformat()
    feed = f'version: {n}\nfiles:\n  - url: {installer}\n    sha512: {h}\n    size: {binary.stat().st_size}\npath: {installer}\nsha512: {h}\nreleaseDate: "{date}T00:00:00.000Z"\n'
    (root / 'latest.yml').write_text(feed)
    assert_manifest(manifest, v)
    verify_linux_versions(manifest, payload, v)
    verify_zstd_variants(manifest, payload)
    verify_floor_embedded(manifest, payload, spec['min_stable_generated'])
    write_json(root / 'manifest.json', manifest)
    record = {**spec, 'pipeline': PIPELINE, 'kernel_toolset': kernel_record, 'kernel_boot': kernel_boot, 'date': date, 'assets': {str(p.relative_to(payload)): digest(p) for p in sorted(payload.rglob('*')) if p.is_file()},
              'manifest': digest(root / 'manifest.json'), 'feed': digest(root / 'latest.yml'),
              'native_macos_app': digest(Path('native-macos') / f'jerboa-desktop-{n}-macos-arm64.zip'),
              # build-macos stages these exact selected files as tools/x86.
              'macos_x86_tools': x86_tools_record(kernel_record)}
    write_json(root / 'inventory.json', record)
    sign(root / 'manifest.json', f'candidate-manifest:{v}')
    sign(root / 'inventory.json', f'candidate:{spec["run_id"]} version:{v}')


def pin_installer(source, target, generated):
    """Copy the installer, refusing stable manifests generated before this one."""
    text = Path(source).read_text()
    line = 'MIN_GENERATED=""\n'
    if text.count(line) != 1:
        raise ValueError('Installer has no MIN_GENERATED line to pin')
    Path(target).write_text(text.replace(line, f'MIN_GENERATED="{generated}"\n'))
    return target


def generated_now():
    return datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def check_generation(old, new):
    """Refuse to publish a manifest older than, or less dated than, the live one."""
    if not old.get('generated'):
        return
    if not new.get('generated') or new['generated'] < old['generated']:
        raise ValueError('Refusing a manifest generated before the published one')


def verify_candidate(root):
    root = Path(root)
    for p in root.rglob('*'):
        if p.is_symlink():
            raise ValueError('Candidate must not contain symlinks')
    verify_signature(root / 'inventory.json'); verify_signature(root / 'manifest.json')
    inv = json.loads((root / 'inventory.json').read_text())
    manifest = json.loads((root / 'manifest.json').read_text())
    if manifest.get('channel') != CANDIDATE_CHANNEL:
        # Candidates assembled before stable signing moved to promotion carry
        # a stable signature of their own; rebuild them instead.
        raise ValueError('Candidate manifest is not signed for the candidate channel; rebuild the candidate')
    if inv.get('pipeline') != PIPELINE:
        raise ValueError(f'Candidate was assembled by release pipeline {inv.get("pipeline", 1)} and promotion is at '
                         f'{PIPELINE}; {REBUILD}')
    if 'min_stable_generated' not in inv:
        raise ValueError('Candidate does not record the stable floor its binaries were built with; ' + REBUILD)
    timestamp(inv['min_stable_generated'])
    if notes_key(inv['version']) not in inv['assets']:
        raise ValueError('Candidate carries no release notes; ' + REBUILD)
    assert_manifest(manifest, inv['version'])
    if digest(root/'manifest.json') != inv['manifest'] or digest(root/'latest.yml') != inv['feed']:
        raise ValueError('Candidate metadata hash mismatch')
    for key, expected in inv['assets'].items():
        if digest(root/'payload'/safe_path(key)) != expected:
            raise ValueError(f'Candidate bytes changed: {key}')
    actual = {str(p.relative_to(root/'payload')) for p in (root/'payload').rglob('*') if p.is_file()}
    if actual != set(inv['assets']):
        raise ValueError('Unexpected candidate payload')
    for a in assets(manifest):
        key = a['url'][len(BASE)+1:]
        if inv['assets'].get(key) != {'sha256': a['sha256'], 'size': a['size']}:
            raise ValueError('Manifest does not match inventory')
    if 'kernel_source' in inv:
        verify_kernel_evidence(inv['kernel_toolset'], inv['kernel_boot'], inv)
        expected = {name: {'url': f'{BASE}/kernel/{inv["kernel_version"]}/{filename}',
                           **inv['kernel_toolset']['files'][filename]}
                    for name, filename in KERNEL_FILES.items()}
        if manifest['components']['kernel'] != {'version': inv['kernel_version'], 'files': expected}:
            raise ValueError('Kernel manifest does not match tested toolset')
        if inv['kernel_source'] == 'build':
            verify_toolset(root / 'payload', manifest['components']['kernel'], inv)
    return inv, manifest


def verify_toolset(payload, kernel_component, inv):
    kv = inv['kernel_version']
    doc = payload / 'kernel' / kv / 'toolset.json'
    if not doc.is_file():
        raise ValueError('Toolset document missing for built kernel')
    verify_signature(doc)
    toolset = json.loads(doc.read_text())
    if toolset.get('version') != kv or set(toolset.get('mkfs', {})) != {'linux-amd64', *TOOLSET_MKFS}:
        raise ValueError('Toolset document does not list every host mkfs')
    if toolset['mkfs']['linux-amd64'] != kernel_component['files']['mkfs']:
        raise ValueError('Toolset linux-amd64 mkfs differs from the kernel component')
    for platform in TOOLSET_MKFS:
        asset = toolset['mkfs'][platform]
        key = f'kernel/{kv}/mkfs-{platform}'
        if asset['url'] != f'{BASE}/{key}' or inv['assets'].get(key) != {'sha256': asset['sha256'], 'size': asset['size']}:
            raise ValueError(f'Toolset mkfs {platform} does not match the candidate')
        if host_binary_platform(payload / key) != platform:
            raise ValueError(f'mkfs for {platform} is not a {platform} binary')


def api(path):
    return json.loads(run('gh', 'api', path))


def authorize():
    ident = os.environ['CANDIDATE_RUN']
    if not ident.isdigit():
        raise ValueError('Invalid candidate run ID')
    result = api(f'repos/{os.environ["GITHUB_REPOSITORY"]}/actions/runs/{ident}')
    if result['path'] != '.github/workflows/release.yml' or result['event'] != 'workflow_dispatch' or result['conclusion'] != 'success' or result['head_branch'] != 'main':
        raise ValueError('Promotion requires a successful candidate built from main')
    evidence = urlparse(os.environ['MACOS_EVIDENCE'])
    if evidence.scheme != 'https' or not evidence.netloc:
        raise ValueError('Native Mac evidence must be an HTTPS report URL')
    write_json('authorized-run.json', {'run_id': ident, 'engine_sha': result['head_sha']})


def aws(*args):
    return run('aws', 's3api', *args, '--endpoint-url', os.environ['ENDPOINT'])


def existing(key, temp):
    # Only a confirmed missing object permits a new immutable write. Auth/network
    # failures must abort rather than accidentally authorize an overwrite.
    proc = subprocess.run(['aws', 's3api', 'head-object', '--bucket', os.environ['BUCKET'], '--key', key,
                           '--endpoint-url', os.environ['ENDPOINT']], capture_output=True, text=True)
    if proc.returncode:
        if '(404)' in proc.stderr or '(NoSuchKey)' in proc.stderr or '(NotFound)' in proc.stderr:
            return None
        raise RuntimeError('Cannot inspect existing object: ' + proc.stderr)
    aws('get-object', '--bucket', os.environ['BUCKET'], '--key', key, temp)
    return Path(temp)


def put(path, key, immutable=True, content_type='application/octet-stream'):
    if immutable:
        with tempfile.TemporaryDirectory() as tmp:
            prev = existing(key, str(Path(tmp)/'existing'))
            if prev:
                if digest(prev) != digest(path):
                    raise ValueError('Refusing to overwrite published bytes: ' + key)
                print('Already verified:', key); return
    aws('put-object', '--bucket', os.environ['BUCKET'], '--key', key, '--body', path,
        '--content-type', content_type, '--cache-control', 'public, max-age=31536000, immutable' if immutable else 'no-cache')


def stable_manifest(manifest, path):
    """Write the stable manifest for a verified candidate manifest.

    Only the channel changes. The generation time stays the candidate's, so a
    retried promotion re-creates identical bytes (and, Ed25519 being
    deterministic, an identical signature) and the installer pinned at assembly
    still accepts it."""
    if manifest.get('channel') != CANDIDATE_CHANNEL:
        raise ValueError('Only a candidate manifest can be promoted')
    write_json(path, {**manifest, 'channel': STABLE_CHANNEL})
    return Path(path)


def check_floor(old, inv):
    """Refuse a candidate whose binaries accept stable manifests older than the live one."""
    live = old.get('generated')
    if live and inv['min_stable_generated'] < live:
        raise ValueError(
            f'Candidate binaries accept stable manifests since {inv["min_stable_generated"]}, but a release generated at '
            f'{live} was promoted after this candidate was built, so they would accept a replay of the manifests it '
            f'replaced; {REBUILD}')


def macos_evidence(inv, root='.'):
    """The committed native Mac report must be the one of this exact candidate."""
    path = Path(root) / 'docs' / 'releases' / inv['version'] / 'native-macos.json'
    how = (f'run scripts/release/native-macos.sh on the macos-app artifact of run {inv["run_id"]}, commit its report as '
           f'{path} on main and dispatch the promotion again')
    if not path.is_file():
        raise ValueError(f'No native Mac validation report at {path}; {how}')
    report = json.loads(path.read_text())
    expected = {'candidate_run': inv['run_id'], 'app_sha256': inv['native_macos_app']['sha256'],
                'version': inv['version'], 'result': 'pass'}
    for key, want in expected.items():
        if str(report.get(key)) != want:
            raise ValueError(f'{path} has {key} {report.get(key)!r}, but this candidate needs {want!r}: the report is '
                             f'of another build or did not pass; {how}')


def promote():
    root = Path('candidate');inv, manifest = verify_candidate(root)
    authorized = json.loads(Path('authorized-run.json').read_text())
    if inv['run_id'] != authorized['run_id'] or inv['engine_sha'] != authorized['engine_sha']:
        raise ValueError('Artifact provenance does not match authorized run')
    macos_evidence(inv)
    v = inv['version'];before = Path('previous-stable.json')
    stable = stable_manifest(manifest, 'stable-manifest.json')
    # Read origin directly; a previous promotion may have failed between the
    # manifest and its detached signature. Same-version resume is allowed only
    # when the manifest bytes match this signed candidate exactly.
    previous = existing('channels/stable.json', str(before))
    if previous:
        old = json.loads(previous.read_text())
        old_v = old['components']['cli']['version']
        if version_tuple(old_v) > version_tuple(v):
            raise ValueError('Refusing an accidental downgrade')
        if version_tuple(old['components']['kernel']['version']) > version_tuple(manifest['components']['kernel']['version']):
            raise ValueError('Refusing a kernel downgrade')
        if old['components']['kernel']['version'] == manifest['components']['kernel']['version'] and old['components']['kernel'] != manifest['components']['kernel']:
            raise ValueError('Kernel version already published with different bytes; bump kernel/VERSION')
        if old_v == v and digest(previous) != digest(stable):
            raise ValueError('Version already published with another manifest; cut a new release')
        check_generation(old, manifest)
        # A retry of this same candidate meets its own manifest, which is
        # newer than the floor its binaries were built with.
        if old_v != v:
            check_floor(old, inv)
    # Persist a signed promotion record before changing channel pointers.
    promotion = {'version': v, 'candidate_run': inv['run_id'], 'inventory': inv,
                 'macos_evidence': os.environ['MACOS_EVIDENCE']}
    write_json('promotion.json', promotion);sign('promotion.json', f'promotion:{v}')
    # The stable signature is made here, after every promotion check, and is
    # the only one clients accept for the stable channel.
    sign(stable, f'release:{v}')
    # The license texts are served as text so a browser shows them.
    texts = {f'releases/{v}/{name}' for name in RELEASE_LICENSES}
    for key in sorted(inv['assets']):
        if key in texts:
            put(root/'payload'/key, key, True, 'text/plain')
        else:
            put(root/'payload'/key, key)
    for name in ['inventory.json', 'inventory.json.minisig', 'latest.yml']:
        put(root/name, f'releases/{v}/{name}')
    # The candidate manifest stays inspectable beside the inventory naming its
    # digest; clients refuse it as stable because of its channel.
    for name in ['manifest.json', 'manifest.json.minisig']:
        put(root/name, f'releases/{v}/candidate-{name}')
    put(stable, f'releases/{v}/manifest.json');put(str(stable)+'.minisig', f'releases/{v}/manifest.json.minisig')
    # Immutable record is candidate-specific; re-approval may supply a different
    # evidence URL, so keep promotion receipts per workflow run.
    receipt = f'releases/{v}/promotions/{os.environ["GITHUB_RUN_ID"]}'
    put('promotion.json', receipt+'.json');put('promotion.json.minisig', receipt+'.json.minisig')
    # Verify every public download BEFORE changing stable.
    with tempfile.TemporaryDirectory() as tmp:
        for key, expected in inv['assets'].items():
            p = Path(tmp)/'asset';download(BASE+'/'+key,p)
            if digest(p) != expected:raise ValueError('Public download mismatch: '+key)
    put(stable, 'channels/stable.json', False, 'application/json')
    put(str(stable)+'.minisig', 'channels/stable.json.minisig', False, 'text/plain')
    put(root/'latest.yml', 'desktop/latest.yml', False, 'text/yaml')
    # Read-back pointer verification is separate from artifact verification.
    with tempfile.TemporaryDirectory() as tmp:
        for remote,local in [('channels/stable.json',stable),('channels/stable.json.minisig',str(stable)+'.minisig'),('desktop/latest.yml',root/'latest.yml')]:
            p=Path(tmp)/'pointer';download(BASE+'/'+remote,p)
            if digest(p)!=digest(local):raise ValueError('Pointer mismatch: '+remote)
    # Website release date is the first completed promotion, not build time.
    published_key=f'releases/{v}/published.json'
    with tempfile.TemporaryDirectory() as tmp:
        prior=existing(published_key,str(Path(tmp)/'published.json'))
        if prior:
            published=json.loads(prior.read_text())
            if published['version']!=v or published['inventory_sha256']!=digest(root/'inventory.json')['sha256']:
                raise ValueError('Publication record belongs to another candidate')
        else:
            published={'version':v,'date':datetime.datetime.now(datetime.timezone.utc).date().isoformat(),
                       'inventory_sha256':digest(root/'inventory.json')['sha256'],
                       'manifest_sha256':digest(stable)['sha256']}
        write_json('published.json',published);sign('published.json',f'published:{v}')
        put('published.json',published_key,content_type='application/json')
        put('published.json.minisig',published_key+'.minisig',content_type='text/plain')
    publish_installer(root, inv)
    print('PROMOTED',v)


def publish_installer(root, inventory):
    """Refresh the bootstrap alias from authenticated candidate bytes only."""
    key = f'releases/{inventory["version"]}/install.sh'
    expected = inventory['assets'].get(key)
    if expected is None:
        # Older candidates predate installer tracking and remain retryable.
        print('Candidate has no tracked installer; bootstrap alias unchanged')
        return
    source = Path(root) / 'payload' / key
    if digest(source) != expected:
        raise ValueError('Candidate installer bytes changed')
    put(source, 'install.sh', False, 'text/plain')
    with tempfile.TemporaryDirectory() as tmp:
        downloaded = Path(tmp) / 'install.sh'
        download(BASE + '/install.sh', downloaded)
        if digest(downloaded) != expected:
            raise ValueError('Public installer mismatch')


def website():
    inv=json.loads(Path('candidate/inventory.json').read_text())
    body={'ref':'main','inputs':{'version':inv['version']}}
    run('gh','api','--method','POST','repos/AitorConS/Jerboa_Docs/actions/workflows/release-sync.yml/dispatches','--input','-',input=json.dumps(body).encode())


def summary():
    inventory=Path('candidate/inventory.json')
    promotion=os.environ.get('PROMOTION_RESULT')
    if inventory.exists():
        inv=json.loads(inventory.read_text())
        text=f"## Release {inv['version']}\n\nCandidate run: {inv['run_id']}\n\nEngine: `{inv['engine_sha']}`\n\nDesktop: `{inv['desktop_sha']}`\n\nArtifacts: {len(inv['assets'])}\n\n"
        if 'kernel_source' in inv:
            text+=f"Kernel: `{inv['kernel_version']}` ({inv['kernel_source']}); QEMU/KVM and Firecracker boot evidence verified.\n\n"
    else:
        text='## Release promotion\n\nNo candidate inventory was downloaded.\n\n'
    if promotion=='success':
        text+='Publication: **complete**, with public downloads and channel pointers verified.\n\n'
    elif promotion is not None:
        text+=f'Publication step: **{promotion or "not started"}**. Inspect the failed step before retrying; pointers may be partially updated.\n\n'
    else:
        text+='Candidate assembled. **Stable has not been changed by this workflow.**\n\n'
    if promotion is not None:
        web=os.environ.get('WEBSITE_RESULT','not started')
        text+=f'Website dispatch: **{web}**. A successful dispatch means queued, not deployed; verify release-sync and Vercel separately.\n'
    with open(os.environ.get('GITHUB_STEP_SUMMARY','release-summary.md'),'a') as f:f.write(text)


if __name__=='__main__':
    p=argparse.ArgumentParser();p.add_argument('command',choices=['lock','cli','x86','assemble','kernel','selected','authorize','promote','website','summary']);p.add_argument('--file');p.add_argument('--version');p.add_argument('--out');p.add_argument('--check',action='store_true');a=p.parse_args()
    if a.command in ('cli','x86'):globals()[a.command](a)
    else:globals()[a.command]()
