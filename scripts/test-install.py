"""Exercise the installer offline with system commands mocked and paths isolated."""
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile

root_dir = Path(__file__).resolve().parents[1]
source = root_dir / ('public/install.sh' if (root_dir / 'public/install.sh').exists() else 'scripts/install.sh')
MOCK = '''#!/usr/bin/env python3
import hashlib, json, os, pathlib, shutil, sys, subprocess
name=pathlib.Path(sys.argv[0]).name; args=sys.argv[1:]; root=pathlib.Path(os.environ['FIXTURE'])
with (root/'calls').open('a') as log: log.write(name+' '+ ' '.join(args)+'\\n')
# systemctl is-active: with DAEMON_STOPS set, jerboad is active for its first
# check only, as a daemon that exits while starting.
if name=='systemctl' and args[:1]==['is-active'] and os.environ.get('DAEMON_STOPS'):
    n=root/'is-active-calls'; c=int(n.read_text() or 0) if n.exists() else 0; n.write_text(str(c+1))
    sys.exit(0 if c==0 else 3)
if name=='uname': print(os.environ.get('OS','Linux') if args==['-s'] else os.environ.get('ARCH','x86_64'))
elif name=='id':
    if args==['-u']: print(os.environ.get('UID_MOCK','0'))
    elif args and args[0]=='-gn': print('users')
elif name=='getent':
    if args[0]=='passwd': print('tester:x:1000:1000::'+str(root/'home')+':/bin/bash')
    else: sys.exit(2)
elif name=='curl':
    url=args[-3]; out=pathlib.Path(args[-1])
    if '/releases/' in url and os.environ.get('NO_RELEASE_MANIFEST'): sys.exit(22)
    elif '/releases/' in url and url.endswith('manifest.json') and (root/'release-manifest').exists(): out.write_bytes((root/'release-manifest').read_bytes())
    elif url.endswith(('stable.json','manifest.json')): out.write_bytes((root/'manifest').read_bytes())
    elif '-w' in args:
        # fetch_optional: no -f, the HTTP status on stdout.
        if os.environ.get('INVENTORY_HTTP'): print(os.environ['INVENTORY_HTTP']); sys.exit(0)
        if not (root/'inventory').exists(): print('404'); sys.exit(0)
        out.write_bytes((root/'inventory').read_bytes()); print('200')
    elif url.endswith('/inventory.json.minisig') and not (root/'inventory').exists(): sys.exit(22)
    elif '/releases/' in url and (root/'licenses'/url.rsplit('/',1)[1]).exists():
        out.write_bytes(b'tampered' if os.environ.get('CORRUPT_LICENSE') else (root/'licenses'/url.rsplit('/',1)[1]).read_bytes())
    elif url.endswith('.minisig'): out.write_text('mock signature')
    elif url.startswith('https://github.com/') and os.environ.get('CORRUPT_PINNED'): out.write_bytes(b'tampered')
    elif os.environ.get('FAIL_DOWNLOAD') or (url.endswith('.zst') and os.environ.get('FAIL_ZST')): sys.exit(22)
    elif url.endswith('.zst'): out.write_bytes(b'corrupt' if os.environ.get('CORRUPT') else b'ZST:'+(b'tampered' if os.environ.get('CORRUPT_ZST') else b'binary'))
    else: out.write_bytes(b'corrupt' if os.environ.get('CORRUPT') else b'binary')
elif name=='zstd':
    data=pathlib.Path(args[-1]).read_bytes()
    if not data.startswith(b'ZST:'): sys.exit(1)
    sys.stdout.buffer.write(data[4:])
elif name=='tar':
    out=pathlib.Path(args[args.index('-C')+1]); (out/'spark').write_bytes(b'spark')
elif name=='minisign':
    if os.environ.get('BAD_SIGNATURE') or ('-Q' in args and os.environ.get('BAD_INVENTORY_SIGNATURE')): sys.exit(1)
    # -Q prints the trusted comment: the release inventory's names its version.
    if '-Q' in args: print(os.environ.get('INVENTORY_COMMENT') or 'candidate:7 version:'+json.loads((root/'inventory').read_text())['version'])
elif name=='sw_vers': print(os.environ.get('MACOS_VERSION','26.0'))
elif name in ['pkgutil','spctl']:
    sys.exit(1 if os.environ.get('BAD_PACKAGE_SIGNATURE') else 0)
elif name=='sudo':
    if args[0] in ['install','rm']: sys.exit(subprocess.call(args))
    if args[0]=='installer':
        native=root/'usr/local/libexec/jerboa/bin'; native.mkdir(parents=True,exist_ok=True)
        for binary in ['jerboa','jerboad']:
            p=native/binary; p.write_text('#!/bin/sh\\nexit 0\\n'); p.chmod(0o755)
elif name in ['sha256sum','shasum']:
    digest, file=sys.stdin.read().strip().split('  ',1)
    sys.exit(0 if hashlib.sha256(pathlib.Path(file).read_bytes()).hexdigest()==digest else 1)
elif name=='install':
    mode=0o755; positional=[]; i=0
    while i<len(args):
        if args[i] in ['-o','-g','-m']:
            if args[i]=='-m': mode=int(args[i+1],8)
            i+=2
        elif args[i]=='-d': i+=1
        else: positional.append(args[i]); i+=1
    if '-d' in args:
        for p in positional: pathlib.Path(p).mkdir(parents=True,exist_ok=True)
    else: shutil.copyfile(*positional)
    pathlib.Path(positional[-1]).chmod(mode)
'''

