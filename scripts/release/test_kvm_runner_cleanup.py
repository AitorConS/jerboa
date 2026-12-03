"""The KVM runner cleanup removes what test runs left, and nothing else."""
import importlib.util
import os
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('cleanup', HERE / 'kvm-runner-cleanup.py')
c = importlib.util.module_from_spec(spec)
spec.loader.exec_module(c)

DIST = '/home/worker/actions-runner/_work/jerboa/jerboa/dist'


def proc(ppid, comm, exe=None, home=None, state='S'):
    return {'ppid': ppid, 'comm': comm, 'exe': exe, 'home': home, 'state': state}


# A runner host while a job runs this script under sudo, with what an
# earlier, cancelled job left (pids 100-109) and what belongs to the host.
HOST = {
    1: proc(0, 'systemd', '/usr/lib/systemd/systemd', '/'),
    2: proc(0, 'kthreadd'),
    50: proc(1, 'systemd-resolve', '/usr/lib/systemd/systemd-resolved', '/run/systemd/resolve'),
    51: proc(1, 'sshd', '/usr/sbin/sshd', '/root'),
    52: proc(1, 'dnsmasq', '/usr/sbin/dnsmasq', '/var/lib/misc'),
    # The runner, the step and this script.
    60: proc(1, 'Runner.Listener', '/home/worker/actions-runner/bin/Runner.Listener', '/home/worker'),
    61: proc(60, 'Runner.Worker', '/home/worker/actions-runner/bin/Runner.Worker', '/home/worker'),
    62: proc(61, 'bash', '/usr/bin/bash', '/home/worker'),
    63: proc(62, 'sudo', '/usr/bin/sudo', '/home/worker'),
    # sudo resets HOME to root's; the script runs from the checkout.
    64: proc(63, 'python3', '/usr/bin/python3.14', '/root'),
    # Leftovers, orphaned to init: the test binary, a daemon, its VMMs and a
    # build step, a nightly benchmark daemon and its VMM.
    100: proc(1, 'e2e.e2e.test', DIST + '/e2e.e2e.test (deleted)', '/tmp/jb-kvm-tests-AbC123'),
    101: proc(1, 'jerboad', DIST + '/jerboad (deleted)', '/tmp/jb-e2e-2662010752/home'),
    102: proc(101, 'firecracker', '/usr/local/bin/firecracker', '/tmp/jb-e2e-2662010752/home'),
    103: proc(101, 'qemu-system-x86', '/usr/bin/qemu-system-x86_64', '/tmp/jb-e2e-2662010752/home'),
    104: proc(101, 'go', '/usr/local/go/bin/go', '/tmp/jb-e2e-2662010752/home'),
    105: proc(1, 'jerboad', DIST + '/jerboad', '/tmp/jb-bench-x9Y8z7/fc'),
    106: proc(105, 'firecracker', '/usr/local/bin/firecracker', '/tmp/jb-bench-x9Y8z7/fc'),
    # An integration test binary whose environment sudo replaced.
    107: proc(1, 'integration.int', DIST + '/integration.integration.test', '/root'),
    108: proc(1, 'jerboa', DIST + '/jerboa', '/home/worker'),
    # Not leftovers: a jerboad installed on the host, VMMs and daemons of
    # other homes, binaries of other directories, look-alike paths.
    200: proc(1, 'jerboad', '/usr/local/bin/jerboad', '/root'),
    201: proc(200, 'firecracker', '/usr/local/bin/firecracker', '/root'),
    202: proc(1, 'qemu-system-x86', '/usr/bin/qemu-system-x86_64', '/var/lib/libvirt'),
    203: proc(1, 'jerboad', '/home/worker/actions-runner/_work/other/other/dist/jerboad', '/home/worker'),
    204: proc(1, 'jerboad', DIST + '/sub/jerboad', '/home/worker'),
    205: proc(1, 'qemu', '/usr/bin/qemu', '/tmp/jb-e2e'),
    206: proc(1, 'qemu', '/usr/bin/qemu', '/tmp/jb-e2e-'),
    207: proc(1, 'qemu', '/usr/bin/qemu', '/home/tmp/jb-e2e-123/home'),
    208: proc(1, 'qemu', '/usr/bin/qemu', '/tmp/jb-e2e-12/../../root'),
    209: proc(1, 'qemu', '/usr/bin/qemu', '/tmp/jb-e2e-cache-1/home'),
    210: proc(1, 'node', '/home/worker/actions-runner/externals/node20/bin/node', '/home/worker'),
    211: proc(1, 'go', '/home/worker/actions-runner/_work/_tool/go/1.27.4/x64/bin/go', '/home/worker'),
}
LEFTOVERS = {100, 101, 102, 103, 104, 105, 106, 107, 108}


