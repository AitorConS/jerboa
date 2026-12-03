#!/usr/bin/env python3
"""Remove what earlier Jerboa test runs left on a self-hosted KVM runner.

The KVM jobs run their test binaries under sudo (scripts/run-kvm-tests.sh),
so the daemons and VMMs the tests start belong to root. When a job is
cancelled or times out, the runner kills the processes of the step, which run
as the runner user, and cannot kill those: the daemons stay, with their
bridges, taps and nftables tables, and with the guest DNS address
10.53.0.53:53 bound. Every daemon of the next job on the runner then starts
without guest DNS, and its tests fail for reasons that seem unrelated.

The KVM jobs run this after checkout and again, with --after, in a step that
runs when the job fails or is cancelled:

  python3 scripts/release/kvm-runner-cleanup.py [--after] [--dry-run]

--dry-run lists what it would remove and removes nothing.

It removes, and only that:

- the processes of earlier test runs: those whose HOME is a directory that
  the test tooling makes (/tmp/jb-e2e-*, /tmp/jb-kvm-tests-*,
  /tmp/jb-bench-*), which the daemons pass on to the VMMs, mkfs and build
  steps they start, and those running a binary of this checkout's dist/
  directory (the daemons, the CLI and the test binaries). Never this process
  or one of its ancestors (the step and the runner), and nothing at all while
  another runner job is running on the same host;
- then, once no jerboad is running on the host: the network devices that
  jerboad and the tests create (bridges jerboa-br* and jerboa-netprobe, taps
  jt-* and jerboa-tap-*, dummy probes jbkvm-s<pid>, jbbench-<pid> and
  jbe2e-p<pid>), each only when its kind matches too, and jerboad's nftables
  tables (inet and bridge jerboa_guard, ip jerboa).

Last it checks that no socket holds the guest DNS address and names the
process that does. Before the tests (without --after) a leftover it could not
remove fails the step; after them it is a warning.

Most of this needs root: run as another user, it re-runs itself with
`sudo -n` when that works, and otherwise does what that user may.
"""
import argparse
import json
import os
import re
import signal
import subprocess
import sys
import time
from pathlib import Path

# HOME of every process a test run starts: run-kvm-tests.sh gives the test
# binary /tmp/jb-kvm-tests-XXXXXX, tests/e2e gives each daemon
# /tmp/jb-e2e-<n>/home, nightly-image-bench.sh /tmp/jb-bench-XXXXXX/<daemon>.
TEST_HOME = re.compile(r'^/tmp/jb-(?:e2e|kvm-tests|bench)-[A-Za-z0-9]+(?:/|$)')
# (kind, name) of the network devices jerboad and the tests create.
TEST_LINKS = (
    ('bridge', re.compile(r'^jerboa-br')),
    ('bridge', re.compile(r'^jerboa-netprobe$')),
    ('tun', re.compile(r'^(?:jt-|jerboa-tap-)')),
    ('dummy', re.compile(r'^(?:jbkvm-s|jbbench-|jbe2e-p)\d+$')),
)
TEST_TABLES = {('inet', 'jerboa_guard'), ('bridge', 'jerboa_guard'), ('ip', 'jerboa')}
DNS_PORT = 53
# Local addresses whose port 53 keeps jerboad from binding 10.53.0.53:53.
DNS_BLOCKERS = {'10.53.0.53', '0.0.0.0', '*', '[::]'}
RUNNER_WORKER = 'Runner.Worker'
KILL_WAIT = 10.0


def read_processes(proc='/proc'):
    """Return {pid: {'ppid', 'comm', 'state', 'exe', 'home'}} of the live
    processes. exe and home are None where they cannot be read (kernel
    threads, or another user's process when not root)."""
    out = {}
    for entry in os.listdir(proc):
        if not entry.isdigit():
            continue
        base = os.path.join(proc, entry)
        try:
            with open(os.path.join(base, 'stat'), 'rb') as f:
                stat = f.read().decode('utf-8', 'replace')
        except OSError:
            continue  # exited meanwhile
        # comm is in parentheses and may itself hold spaces and parentheses.
        head, _, rest = stat.rpartition(')')
        fields = rest.split()
        if len(fields) < 2:
            continue
        p = {'ppid': int(fields[1]), 'state': fields[0], 'comm': head.partition('(')[2], 'exe': None, 'home': None}
        try:
            p['exe'] = os.readlink(os.path.join(base, 'exe'))
        except OSError:
            pass
        try:
            with open(os.path.join(base, 'environ'), 'rb') as f:
                for kv in f.read().split(b'\0'):
                    if kv.startswith(b'HOME='):
                        p['home'] = kv[5:].decode('utf-8', 'replace')
        except OSError:
            pass
        out[int(entry)] = p
    return out


