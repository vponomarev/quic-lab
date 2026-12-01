#!/usr/bin/env python3
"""Real systemd acceptance ONLY on an explicitly prepared disposable Linux VM.

Copy a release and this script to /opt/quic-lab in the VM. Install systemd,
python3, iproute2, iptables, procps, libnss-systemd and /dev/net/tun support.
Provision /etc/quic-lab-test-vm containing 'quic-lab disposable acceptance VM'.
The test changes system services and networking; never mark a shared host.
There is deliberately no Docker launcher: containers share the host kernel.
Uses synthetic RFC7748 keys. Destroy the disposable VM after testing.
"""
import argparse
import base64
import datetime
import hashlib
import json
import os
from pathlib import Path
import subprocess
import time

ROOT = Path('/opt/quic-lab')
DATA = Path('/var/lib/quic-lab/interfaces')
ADMIN = Path('/etc/quic-lab/admin.json')

def run(*args, check=True, timeout=120):
    result = subprocess.run([str(x) for x in args], capture_output=True, text=True, timeout=timeout)
    if check and result.returncode:
        raise RuntimeError(f'{args}: {result.stdout} {result.stderr}')
    return result

def systemctl(*args, **kwargs):
    return run('systemctl', *args, **kwargs)

def pid(name):
    return int(systemctl('show', '--property=MainPID', '--value', 'quic-lab-vpn-worker-' + name).stdout.strip())

def ready(name, since=0):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            value = json.loads((DATA / (name + '.status.json')).read_text())
            updated = datetime.datetime.fromisoformat(value['Updated'].replace('Z', '+00:00')).timestamp()
            if value['PID'] == pid(name) and value['PID'] > 0 and updated >= since:
                return value['PID']
        except (OSError, ValueError, KeyError):
            pass
        time.sleep(0.1)
    raise AssertionError('No fresh real systemd worker status: ' + name)

def install(instance, binary=None, timeout=15, check=True):
    return run('python3', ROOT / 'install-vpn-interface.py', '--admin-config', ADMIN,
               '--instance', instance['id'], '--transport', instance['transport'],
               '--binary', binary or ROOT / 'quic-lab-vpn', '--readiness-timeout', str(timeout), check=check)

def configs():
    return [dict(id='accept-' + protocol, protocol=protocol, namespace='ql-accept-' + protocol,
                 interface='wg0', endpoint=f'vpn.example:{53090 + n}', listen_port=54090 + n,
                 address='10.98.0.1/24', dns='1.1.1.1', allowed_ips=['0.0.0.0/0'], mtu=1280,
                 transport=f'169.254.{241 + n}.0/30') for n, protocol in enumerate(('wg', 'awg'))]

def setup(instances):
    require_disposable_vm()
    if Path('/proc/1/comm').read_text().strip() != 'systemd':
        raise RuntimeError('systemd must be PID 1 in the disposable VM')
    if ADMIN.exists() or DATA.exists():
        raise RuntimeError('Refusing to overwrite an existing installation; use a fresh container')
    DATA.mkdir(parents=True, mode=0o700)
    ADMIN.parent.mkdir(parents=True)
    ADMIN.write_text(json.dumps({'data_dir': '/var/lib/quic-lab', 'vpn_interfaces': instances}))
    private = base64.b64encode(bytes.fromhex('77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a')).decode()
    public = base64.b64encode(bytes.fromhex('8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a')).decode()
    for i in instances:
        state = {'version': 1, 'protocol': i['protocol'], 'identity': {'private': private, 'public': public, 'headers': [101, 102, 103, 104]}, 'peers': []}
        if i['protocol'] == 'awg':
            state['parameters'] = {'jc': 5, 'jmin': 50, 'jmax': 1000, 's1': 134, 's2': 90}
        path = DATA / (i['id'] + '.json')
        path.write_text(json.dumps(state))
        path.chmod(0o600)

def require_disposable_vm(marker=Path('/etc/quic-lab-test-vm')):
    try:
        if marker.read_text() != 'quic-lab disposable acceptance VM\n':
            raise RuntimeError('Invalid disposable VM marker')
    except OSError as error:
        raise RuntimeError('Refusing to run without an explicitly provisioned disposable VM marker') from error
    if os.geteuid() != 0:
        raise RuntimeError('Acceptance requires root inside a disposable VM')
    if run('systemd-detect-virt', '--container', '--quiet', check=False).returncode == 0:
        raise RuntimeError('Container acceptance is disabled; use a disposable VM')
    if run('systemd-detect-virt', '--vm', '--quiet', check=False).returncode != 0:
        raise RuntimeError('No supported virtual machine detected')


