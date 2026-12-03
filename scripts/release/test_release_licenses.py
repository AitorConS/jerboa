"""The license texts published beside each release reach Linux machines.

candidate.py publishes RELEASE_LICENSES at releases/<version>/<path>, signed
through the inventory; install.sh installs jerboa's texts from there and the
CLI puts the kernel's next to the kernel files it downloads. Their behaviour is
tested in scripts/test-install.py and internal/tools and internal/release; this
checks the three agree on names, paths and the inventory signature.
"""
import re
import unittest
from pathlib import Path

import candidate as c

ROOT = Path(__file__).resolve().parents[2]
KERNEL = 'kernel/THIRD_PARTY_LICENSES'


class ReleaseLicensesTests(unittest.TestCase):
    def test_every_published_text_is_in_the_checkout(self):
        self.assertEqual(c.RELEASE_LICENSES, ('LICENSE', 'NOTICE', 'THIRD_PARTY_LICENSES-go.txt', KERNEL))
        for name in c.RELEASE_LICENSES:
            self.assertTrue((ROOT / name).is_file() and (ROOT / name).stat().st_size > 0, name)

    def test_installer_installs_jerboas_texts(self):
        script = (ROOT / 'scripts/install.sh').read_text()
        listed = re.search(r'^LICENSE_FILES=\(([^)]*)\)$', script, re.MULTILINE)
        self.assertIsNotNone(listed, 'install.sh has no LICENSE_FILES')
        self.assertEqual(tuple(listed.group(1).split()), tuple(n for n in c.RELEASE_LICENSES if n != KERNEL))
        self.assertIn('${RELEASE_BASE}/releases/${VERSION}/inventory.json.minisig', script)
        self.assertRegex(script, re.compile(r'^DOC_DIR=/usr/local/share/doc/jerboa$', re.MULTILINE))
        self.assertIn('rm -rf "${DOC_DIR}"', script, 'uninstall leaves the license texts behind')

    def test_cli_fetches_the_kernel_texts_from_the_same_path(self):
        tools = (ROOT / 'internal/tools/manifest.go').read_text()
        self.assertIn('const kernelLicensesName = "THIRD_PARTY_LICENSES"', tools)
        self.assertIn('"releases/"+rel+"/kernel/"+kernelLicensesName', tools)
        self.assertEqual(KERNEL, 'kernel/' + 'THIRD_PARTY_LICENSES')

    def test_inventory_signature_names_the_release_as_clients_expect(self):
        source = (ROOT / 'scripts/release/candidate.py').read_text()
        self.assertIn("""sign(root / 'inventory.json', f'candidate:{spec["run_id"]} version:{v}')""", source)
        go = (ROOT / 'internal/release/inventory.go').read_text()
        self.assertIn('regexp.MustCompile(`^candidate:[0-9A-Za-z_-]+ version:(\\S+)$`)', go)
        script = (ROOT / 'scripts/install.sh').read_text()
        self.assertIn('^candidate:[0-9A-Za-z_-]+\\ version:(.+)$', script)


if __name__ == '__main__':
    unittest.main()