with tempfile.TemporaryDirectory(prefix='jerboa-install-test-') as tmp:
    root=Path(tmp); bin=root/'mocks'; bin.mkdir()
    for name in ['uname','id','getent','curl','zstd','minisign','sha256sum','install','apt-get','systemctl','modprobe','useradd','usermod','groupadd','chown','tar','sw_vers','shasum','pkgutil','spctl','sudo','brew','userdel','groupdel','launchctl']:
        p=bin/name; p.write_text(MOCK); p.chmod(0o755)
    script=source.read_text()
    for path in ['/Applications','/usr/local/bin','/usr/local/share/doc/jerboa','/usr/local/libexec/jerboa','/var/lib/jerboa','/etc/jerboa','/etc/systemd/system','/etc/modules-load.d','/run/systemd/system','/dev/kvm']:
        script=script.replace(path,str(root)+path)
    (root/'etc/systemd/system').mkdir(parents=True)
    (root/'run/systemd/system').mkdir(parents=True)
    digest=hashlib.sha256(b'binary').hexdigest()
    # Spark, the kernel and burrow are pinned in the script: the mocked
    # downloads serve other bytes, pinned here in their place.
    for name in ['SPARK','KERNEL','BURROW']:
        pinned=next(line for line in script.splitlines() if line.startswith(name+'_SHA256='))
        script=script.replace(pinned,name+'_SHA256='+digest)
    runner=root/'install.sh'; runner.write_text(script)
    manifest={'channel':'stable','generated':'2026-10-20T10:00:00Z','components':{key:{'version':'v0.51.2','platforms':{'linux-amd64':{'sha256':digest,'size':len(b'binary')}}} for key in ['cli','daemon']}}
    (root/'manifest').write_text(json.dumps(manifest))
    env={**os.environ,'PATH':str(bin)+os.pathsep+os.environ['PATH'],'FIXTURE':str(root),'SUDO_USER':'tester'}
    for key in ['RELEASE_BASE','JERBOA_PORT']: env.pop(key,None)
    # The installer waits for jerboad to listen on its port: a listener
    # stands in for it.
    daemon=socket.socket(); daemon.bind(('127.0.0.1',0)); daemon.listen(64)
    env['JERBOA_PORT']=str(daemon.getsockname()[1])
    def run(*args, ok=True, **overrides):
        result=subprocess.run(['bash',str(runner),*args],env={**env,**overrides},capture_output=True,text=True)
        assert (result.returncode==0)==ok,result.stdout+result.stderr
        return result
    run('--help')
    for args in [('--version',),('--version','bad/path'),('--wat',),('--version=',)]: run(*args,ok=False)
    run(ok=False,ARCH='aarch64')
    run(ok=False,JERBOA_PORT='99999')
    # Spark needs KVM: without it the installer stops before changing anything.
    (root/'calls').write_text('')
    result=run(ok=False)
    assert '/dev/kvm not present' in result.stderr,result.stderr
    assert 'apt-get' not in (root/'calls').read_text()
    (root/'dev').mkdir()
    (root/'dev/kvm').touch()
    # A daemon that exits before it listens: nothing on its port.
    closed=socket.socket(); closed.bind(('127.0.0.1',0)); closed_port=str(closed.getsockname()[1]); closed.close()
    result=run(ok=False,DAEMON_STOPS='1',JERBOA_PORT=closed_port)
    assert 'jerboad stopped while starting' in result.stderr+result.stdout
    (root/'is-active-calls').unlink()
    run()
    unit=(root/'etc/systemd/system/jerboad.service').read_text()
    # Guest networks are in user space: publishing a low port is the only privilege.
    for key in ['AmbientCapabilities', 'CapabilityBoundingSet']:
        capabilities=next(line.split('=',1)[1].split() for line in unit.splitlines() if line.startswith(key+'='))
        assert capabilities==['CAP_NET_BIND_SERVICE'],capabilities
    # VM resource limits are cgroups in the subtree delegated to the service.
    for line in ['NoNewPrivileges=yes','PrivateTmp=yes','ProtectSystem=full','SupplementaryGroups=kvm','User=jerboa','Delegate=cpu memory']:
        assert line in unit.splitlines(),line
    libexec=root/'usr/local/libexec/jerboa'
    start=next(line for line in unit.splitlines() if line.startswith('ExecStart='))
    for flag,name in [('--spark-bin','spark'),('--jerboa-kernel','jkernel'),('--burrow','burrow')]:
        assert f'{flag} {libexec}/{name}' in start,start
    assert (libexec/'spark').read_bytes()==b'spark' and (libexec/'spark').stat().st_mode & 0o777 == 0o755
    assert (libexec/'jkernel').read_bytes()==b'binary' and (libexec/'jkernel').stat().st_mode & 0o777 == 0o644
    assert (libexec/'burrow').stat().st_mode & 0o777 == 0o755
    token=(root/'etc/jerboa/daemon.env').read_text()
    config=(root/'home/.jerboa/config.toml').read_text()
    assert token.strip().split('=',1)[1] in config
    assert (root/'home/.jerboa/config.toml').stat().st_mode & 0o777 == 0o600
    for args in [('--version','0.51.2'),('--version=v0.51.2',),('--version','latest')]: run(*args)
    assert (root/'etc/jerboa/daemon.env').read_text()==token
    assert (root/'home/.jerboa/config.toml').read_text()==config
    before=(root/'usr/local/bin/jerboa').read_bytes()
    run(ok=False,CORRUPT='1')
    run(ok=False,BAD_SIGNATURE='1')
    run(ok=False,FAIL_DOWNLOAD='1')
    # Spark, the kernel and burrow are refused unless they match their pins.
    result=run(ok=False,CORRUPT_PINNED='1')
    assert 'spark checksum verification failed' in result.stderr,result.stderr
    assert (root/'usr/local/bin/jerboa').read_bytes()==before
    # Signed versions prefer the zstd variant; a corrupt or missing one falls
    # back to the plain binary, which is still checked.
    (root/'calls').write_text('')
    run()
    calls=(root/'calls').read_text()
    packages=[line.split() for line in calls.splitlines() if line.startswith('apt-get ') and ' install ' in line]
    assert packages and not any(name.startswith(('qemu','nftables','iptables')) for p in packages for name in p),packages
    for url in ['/JerboaVM/Spark/releases/download/v0.1.0/spark-x86_64-unknown-linux-musl.tar.gz',
                '/releases/download/v0.2.0/jerboa-kernel-0.2.0-x86_64.boot',
                '/releases/download/v0.2.0/burrow-0.2.0-linux-x86_64']:
        assert url in calls,url
    assert '/cli/v0.51.2/jerboa-linux-amd64.zst' in calls and '/daemon/v0.51.2/jerboad-linux-amd64.zst' in calls
    assert not any(line.split()[-3].endswith('-linux-amd64') for line in calls.splitlines() if line.startswith('curl'))
    for overrides in [dict(CORRUPT_ZST='1'),dict(FAIL_ZST='1')]:
        (root/'calls').write_text('')
        run(**overrides)
        calls=(root/'calls').read_text()
        assert any(line.split()[-3].endswith('/jerboa-linux-amd64') for line in calls.splitlines() if line.startswith('curl'))
        assert (root/'usr/local/bin/jerboa').read_bytes()==b'binary'
    # Versions other than the current stable one are checked against the
    # signed manifest published with that release.
    run('--version','0.51.1',ok=False,NO_RELEASE_MANIFEST='1')
    run('--version','0.51.1',ok=False)
    pinned={'channel':'stable','generated':'2026-09-01T10:00:00Z','components':{key:{'version':'v0.51.1','platforms':{'linux-amd64':{'sha256':digest,'size':len(b'binary')}}} for key in ['cli','daemon']}}
    # Candidates are signed with the release key too: a pinned version's
    # manifest must be signed for the stable channel, however old it is.
    for channel in ['candidate',None]:
        (root/'release-manifest').write_text(json.dumps({**pinned,'channel':channel}))
        (root/'calls').write_text('')
        result=run('--version','0.51.1',ok=False)
        assert 'not signed for the stable channel' in result.stderr,result.stderr
        assert 'linux-amd64' not in (root/'calls').read_text()
    (root/'release-manifest').write_text(json.dumps(pinned))
    run('--version','0.51.1',ok=False,CORRUPT='1')
    run('--version','0.51.1',ok=False,BAD_SIGNATURE='1')
    (root/'calls').write_text('')
    run('--version','0.51.1')
    calls=(root/'calls').read_text()
    assert '/releases/v0.51.1/manifest.json.minisig' in calls
    assert '/cli/v0.51.1/jerboa-linux-amd64' in calls
    (root/'release-manifest').unlink()
    assert 'systemctl restart jerboad.service' in calls
    # The stable manifest must be signed for the stable channel, and no older
    # than the newest one already installed from this origin.
    state=root/'etc/jerboa/release-state.json'
    assert json.loads(state.read_text())=={'https://releases.jerboa.dev stable':'2026-10-20T10:00:00Z'}
    def serve(**fields):
        (root/'manifest').write_text(json.dumps({**manifest,**fields}))
    for fields in [dict(channel='beta'),dict(channel=None),dict(generated=None),dict(generated='yesterday'),
                   dict(generated='2026-10-19T10:00:00Z')]:
        serve(**fields)
        (root/'calls').write_text('')
        result=run(ok=False)
        assert 'linux-amd64' not in (root/'calls').read_text(),result.stderr
    serve(generated='2026-10-22T10:00:00Z')
    run()
    assert json.loads(state.read_text())=={'https://releases.jerboa.dev stable':'2026-10-22T10:00:00Z'}
    serve(generated='2026-10-20T10:00:00Z')
    run(ok=False)
    # A released installer refuses manifests older than its own release.
    state.unlink()
    released=root/'released.sh'
    released.write_text(runner.read_text().replace('MIN_GENERATED=""','MIN_GENERATED="2026-10-21T00:00:00Z"'))
    result=subprocess.run(['bash',str(released)],env=env,capture_output=True,text=True)
    assert result.returncode!=0 and 'older than this installer' in result.stderr,result.stderr
    serve(generated='2026-10-22T10:00:00Z')
    result=subprocess.run(['bash',str(released)],env=env,capture_output=True,text=True)
    assert result.returncode==0,result.stderr
    # License texts: a release that publishes none (no inventory, as above)
    # installs without them; one that does installs the files its signed
    # inventory lists, each checked against it, and refuses anything else
    # before changing the system.
    docs=root/'usr/local/share/doc/jerboa'
    assert not docs.exists()
    (root/'licenses').mkdir()
    texts={'LICENSE':b'Apache License','NOTICE':b'Jerboa notice','THIRD_PARTY_LICENSES-go.txt':b'Go module licenses'}
    for name,text in texts.items(): (root/'licenses'/name).write_bytes(text)
    def inventory(version='v0.51.2',names=tuple(texts)):
        (root/'inventory').write_text(json.dumps({'version':version,'run_id':'7','assets':{
            f'releases/v0.51.2/{n}':{'sha256':hashlib.sha256(texts[n]).hexdigest(),'size':len(texts[n])} for n in names}}))
    inventory(names=('LICENSE',))
    run()
    assert sorted(p.name for p in docs.iterdir())==['LICENSE'] and (docs/'LICENSE').read_bytes()==texts['LICENSE']
    inventory()
    (root/'calls').write_text('')
    run()
    for name,text in texts.items():
        assert (docs/name).read_bytes()==text,name
        assert (docs/name).stat().st_mode & 0o777 == 0o644
    assert '/releases/v0.51.2/inventory.json.minisig' in (root/'calls').read_text()
    before=(root/'usr/local/bin/jerboa').stat().st_mtime_ns
    for overrides,error in [(dict(CORRUPT_LICENSE='1'),'checksum verification failed'),
                            (dict(BAD_INVENTORY_SIGNATURE='1'),'inventory signature verification failed'),
                            # An outage is not an absent inventory.
                            (dict(INVENTORY_HTTP='503'),'HTTP 503 from'),
                            (dict(INVENTORY_COMMENT='candidate:7 version:v0.51.1'),'not signed for v0.51.2'),
                            (dict(INVENTORY_COMMENT='timestamp:1700000000'),'not signed for v0.51.2')]:
        result=run(ok=False,**overrides)
        assert error in result.stderr,(overrides,result.stderr)
    inventory(version='v0.51.1')
    result=run(ok=False,INVENTORY_COMMENT='candidate:7 version:v0.51.2')
    assert 'not the one of v0.51.2' in result.stderr,result.stderr
    inventory()
    assert (root/'usr/local/bin/jerboa').stat().st_mtime_ns==before
    for name,text in texts.items(): assert (docs/name).read_bytes()==text,name
    # Uninstall: --keep-data removes the programs and the service only; a plain
    # uninstall removes the data, the service user and the CLI configuration.
    for args in [('--keep-data',),('--uninstall','--version','0.51.2')]: run(*args,ok=False)
    run('--uninstall',ok=False,UID_MOCK='1000')
    assert (root/'usr/local/bin/jerboa').exists()
    (root/'var/lib/jerboa/.jerboa/images').mkdir(parents=True)
    (root/'home/other').mkdir(); (root/'home/other/file').write_text('keep')
    (root/'calls').write_text('')
    run('--uninstall','--keep-data')
    calls=(root/'calls').read_text()
    assert 'systemctl disable --now jerboad.service' in calls and 'userdel' not in calls
    for gone in ['usr/local/bin/jerboa','usr/local/bin/jerboad','usr/local/libexec/jerboa','etc/systemd/system/jerboad.service','etc/modules-load.d/jerboa-kvm.conf','usr/local/share/doc/jerboa']:
        assert not (root/gone).exists(),gone
    for kept in ['var/lib/jerboa/.jerboa/images','etc/jerboa/daemon.env','home/.jerboa/config.toml']:
        assert (root/kept).exists(),kept
    run()
    assert (root/'etc/jerboa/daemon.env').read_text()==token
    (root/'calls').write_text('')
    run('--uninstall')
    calls=(root/'calls').read_text()
    assert 'userdel jerboa' in calls and 'apt-get' not in calls and 'curl' not in calls
    for gone in ['usr/local/bin/jerboa','usr/local/bin/jerboad','usr/local/libexec/jerboa','etc/systemd/system/jerboad.service','var/lib/jerboa','etc/jerboa','home/.jerboa','usr/local/share/doc/jerboa']:
        assert not (root/gone).exists(),gone
    assert (root/'home/other/file').read_text()=='keep'
    assert (root/'usr/local/bin').is_dir()
    run('--uninstall')
    print('PASS: uninstall with and without data, twice, root required.')
    print('PASS: version parsing, latest/pinned URLs, signed historical manifests, zstd variants with fallback, platform checks, KVM required, Spark/kernel/burrow pinned, unprivileged unit with delegated cgroups, upgrades, token preservation, signature/checksum/download failures, channel and freshness, license texts checked against the signed inventory.')

    manifest['components']['macos']={'version':'v0.51.2','platforms':{'darwin-arm64':{
        'sha256':digest,'url':'https://releases.jerboa.dev/macos/v0.51.2/jerboa-0.51.2-macos-arm64.pkg'}}}
    (root/'manifest').write_text(json.dumps(manifest))
    env.update(OS='Darwin', ARCH='arm64', UID_MOCK='501', HOME=str(root/'home'))
    (root/'calls').write_text('')
    run()
    run('--version','0.51.2')
    calls=(root/'calls').read_text()
    assert '/macos/v0.51.2/jerboa-0.51.2-macos-arm64.pkg' in calls
    assert '/releases/v0.51.2/manifest.json.minisig' in calls
    assert 'sudo installer -pkg' in calls
    assert 'apt-get' not in calls and 'systemctl' not in calls
    assert '/libexec/jerboa/bin/jerboa' in (root/'usr/local/bin/jerboa').read_text()
    for overrides in [dict(ARCH='x86_64'),dict(MACOS_VERSION='15.0'),dict(UID_MOCK='0'),
                      dict(CORRUPT='1'),dict(BAD_SIGNATURE='1'),
                      dict(FAIL_DOWNLOAD='1'),dict(BAD_PACKAGE_SIGNATURE='1')]:
        (root/'calls').write_text('')
        run(ok=False,**overrides)
        assert 'sudo installer' not in (root/'calls').read_text()
    run('--version','0.51.1',ok=False)
    # Latest is checked for channel and freshness; the state is shared with the CLI.
    mac_state=root/'home/.jerboa/release-state.json'
    assert json.loads(mac_state.read_text())=={'https://releases.jerboa.dev stable':'2026-10-20T10:00:00Z'}
    for fields in [dict(channel='beta'),dict(generated='2026-10-19T10:00:00Z')]:
        serve(**fields)
        (root/'calls').write_text('')
        run(ok=False)
        assert 'sudo installer' not in (root/'calls').read_text()
    # A pinned version is checked against its own release manifest instead,
    # for its channel but not its age.
    run('--version','0.51.2')
    for channel in ['candidate',None]:
        serve(channel=channel)
        (root/'calls').write_text('')
        result=run('--version','0.51.2',ok=False)
        assert 'not signed for the stable channel' in result.stderr,result.stderr
        assert 'sudo installer' not in (root/'calls').read_text()
    serve()
    manifest['components'].pop('macos')
    (root/'manifest').write_text(json.dumps(manifest))
    run(ok=False)
    # Uninstall removes this script's wrappers, bundle and data, but leaves
    # commands it did not write and, with Jerboa Desktop installed, the data.
    serve(); manifest['components']['macos']={'version':'v0.51.2','platforms':{'darwin-arm64':{
        'sha256':digest,'url':'https://releases.jerboa.dev/macos/v0.51.2/jerboa-0.51.2-macos-arm64.pkg'}}}
    (root/'manifest').write_text(json.dumps(manifest))
    run()
    run('--uninstall',ok=False,UID_MOCK='0')
    (root/'Applications/Jerboa Desktop.app').mkdir(parents=True)
    foreign=root/'usr/local/bin/jerboad'; foreign.write_text("#!/bin/sh\n# Managed by Jerboa Desktop\nexec '/Applications/Jerboa Desktop.app/Contents/Resources/bin/jerboad' \"$@\"\n")
    (root/'calls').write_text('')
    run('--uninstall')
    calls=(root/'calls').read_text()
    assert 'launchctl' not in calls and 'pkgutil --forget dev.jerboa.spark' in calls
    assert not (root/'usr/local/bin/jerboa').exists() and foreign.exists()
    assert not (root/'usr/local/libexec/jerboa').exists()
    assert (root/'home/.jerboa').exists()
    (root/'Applications/Jerboa Desktop.app').rmdir()
    (root/'calls').write_text('')
    run('--uninstall')
    assert 'launchctl bootout gui/501/dev.jerboa.daemon' in (root/'calls').read_text()
    assert not (root/'home/.jerboa').exists() and foreign.exists()
    assert (root/'home/other/file').read_text()=='keep'
    print('PASS: macOS uninstall, Jerboa Desktop left alone.')
    print('PASS: macOS platform/version detection, signed latest/pinned package, native wrappers, fail-closed verification before installation.')