def protected_legacy_egress(instance):
    # Model the existing legacy AWG output-interface deny before adding a new
    # instance: its guard must still win after the new early FORWARD hook.
    legacy = "ql-legacy-guard"
    host = "ql-awg0"
    run("ip", "netns", "add", legacy)
    listener = None
    guarded = False
    try:
        run("ip", "link", "add", host, "type", "veth", "peer", "name", "leg0", "netns", legacy)
        run("ip", "addr", "add", "198.18.25.1/30", "dev", host)
        run("ip", "link", "set", host, "up")
        run("ip", "-n", legacy, "addr", "add", "198.18.25.2/30", "dev", "leg0")
        run("ip", "-n", legacy, "link", "set", "leg0", "up")
        run("ip", "-n", legacy, "link", "set", "lo", "up")
        run("ip", "-n", legacy, "route", "add", "default", "via", "198.18.25.1")
        server = "import socket; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.bind(('198.18.25.2',55333)); print('ready',flush=True); exec('while True: octets,peer=s.recvfrom(1024); s.sendto(octets,peer)')"
        listener = subprocess.Popen(["ip", "netns", "exec", legacy, "python3", "-u", "-c", server], stdout=subprocess.PIPE, text=True)
        assert listener.stdout.readline().strip() == "ready"
        # Insert immediately AFTER this instance's early jump, as it would be
        # after a new start inserts at position 1 above an existing guard.
        chain = "QLV_" + hashlib.sha256(instance["id"].encode()).hexdigest()[:8]
        rules = [line for line in run("iptables", "-w", "-S", "FORWARD").stdout.splitlines() if line.startswith("-A FORWARD ")]
        position = next(n + 2 for n, line in enumerate(rules) if line == "-A FORWARD -j " + chain)
        run("iptables", "-w", "-I", "FORWARD", str(position), "-o", host, "-j", "DROP")
        guarded = True
        client = "import socket; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.settimeout(.5); s.sendto(b'guard-probe',('198.18.25.2',55333)); assert s.recv(1024)==b'guard-probe'"
        blocked = run("ip", "netns", "exec", instance["namespace"], "python3", "-c", client, check=False)
        assert blocked.returncode != 0, "new VPN bypassed existing legacy egress DROP"
        run("iptables", "-w", "-D", "FORWARD", "-o", host, "-j", "DROP")
        guarded = False
        run("ip", "netns", "exec", instance["namespace"], "python3", "-c", client)
        print("PASS existing legacy egress DROP blocks new VPN traffic; control path works without guard", flush=True)
    finally:
        if guarded:
            run("iptables", "-w", "-D", "FORWARD", "-o", host, "-j", "DROP", check=False)
        if listener is not None:
            listener.terminate()
            listener.wait(timeout=5)
        run("ip", "link", "delete", host, check=False)
        run("ip", "netns", "delete", legacy, check=False)


def broker_acceptance(instances):
    first, sibling = instances
    # Keep one worker alive as the DynamicUser identity owner throughout requests.
    systemctl("start", "quic-lab-vpn-worker-" + sibling["id"])
    sibling_pid = ready(sibling["id"])
    (DATA / "catalog.json").write_text(json.dumps(instances))
    run("python3", ROOT / "install-vpn-control.py")
    request_code = """import json,os,pwd,socket,sys
if sys.argv[1] == 'authorized':
 a=pwd.getpwnam('quic-lab');os.setgroups([]);os.setgid(a.pw_gid);os.setuid(a.pw_uid)
s=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM);s.settimeout(90)
s.connect('/run/quic-lab-vpn-control/control.sock')
s.sendall(sys.argv[2].encode()+b'\\n')
data=b''
while not data.endswith(b'\\n'):
 part=s.recv(4096)
 if not part:break
 data+=part
print(data.decode())
"""
    def request(action, config=first, authorized=True):
        payload = json.dumps({"action": action, "config": config})
        result = run("python3", "-c", request_code, "authorized" if authorized else "root", payload)
        return json.loads(result.stdout)
    deadline = time.monotonic() + 5
    socket_path = Path('/run/quic-lab-vpn-control/control.sock')
    import pwd
    while time.monotonic() < deadline:
        if socket_path.exists() and socket_path.stat().st_gid == pwd.getpwnam('quic-lab').pw_gid:
            break
        time.sleep(0.1)
    denied = request('status', authorized=False)
    assert denied.get('error'), denied
    mismatch = dict(first, endpoint='vpn.example:59999')
    assert request('apply', mismatch).get('error')
    print('PASS real broker denies wrong SO_PEERCRED UID and catalog mismatch', flush=True)
    # An inactive oneshot with live journaled resources is a supported recovery
    # case. A sandbox-inherited cleanup subprocess cannot pass this assertion.
    run('python3', ROOT / 'vpn-network.py', 'start', '--config',
        Path('/etc/quic-lab/interfaces') / (first['id'] + '.json'))
    assert systemctl('is-active', '--quiet', 'quic-lab-vpn-network-' + first['id'], check=False).returncode != 0
    applied = request('apply')
    assert not applied.get('error') and applied['active'], applied
    ready(first['id'])
    assert pid(sibling['id']) == sibling_pid
    stopped = request('stop')
    assert not stopped.get('error') and not stopped['active'], stopped
    assert not Path('/run/netns', first['namespace']).exists()
    assert not Path('/run/quic-lab-vpn', first['id'] + '.json').exists()
    assert pid(sibling['id']) == sibling_pid
    print('PASS sandboxed broker Apply recovers stale journal and Stop cleans only selected instance', flush=True)
    systemctl('stop', 'quic-lab-vpn-worker-' + sibling['id'])
    systemctl('stop', 'quic-lab-vpn-network-' + sibling['id'])
    systemctl('stop', 'quic-lab-vpn-control')