def ancestors(procs, pid):
    """pid and every process above it."""
    seen = set()
    while pid and pid not in seen:
        seen.add(pid)
        pid = procs.get(pid, {}).get('ppid', 0)
    return seen


def exe_path(p):
    exe = p.get('exe') or ''
    # A binary that was replaced since the process started (make build).
    return exe[:-len(' (deleted)')] if exe.endswith(' (deleted)') else exe


def test_run_reason(p, dist):
    """Why process p belongs to a test run, or None."""
    home = p.get('home') or ''
    if home and TEST_HOME.match(os.path.normpath(home)):
        return f'HOME={home}'
    exe = exe_path(p)
    if exe and dist and os.path.dirname(exe) == dist:
        return f'runs {exe}'
    return None


def select_processes(procs, self_pid, dist):
    """Return ({pid: reason} to kill, [pid] of other runner jobs).

    Nothing is selected while another runner job runs on this host: its test
    processes would look the same as an earlier run's."""
    mine = ancestors(procs, self_pid)
    others = sorted(pid for pid, p in procs.items() if p['comm'] == RUNNER_WORKER and pid not in mine)
    if others:
        return {}, others
    out = {}
    for pid, p in procs.items():
        if pid in mine or pid == 1:
            continue
        reason = test_run_reason(p, dist)
        if reason:
            out[pid] = reason
    return out, []


def is_jerboad(p):
    return p['comm'] == 'jerboad' or os.path.basename(exe_path(p)) == 'jerboad'


def select_links(links):
    """Names of the network devices of `ip -details -json link show` that
    jerboad or the tests created."""
    out = []
    for link in links:
        name = link.get('ifname', '')
        kind = (link.get('linkinfo') or {}).get('info_kind')
        if any(kind == k and rx.match(name) for k, rx in TEST_LINKS):
            out.append(name)
    return out


def select_tables(listing):
    """(family, name) of the tables of `nft -json list tables` that jerboad owns."""
    out = []
    for item in listing.get('nftables', []):
        t = item.get('table')
        if t and (t.get('family'), t.get('name')) in TEST_TABLES:
            out.append((t['family'], t['name']))
    return out


def dns_holders(ss_output):
    """Lines of `ss -H -l -n -p -t -u` whose socket keeps jerboad from binding
    the guest DNS address: a description of each, with the process when ss
    names it."""
    out = []
    for line in ss_output.splitlines():
        fields = line.split()
        if len(fields) < 5:
            continue
        addr, _, port = fields[4].rpartition(':')
        if port != str(DNS_PORT) or addr.split('%', 1)[0] not in DNS_BLOCKERS:
            continue
        users = ', '.join(f'pid {pid} ({name})' for name, pid in re.findall(r'\("([^"]*)",pid=(\d+)', line))
        out.append(f'{fields[0]} {fields[4]} held by {users or "a process ss cannot name"}')
    return out


def run(args):
    try:
        return subprocess.run(args, capture_output=True, text=True, check=False)
    except OSError as e:  # the tool is not installed
        return subprocess.CompletedProcess(args, 127, '', str(e))


class Report:
    def __init__(self, after):
        self.after = after
        self.problems = []

    def note(self, msg):
        print(f'kvm-runner-cleanup: {msg}', flush=True)

    def problem(self, msg):
        self.problems.append(msg)
        print(f'::{"warning" if self.after else "error"}::kvm-runner-cleanup: {msg}', flush=True)


