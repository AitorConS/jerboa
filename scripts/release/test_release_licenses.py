"""The license texts published beside each release reach Linux machines.

candidate.py publishes RELEASE_LICENSES at releases/<version>/<path>, signed
through the inventory, and install.sh installs them from there. Their
behaviour is tested in scripts/test-install.py and internal/release; this
checks the two agree on names, paths and the inventory signature.
"""
import re
import unittest
from pathlib import Path

import candidate as c

ROOT = Path(__file__).resolve().parents[2]


class ReleaseLicensesTests(unittest.TestCase):
    def test_every_published_text_is_in_the_checkout(self):
        self.assertEqual(c.RELEASE_LICENSES, ('LICENSE', 'NOTICE', 'THIRD_PARTY_LICENSES-go.txt'))
        for name in c.RELEASE_LICENSES:
            self.assertTrue((ROOT / name).is_file() and (ROOT / name).stat().st_size > 0, name)

    def test_installer_installs_jerboas_texts(self):
        script = (ROOT / 'scripts/install.sh').read_text()
        listed = re.search(r'^LICENSE_FILES=\(([^)]*)\)$', script, re.MULTILINE)
        self.assertIsNotNone(listed, 'install.sh has no LICENSE_FILES')
        self.assertEqual(tuple(listed.group(1).split()), c.RELEASE_LICENSES)
        self.assertIn('${RELEASE_BASE}/releases/${VERSION}/inventory.json.minisig', script)
        self.assertRegex(script, re.compile(r'^DOC_DIR=/usr/local/share/doc/jerboa$', re.MULTILINE))
        self.assertIn('rm -rf "${DOC_DIR}"', script, 'uninstall leaves the license texts behind')

    def test_inventory_signature_names_the_release_as_clients_expect(self):
        source = (ROOT / 'scripts/release/candidate.py').read_text()
        self.assertIn("""sign(root / 'inventory.json', f'candidate:{spec["run_id"]} version:{v}')""", source)
        go = (ROOT / 'internal/release/inventory.go').read_text()
        self.assertIn('regexp.MustCompile(`^candidate:[0-9A-Za-z_-]+ version:(\\S+)$`)', go)
        script = (ROOT / 'scripts/install.sh').read_text()
        self.assertIn('^candidate:[0-9A-Za-z_-]+\\ version:(.+)$', script)


if __name__ == '__main__':
    unittest.main()