def main():
    instances = configs()
    setup(instances)
    first, sibling = instances
    for i in instances:
        install(i)
        ready(i['id'])
    sibling_pid = pid(sibling['id'])
    assert sibling_pid > 0
    assert run('getent', 'passwd', 'quic-lab').returncode == 0
    # The worker resolves through NSS without provisioning a static passwd entry.
    assert not any(line.startswith('quic-lab:') for line in Path('/etc/passwd').read_text().splitlines())
    print('PASS two isolated real WG/AWG workers with shared DynamicUser state', flush=True)
    protected_legacy_egress(sibling)
    cfg = Path('/etc/quic-lab/interfaces') / (first['id'] + '.json')
    unit = Path('/etc/systemd/system/quic-lab-vpn-worker-' + first['id'] + '.service')
    before = cfg.read_bytes(), unit.read_bytes()
    before_pid = pid(first['id'])
    bad = ROOT / 'bad-worker'
    bad.write_text('#!/bin/sh\nexit 1\n')
    bad.chmod(0o755)
    assert install(first, bad, check=False).returncode != 0
    assert pid(first['id']) == before_pid and pid(sibling['id']) == sibling_pid
    assert (cfg.read_bytes(), unit.read_bytes()) == before
    print('PASS invalid binary rejected before changing either worker', flush=True)
    sleepy = ROOT / 'sleepy-worker'
    sleepy.write_text('#!/bin/sh\nif [ "$1" = "--check-config" ]; then exit 0; fi\nexec /bin/sleep 120\n')
    sleepy.chmod(0o755)
    since = time.time()
    failed = install(first, sleepy, timeout=2, check=False)
    assert failed.returncode != 0, 'unready binary incorrectly accepted'
    assert 'No fresh worker status' in failed.stderr, failed.stderr
    ready(first['id'], since)
    assert (cfg.read_bytes(), unit.read_bytes()) == before
    assert pid(sibling['id']) == sibling_pid
    assert not (Path('/var/lib/quic-lab-installer') / first['id'] / 'transaction.json').exists()
    print('PASS readiness timeout rolls back config/unit/release while sibling PID stays stable', flush=True)
    since = time.time()
    systemctl('restart', 'quic-lab-vpn-worker-' + first['id'])
    ready(first['id'], since)
    assert pid(sibling['id']) == sibling_pid
    print('PASS independent real systemd worker restart', flush=True)
    for i in instances:
        systemctl('stop', 'quic-lab-vpn-worker-' + i['id'])
        systemctl('stop', 'quic-lab-vpn-network-' + i['id'])
        assert not Path('/run/netns', i['namespace']).exists()
        assert not Path('/run/quic-lab-vpn', i['id'] + '.json').exists()
        tag = hashlib.sha256(i['id'].encode()).hexdigest()[:8]
        assert run('ip', 'link', 'show', 'qv' + tag, check=False).returncode != 0
        for table in ('filter', 'nat'):
            assert run('iptables', '-w', '-t', table, '-S', 'QLV_' + tag, check=False).returncode != 0
        if i is first:
            assert pid(sibling['id']) == sibling_pid
    print('PASS complete owned network cleanup and sibling independence', flush=True)
    broker_acceptance(instances)

if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.parse_args()
    require_disposable_vm()
    try:
        main()
    except BaseException:
        print(run('journalctl', '--no-pager', '-n', '90', check=False).stdout, flush=True)
        raise