class ProcessSelection(unittest.TestCase):
    def test_selects_leftovers_of_test_runs_only(self):
        victims, others = c.select_processes(HOST, 64, DIST)
        self.assertEqual(others, [])
        self.assertEqual(set(victims), LEFTOVERS)

    def test_never_selects_itself_or_its_ancestors(self):
        # The step runs from a test HOME and a dist binary: still spared,
        # with everything above it.
        procs = dict(HOST)
        procs[62] = proc(61, 'bash', '/usr/bin/bash', '/tmp/jb-kvm-tests-AbC123')
        procs[63] = proc(62, 'e2e.e2e.test', DIST + '/e2e.e2e.test', '/tmp/jb-kvm-tests-AbC123')
        procs[64] = proc(63, 'jerboad', DIST + '/jerboad', '/tmp/jb-e2e-1/home')
        victims, _ = c.select_processes(procs, 64, DIST)
        self.assertEqual(set(victims) & {1, 60, 61, 62, 63, 64}, set())

    def test_selects_nothing_while_another_job_runs(self):
        procs = dict(HOST)
        procs[300] = proc(1, 'Runner.Worker', '/home/worker/runner2/bin/Runner.Worker', '/home/worker')
        victims, others = c.select_processes(procs, 64, DIST)
        self.assertEqual(victims, {})
        self.assertEqual(others, [300])

    def test_unreadable_processes_are_not_selected(self):
        # Without root another user's exe and environment cannot be read.
        procs = {1: HOST[1], 64: HOST[64], 101: proc(1, 'jerboad')}
        self.assertEqual(c.select_processes(procs, 64, DIST)[0], {})

    def test_reason_names_the_marker(self):
        victims, _ = c.select_processes(HOST, 64, DIST)
        self.assertEqual(victims[102], 'HOME=/tmp/jb-e2e-2662010752/home')
        self.assertEqual(victims[107], f'runs {DIST}/integration.integration.test')

    def test_jerboad_is_recognised_by_name_or_binary(self):
        self.assertTrue(c.is_jerboad(HOST[200]))
        self.assertTrue(c.is_jerboad(proc(1, 'jerboad')))
        self.assertTrue(c.is_jerboad(proc(1, 'x', DIST + '/jerboad (deleted)')))
        self.assertFalse(c.is_jerboad(HOST[201]))
        self.assertFalse(c.is_jerboad(proc(1, 'jerboa', DIST + '/jerboa')))

    def test_reads_this_host(self):
        # The parser against a real /proc (or a fake one where there is none).
        with tempfile.TemporaryDirectory() as root:
            for pid, stat in [(7, '7 (a (b) c) S 1 7 7 0'), (8, '8 (sh) Z 7 8 8 0')]:
                d = Path(root) / str(pid)
                d.mkdir()
                (d / 'stat').write_text(stat)
                (d / 'environ').write_bytes(b'PATH=/bin\0HOME=/tmp/jb-e2e-5/home\0')
                os.symlink('/usr/bin/sh', d / 'exe')
            (Path(root) / 'self').mkdir()
            procs = c.read_processes(root)
        self.assertEqual(procs[7], {'ppid': 1, 'state': 'S', 'comm': 'a (b) c', 'exe': '/usr/bin/sh', 'home': '/tmp/jb-e2e-5/home'})
        self.assertEqual(procs[8]['state'], 'Z')
        self.assertEqual(set(procs), {7, 8})


class LinkSelection(unittest.TestCase):
    def link(self, name, kind=None):
        out = {'ifname': name}
        if kind:
            out['linkinfo'] = {'info_kind': kind}
        return out

    def test_selects_test_devices_by_name_and_kind(self):
        links = [
            self.link('lo'), self.link('eth0'), self.link('docker0', 'bridge'), self.link('virbr0', 'bridge'),
            self.link('br-1a2b3c', 'bridge'), self.link('tap0', 'tun'), self.link('veth12ab', 'veth'),
            self.link('jerboa-br0', 'bridge'), self.link('jerboa-br-e33', 'bridge'), self.link('jerboa-br-4e5e2', 'bridge'),
            self.link('jerboa-netprobe', 'bridge'),
            self.link('jt-73387171ffbe', 'tun'), self.link('jerboa-tap-ab12', 'tun'),
            self.link('jbkvm-s4242', 'dummy'), self.link('jbbench-77', 'dummy'), self.link('jbe2e-p915', 'dummy'),
            # Right names, wrong kinds or look-alikes: not ours.
            self.link('jerboa-br1', 'veth'), self.link('jerboa-br-x'), self.link('jt-x', 'bridge'),
            self.link('jerboa-netprobe2', 'bridge'), self.link('xjerboa-br0', 'bridge'), self.link('jt0', 'tun'),
            self.link('jbkvm-s', 'dummy'), self.link('jbkvm-sx1', 'dummy'), self.link('jbkvm-s12', 'tun'),
            self.link('jbbench-1a', 'dummy'), {'linkinfo': None},
        ]
        self.assertEqual(c.select_links(links), [
            'jerboa-br0', 'jerboa-br-e33', 'jerboa-br-4e5e2', 'jerboa-netprobe',
            'jt-73387171ffbe', 'jerboa-tap-ab12', 'jbkvm-s4242', 'jbbench-77', 'jbe2e-p915'])


