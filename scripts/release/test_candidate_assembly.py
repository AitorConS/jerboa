"""Exercise candidate assembly, byte identity and promotion rejection without R2 writes."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

import candidate as c

FLOOR = '2026-01-02T03:04:05Z'

# The inventory's fields per pipeline generation (candidate.PIPELINE). A
# promotion only accepts candidates of its own generation, which is what makes
# candidates assembled before a pipeline change get rebuilt.
INVENTORY_FIELDS = {2: {
    'version', 'engine_sha', 'desktop_sha', 'runtime_sha', 'kernel_version', 'kernel_source', 'run_id',
    'repository', 'toolchains', 'min_stable_generated', 'stable_kernel', 'pipeline', 'kernel_toolset',
    'kernel_boot', 'date', 'assets', 'manifest', 'feed', 'native_macos_app', 'macos_x86_tools'},
    # The C kernel's toolset left the release.
    3: {'version', 'engine_sha', 'desktop_sha', 'runtime_sha', 'run_id', 'repository', 'toolchains',
        'min_stable_generated', 'pipeline', 'date', 'assets', 'manifest', 'feed', 'native_macos_app'},
    # The same fields; the manifest names the pinned runtime and no distro.
    4: {'version', 'engine_sha', 'desktop_sha', 'runtime_sha', 'run_id', 'repository', 'toolchains',
        'min_stable_generated', 'pipeline', 'date', 'assets', 'manifest', 'feed', 'native_macos_app'}}


class CandidateAssemblyTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        old = os.getcwd()
        os.chdir(self.temp.name)
        self.addCleanup(os.chdir, old)
        self.spec = {'version': 'v1.0.0', 'engine_sha': 'a' * 40,
                     'desktop_sha': 'b' * 40, 'runtime_sha': 'c' * 40,
                     'run_id': '123', 'repository': 'JerboaVM/jerboa',
                     'toolchains': {'go': '1.27.5'}, 'min_stable_generated': FLOOR}
        c.write_json('release-lock.json', self.spec)
        Path('scripts').mkdir()
        Path('scripts/install.sh').write_text('#!/bin/sh\n# tested bootstrap\nMIN_GENERATED=""\n')
        for name in c.RELEASE_LICENSES:
            Path(name).write_text(name + ' text\n')
        # The locks of the checkout and the runtime files `candidate.py
        # runtime` downloaded for them.
        self.runtime = {}
        for lock, (repo, version) in {'spark.lock': ('JerboaVM/Spark', '0.1.0'),
                                      'rust-kernel.lock': ('JerboaVM/jerboa-kernel', '0.2.0')}.items():
            lines = [f'repo={repo}', f'version={version}', 'commit=' + 'e' * 40]
            for component, (path, _, names) in c.RUNTIME.items():
                if str(path) != lock: continue
                for name in names.values():
                    name = name.format(version=version); data = f'{component} {name}'.encode()
                    self.runtime[name] = data
                    lines.append(f'asset {name} ' + hashlib.sha256(data).hexdigest())
            Path(lock).write_text('\n'.join(lines) + '\n')

    def assemble(self):
        return self.assemble_only()

    def assemble_only(self):
        for component, platforms in c.REQUIRED.items():
            for platform in platforms:
                if component == 'desktop':
                    name = 'jerboa-desktop-setup-1.0.0.exe' if platform == 'windows-amd64' else 'jerboa-desktop-1.0.0-macos-arm64.dmg'
                    folder = 'desktop-windows' if platform == 'windows-amd64' else 'desktop-macos'
                else:
                    name = ('jerboa' if component == 'cli' else 'jerboad') + '-' + platform + ('.exe' if platform.startswith('windows') else '')
                    folder = 'dist'
                # Release builds carry the candidate's stable floor.
                p = Path(folder) / name; p.parent.mkdir(exist_ok=True); p.write_bytes(name.encode() + b'\0' + FLOOR.encode())
        Path('desktop-windows/jerboa-desktop-setup-1.0.0.exe.blockmap').write_bytes(b'blockmap')
        Path('native-macos').mkdir()
        Path('native-macos/jerboa-desktop-1.0.0-macos-arm64.zip').write_bytes(b'app')
        c.RUNTIME_DIR.mkdir(exist_ok=True)
        for name, data in self.runtime.items():
            (c.RUNTIME_DIR / name).write_bytes(data)
        with patch.object(c, 'sign'), patch.object(c, 'run', return_value='jerboa v1.0.0\n'), patch.object(c, 'download') as download, \
                patch.object(c, 'release_notes', return_value='### Fixed\n\n- A thing.\n') as notes:
            c.assemble()
            notes.assert_called_once_with('v1.0.0')
            download.assert_not_called()
        with patch.object(c, 'verify_signature'):
            return c.verify_candidate('candidate')

    def evidence(self, inv, **changes):
        c.write_json(f'docs/releases/{inv["version"]}/native-macos.json', {
            'candidate_run': inv['run_id'], 'app_sha256': inv['native_macos_app']['sha256'],
            'version': inv['version'], 'result': 'pass', **changes})

    def test_inventory_fields_are_pinned_to_the_pipeline_generation(self):
        inv, _ = self.assemble()
        self.assertIn(c.PIPELINE, INVENTORY_FIELDS, 'add the inventory fields of the new PIPELINE to INVENTORY_FIELDS')
        self.assertEqual(set(inv), INVENTORY_FIELDS[c.PIPELINE],
                         'the inventory changed: candidates assembled before this change do not have the same '
                         'fields, so bump candidate.PIPELINE (promotion then makes them be rebuilt) and add the '
                         'new set to INVENTORY_FIELDS')
        self.assertEqual(inv['pipeline'], c.PIPELINE)
        # The lock's fields all reach the inventory, floor included.
        self.assertEqual(inv['min_stable_generated'], FLOOR)

    def test_candidate_of_another_pipeline_is_not_promotable(self):
        self.assemble()
        original = json.loads(Path('candidate/inventory.json').read_text())
        for change, message in [({'pipeline': c.PIPELINE - 1}, f'release pipeline {c.PIPELINE - 1} and promotion is at'),
                                ({'pipeline': None}, 'release pipeline'),
                                ({'pipeline': c.PIPELINE + 1}, 'dispatch "Build release candidate" again'),
                                ({'min_stable_generated': None}, 'does not record the stable floor'),
                                ({'min_stable_generated': 'yesterday'}, 'Expected a UTC time'),
                                ({'assets': {k: v for k, v in original['assets'].items() if not k.endswith('/notes.md')}}, 'no release notes')]:
            inv = dict(original)
            for key, value in change.items():
                if value is None: del inv[key]
                else: inv[key] = value
            c.write_json('candidate/inventory.json', inv)
            with self.subTest(change=change), patch.object(c, 'verify_signature'), self.assertRaisesRegex(ValueError, message):
                c.verify_candidate('candidate')

    def test_assembly_refuses_binaries_without_the_stable_floor(self):
        for name in ['jerboa-windows-amd64.exe', 'jerboad-darwin-arm64']:
            with self.subTest(binary=name):
                shutil.rmtree('candidate', ignore_errors=True)
                for d in ['native-macos', c.RUNTIME_DIR]: shutil.rmtree(d, ignore_errors=True)
                original = Path.write_bytes
                # A daemon needs the floor only if it reads release manifests,
                # which is when it carries the release key.
                built = name.encode() + (c.release_public_key() if name.startswith('jerboad') else b'')
                def write(path, data, skip=name, built=built):
                    return original(path, built if path.name == skip and path.parent.name == 'dist' else data)
                with patch.object(Path, 'write_bytes', write), self.assertRaisesRegex(ValueError, 'not built with the stable floor'):
                    self.assemble_only()
                self.assertFalse(Path('candidate/inventory.json').exists())

    def test_assembly_refuses_a_manifest_older_than_the_floor(self):
        with patch.object(c, 'generated_now', return_value='2026-01-01T00:00:00Z'), \
                self.assertRaisesRegex(ValueError, 'older than its own stable floor'):
            self.assemble_only()

    def test_assembly_and_inventory_preserve_tested_bytes(self):
        inv, manifest = self.assemble()
        # Beside its own binaries, a release ships the runtime its locks pin:
        # no WSL distro and no C kernel toolset.
        self.assertEqual(set(manifest['components']), {'cli', 'daemon', 'desktop', 'spark', 'kernel', 'burrow'})
        kernel = manifest['components']['kernel']
        self.assertEqual(kernel['version'], 'v0.2.0')
        self.assertEqual(set(kernel['files']), {'aarch64', 'x86_64'})
        self.assertEqual(kernel['files']['x86_64']['url'], c.BASE + '/kernel/v0.2.0/jerboa-kernel-0.2.0-x86_64.boot')
        self.assertEqual(manifest['components']['spark']['version'], 'v0.1.0')
        self.assertEqual(set(manifest['components']['burrow']['platforms']), set(c.RUNTIME['burrow'][2]))
        # Windows runs its own daemon, beside the Spark and burrow named for it.
        daemon = manifest['components']['daemon']['platforms']['windows-amd64']
        self.assertEqual(daemon['url'], c.BASE + '/daemon/v1.0.0/jerboad-windows-amd64.exe')
        self.assertEqual(Path('candidate/payload/daemon/v1.0.0/jerboad-windows-amd64.exe').read_bytes(),
                         Path('dist/jerboad-windows-amd64.exe').read_bytes())
        # The runtime bytes are covered by the signed inventory, as published.
        for name, data in self.runtime.items():
            key = next(k for k in inv['assets'] if k.endswith('/' + name))
            self.assertEqual(Path('candidate/payload', key).read_bytes(), data)
            self.assertEqual(inv['assets'][key]['sha256'], hashlib.sha256(data).hexdigest())
        self.assertFalse([key for key in inv['assets'] if key.endswith(('kernel.img', 'mkfs', '.tar.gz')) and not key.startswith('spark/')])
        # The released installer refuses stable manifests older than this one.
        installer = Path('candidate/payload/releases/v1.0.0/install.sh').read_text()
        self.assertIn(f'MIN_GENERATED="{manifest["generated"]}"\n', installer)
        self.assertIn('releases/v1.0.0/install.sh', inv['assets'])
        # The changelog entry travels in the signed inventory as the release notes.
        self.assertEqual(Path('candidate/payload/releases/v1.0.0/notes.md').read_text(), '### Fixed\n\n- A thing.\n')
        self.assertEqual(inv['assets']['releases/v1.0.0/notes.md'], c.digest('candidate/payload/releases/v1.0.0/notes.md'))
        # The license texts of the Linux downloads travel the same way.
        for name in c.RELEASE_LICENSES:
            self.assertEqual(Path(f'candidate/payload/releases/v1.0.0/{name}').read_text(), name + ' text\n')
            self.assertEqual(inv['assets'][f'releases/v1.0.0/{name}'], c.digest(name))
        # CLI and daemon binaries ship a zstd variant beside them, covered by
        # the signed inventory and checked against the binary it replaces.
        for name in ['cli', 'daemon']:
            for asset in manifest['components'][name]['platforms'].values():
                self.assertIn(asset['url'][len(c.BASE)+1:] + c.ZSTD_SUFFIX, inv['assets'])
        c.verify_zstd_variants(manifest, Path('candidate/payload'))
        key = manifest['components']['cli']['platforms']['linux-amd64']['url'][len(c.BASE)+1:]
        packed = Path('candidate/payload') / (key + c.ZSTD_SUFFIX)
        c.zstd_variant(Path('dist/jerboad-linux-amd64'), packed)
        with self.assertRaisesRegex(ValueError, 'zstd variant differs'):
            c.verify_zstd_variants(manifest, Path('candidate/payload'))
        with patch.object(c, 'verify_signature'), self.assertRaisesRegex(ValueError, 'Candidate bytes changed'):
            c.verify_candidate('candidate')
        c.zstd_variant(Path('dist/jerboa-linux-amd64'), packed)
        with patch.object(c, 'verify_signature'):
            c.verify_candidate('candidate')

    def test_promotion_publishes_every_asset_before_advancing_stable(self):
        inv, manifest = self.assemble()
        self.evidence(inv)
        c.write_json('authorized-run.json', {'run_id': inv['run_id'], 'engine_sha': inv['engine_sha']})
        for name in ['manifest.json', 'inventory.json']:
            Path('candidate/' + name + '.minisig').write_bytes(b'signature')
        store = {}; events = []; types = {}
        def put(path, key, immutable=True, content_type='application/octet-stream'):
            store[key] = Path(path).read_bytes(); events.append(('put', key)); types[key] = content_type
        def download(url, target):
            key = url[len(c.BASE) + 1:]
            Path(target).write_bytes(store[key]); events.append(('get', key))
        def sign(path, comment):
            Path(str(path) + '.minisig').write_bytes(b'signature')
        with patch.object(c, 'verify_signature'), patch.object(c, 'existing', return_value=None), \
                patch.object(c, 'put', side_effect=put), patch.object(c, 'download', side_effect=download), \
                patch.object(c, 'sign', side_effect=sign), \
                patch.dict(os.environ, {'MACOS_EVIDENCE': 'https://example.org/report', 'GITHUB_RUN_ID': '456'}):
            c.promote()
        self.assertEqual(manifest['channel'], 'candidate')
        stable = json.loads(store['channels/stable.json'])
        self.assertEqual(stable, {**manifest, 'channel': 'stable'})
        switch = events.index(('put', 'channels/stable.json'))
        for key in inv['assets']:
            self.assertEqual(store[key], Path('candidate/payload', key).read_bytes())
            self.assertLess(events.index(('get', key)), switch)
        for name in c.RELEASE_LICENSES:
            key = 'releases/v1.0.0/' + name
            self.assertEqual(store[key], Path(name).read_bytes())
            self.assertEqual(types[key], 'text/plain')
            self.assertLess(events.index(('get', key)), switch)
        self.assertEqual(types['cli/v1.0.0/jerboa-linux-amd64'], 'application/octet-stream')

    def test_candidate_signed_for_stable_is_not_promotable(self):
        self.assemble()
        m = json.loads(Path('candidate/manifest.json').read_text()); m['channel'] = 'stable'
        c.write_json('candidate/manifest.json', m)
        inv = json.loads(Path('candidate/inventory.json').read_text())
        inv['manifest'] = c.digest('candidate/manifest.json')
        c.write_json('candidate/inventory.json', inv)
        with patch.object(c, 'verify_signature'), self.assertRaisesRegex(ValueError, 'candidate channel'):
            c.verify_candidate('candidate')

    def test_release_must_publish_license_texts(self):
        for name in c.RELEASE_LICENSES:
            with self.subTest(name=name):
                self.doCleanups(); self.setUp()
                Path(name).unlink()
                with self.assertRaises(FileNotFoundError):
                    self.assemble()

    def test_assembly_refuses_runtime_files_the_locks_do_not_pin(self):
        for change in ['changed', 'missing']:
            with self.subTest(change=change):
                self.doCleanups(); self.setUp()
                original = Path.write_bytes
                def write(path, data):
                    if path.name == 'jerboa-kernel-0.2.0-aarch64.boot':
                        if change == 'missing': return 0
                        data = b'another kernel'
                    return original(path, data)
                with patch.object(Path, 'write_bytes', write), \
                        self.assertRaisesRegex(ValueError, 'jerboa-kernel-0.2.0-aarch64.boot is missing or is not the file the lock pins'):
                    self.assemble_only()
                self.assertFalse(Path('candidate/inventory.json').exists())

    def test_promotion_rejects_a_stale_floor_and_foreign_evidence_before_writing(self):
        inv, manifest = self.assemble()
        self.evidence(inv)
        c.write_json('authorized-run.json', {'run_id': inv['run_id'], 'engine_sha': inv['engine_sha']})
        # A release promoted after this candidate was built overtakes the
        # floor of its binaries: nothing is written, and the message says what to do.
        old = {'generated': '2026-01-02T03:04:06Z', 'components': {'cli': {'version': 'v0.9.0'}}}
        c.write_json('old.json', old)
        with patch.object(c, 'verify_signature'), patch.object(c, 'existing', return_value=Path('old.json')), patch.object(c, 'put') as put:
            with self.assertRaisesRegex(ValueError, 'promoted after this candidate was built.*dispatch "Build release candidate" again'):
                c.promote()
            put.assert_not_called()
        # The native Mac report must be this candidate's, and a pass.
        for change, message in [({'candidate_run': '999'}, "candidate_run '999'"), ({'app_sha256': '0' * 64}, 'app_sha256'),
                                ({'version': 'v0.9.9'}, 'version'), ({'result': 'fail'}, "result 'fail'"), (None, 'No native Mac validation report')]:
            if change is None: Path('docs/releases/v1.0.0/native-macos.json').unlink()
            else: self.evidence(inv, **change)
            with self.subTest(evidence=change), patch.object(c, 'verify_signature'), patch.object(c, 'existing', return_value=None), patch.object(c, 'put') as put:
                with self.assertRaisesRegex(ValueError, message + '.*native-macos.sh'):
                    c.promote()
                put.assert_not_called()
        self.evidence(inv)
        for cli_version, message in [('v1.0.1', 'accidental downgrade'), ('v1.0.0', 'another manifest')]:
            old = {'components': {'cli': {'version': cli_version}}}
            c.write_json('old.json', old)
            with patch.object(c, 'verify_signature'), patch.object(c, 'existing', return_value=Path('old.json')), patch.object(c, 'put') as put:
                with self.assertRaisesRegex(ValueError, message):
                    c.promote()
                put.assert_not_called()



if __name__ == '__main__':
    unittest.main()