def kill(procs, victims, report, dry):
    for pid, reason in sorted(victims.items()):
        p = procs[pid]
        report.note(f'{"would kill" if dry else "killing"} pid {pid} ({p["comm"]}): {reason}')
        if dry:
            continue
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        except OSError as e:
            report.problem(f'cannot kill pid {pid} ({p["comm"]}): {e}')
    deadline = time.monotonic() + KILL_WAIT
    left = set() if dry else set(victims)
    while left and time.monotonic() < deadline:
        live = read_processes()
        # A zombie holds nothing; its parent or init reaps it.
        left = {pid for pid in left if pid in live and live[pid]['state'] != 'Z'}
        if left:
            time.sleep(0.2)
    for pid in sorted(left):
        report.problem(f'pid {pid} ({procs[pid]["comm"]}) is still running after SIGKILL')


def clean_network(report, dry, killed):
    live = read_processes()
    daemons = sorted(pid for pid, p in live.items() if is_jerboad(p) and not (dry and pid in killed))
    if daemons:
        report.problem(f'a jerboad is still running (pid {", ".join(map(str, daemons))}): bridges, taps and '
                       'nftables tables are left alone while one could own them')
        return
    res = run(['ip', '-details', '-json', 'link', 'show'])
    if res.returncode != 0:
        report.problem(f'ip link show failed: {res.stderr.strip()}')
    else:
        for name in select_links(json.loads(res.stdout or '[]')):
            if dry:
                report.note(f'would remove network device {name}')
                continue
            res = run(['ip', 'link', 'delete', 'dev', name])
            if res.returncode == 0:
                report.note(f'removed network device {name}')
            else:
                report.problem(f'cannot remove network device {name}: {res.stderr.strip()}')
    res = run(['nft', '-json', 'list', 'tables'])
    if res.returncode != 0:
        report.note(f'nftables not listed: {res.stderr.strip()}')
        return
    for family, name in select_tables(json.loads(res.stdout or '{}')):
        if dry:
            report.note(f'would remove nftables table {family} {name}')
            continue
        res = run(['nft', 'delete', 'table', family, name])
        if res.returncode == 0:
            report.note(f'removed nftables table {family} {name}')
        else:
            report.problem(f'cannot remove nftables table {family} {name}: {res.stderr.strip()}')


def check_dns(report):
    res = run(['ss', '-H', '-l', '-n', '-p', '-t', '-u'])
    if res.returncode != 0:
        report.problem(f'ss failed, so the guest DNS address was not checked: {res.stderr.strip()}')
        return
    for holder in dns_holders(res.stdout):
        report.problem(f'the guest DNS port is taken, so jerboad cannot serve 10.53.0.53:53: {holder}. '
                       'This script only removes processes of test runs: stop that one on the runner')


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n\n', 1)[0])
    parser.add_argument('--after', action='store_true', help='run after the tests: report leftovers as warnings')
    parser.add_argument('--dry-run', action='store_true', help='list what would be removed, remove nothing')
    argv = sys.argv[1:] if argv is None else argv
    args = parser.parse_args(argv)
    if not sys.platform.startswith('linux'):
        print('kvm-runner-cleanup: nothing to do outside Linux')
        return 0
    if os.geteuid() != 0 and run(['sudo', '-n', 'true']).returncode == 0:
        os.execvp('sudo', ['sudo', '-n', '--', sys.executable, os.path.abspath(__file__), *argv])
    # A dry run fails nothing: what it finds is what a real run would remove.
    report = Report(args.after or args.dry_run)
    dist = str(Path(__file__).resolve().parents[2] / 'dist')
    procs = read_processes()
    victims, others = select_processes(procs, os.getpid(), dist)
    if others:
        # Not a failure: two runners may share a host. Its daemon may hold
        # the DNS address too, so that is not checked either.
        print(f'::warning::kvm-runner-cleanup: another runner job is running on this host (Runner.Worker pid '
              f'{", ".join(map(str, others))}): nothing is removed, since its test processes look like leftovers')
        return 0
    if os.geteuid() != 0:
        report.note('not root and no passwordless sudo: only this user\'s processes are seen and removed')
    kill(procs, victims, report, args.dry_run)
    clean_network(report, args.dry_run, victims)
    if not args.dry_run:
        check_dns(report)
    if args.dry_run:
        return 0
    if not report.problems:
        report.note(f'runner clean ({len(victims)} leftover process(es) removed)')
    return 0 if args.after or not report.problems else 1


if __name__ == '__main__':
    sys.exit(main())