class TableSelection(unittest.TestCase):
    def test_selects_jerboad_tables_only(self):
        listing = {'nftables': [
            {'metainfo': {'version': '1.1.1', 'json_schema_version': 1}},
            {'table': {'family': 'inet', 'name': 'jerboa_guard', 'handle': 1}},
            {'table': {'family': 'bridge', 'name': 'jerboa_guard', 'handle': 2}},
            {'table': {'family': 'ip', 'name': 'jerboa', 'handle': 3}},
            {'table': {'family': 'inet', 'name': 'jerboa', 'handle': 4}},
            {'table': {'family': 'ip', 'name': 'jerboa_guard', 'handle': 5}},
            {'table': {'family': 'ip', 'name': 'filter', 'handle': 6}},
            {'table': {'family': 'inet', 'name': 'firewalld', 'handle': 7}},
            {'table': {'family': 'ip', 'name': 'nat', 'handle': 8}},
        ]}
        self.assertEqual(c.select_tables(listing),
                         [('inet', 'jerboa_guard'), ('bridge', 'jerboa_guard'), ('ip', 'jerboa')])
        self.assertEqual(c.select_tables({}), [])


class DNSHolders(unittest.TestCase):
    def test_names_what_keeps_the_guest_dns_address(self):
        ss = '\n'.join([
            'udp   UNCONN 0      0         127.0.0.53%lo:53         0.0.0.0:*    users:(("systemd-resolve",pid=50,fd=14))',
            'udp   UNCONN 0      0            127.0.0.54:53         0.0.0.0:*    users:(("systemd-resolve",pid=50,fd=16))',
            'udp   UNCONN 0      0            10.53.0.53:53         0.0.0.0:*    users:(("jerboad",pid=101,fd=9))',
            'udp   UNCONN 0      0            10.53.0.53:5353       0.0.0.0:*    users:(("avahi",pid=70,fd=9))',
            'udp   UNCONN 0      0            10.53.0.5:53          0.0.0.0:*    users:(("x",pid=71,fd=9))',
            'tcp   LISTEN 0      4096         10.53.0.53:53         0.0.0.0:*',
            'tcp   LISTEN 0      4096            0.0.0.0:22         0.0.0.0:*    users:(("sshd",pid=51,fd=3))',
            'udp   UNCONN 0      0               0.0.0.0:53         0.0.0.0:*    users:(("dnsmasq",pid=52,fd=4),("dnsmasq",pid=53,fd=4))',
            'udp   UNCONN 0      0                     *:53               *:*    users:(("named",pid=54,fd=5))',
            'udp   UNCONN 0      0                  [::]:53            [::]:*    users:(("named",pid=54,fd=6))',
            'udp   UNCONN 0      0                 [::1]:53            [::]:*    users:(("named",pid=54,fd=7))',
            '',
        ])
        self.assertEqual(c.dns_holders(ss), [
            'udp 10.53.0.53:53 held by pid 101 (jerboad)',
            'tcp 10.53.0.53:53 held by a process ss cannot name',
            'udp 0.0.0.0:53 held by pid 52 (dnsmasq), pid 53 (dnsmasq)',
            'udp *:53 held by pid 54 (named)',
            'udp [::]:53 held by pid 54 (named)',
        ])


class Run(unittest.TestCase):
    def test_a_missing_tool_is_a_failed_command(self):
        res = c.run(['/nonexistent/jerboa-no-such-tool', 'list'])
        self.assertEqual(res.returncode, 127)
        self.assertTrue(res.stderr)


class Main(unittest.TestCase):
    def test_does_nothing_outside_linux(self):
        if c.sys.platform.startswith('linux'):
            self.skipTest('Linux runs the real thing')
        self.assertEqual(c.main([]), 0)


if __name__ == '__main__':
    unittest.main()
