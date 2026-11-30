#!/usr/bin/python3
"""Explicitly install the local lifecycle broker. Run as root; does not apply VPNs."""
import os
from pathlib import Path
import subprocess
import tempfile
import stat

UNIT = '''# Managed by quic-lab VPN control installer
[Unit]
Description=QUIC Lab local VPN lifecycle control
After=quic-lab.service
[Service]
Type=simple
User=root
Group=root
ExecStart=/usr/bin/python3 /opt/quic-lab/vpn-control.py
Restart=on-failure
RestartSec=3
RuntimeDirectory=quic-lab-vpn-control
RuntimeDirectoryMode=0750
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=/run/quic-lab-vpn-control
RestrictAddressFamilies=AF_UNIX
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
TimeoutStopSec=310
[Install]
WantedBy=multi-user.target
'''


def atomic(path,data,mode):
    fd,tmp=tempfile.mkstemp(dir=path.parent)
    try:
        with os.fdopen(fd,'wb') as stream:
            os.fchmod(stream.fileno(),mode);stream.write(data);stream.flush();os.fsync(stream.fileno())
        os.replace(tmp,path)
    finally:
        if os.path.exists(tmp):os.unlink(tmp)


def bundle(directory):
    artifacts={}
    for name in ['vpn-control.py','install-vpn-interface.py','vpn-network.py','quic-lab-vpn']:
        path=directory/name
        info=path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_size>128*1024*1024:
            raise ValueError('Unsafe or oversized bundled artifact: '+name)
        artifacts[name]=path.read_bytes()
    if not artifacts['quic-lab-vpn'].startswith(b'\x7fELF'):
        raise ValueError('Bundle must contain the Linux quic-lab-vpn worker binary')
    return artifacts


def check_account_resolution():
    import pwd
    try:
        account=pwd.getpwnam('quic-lab')
        if account.pw_uid==0:raise ValueError('quic-lab must not resolve to root')
        return
    except KeyError:
        pass
    # DynamicUser accounts are absent while all instances are stopped. Verify
    # NSS support now so the socket will become accessible when they start.
    import ctypes
    try:
        ctypes.CDLL('libnss_systemd.so.2')
        lines=Path('/etc/nsswitch.conf').read_text().splitlines()
        for database in ('passwd','group'):
            if not any(line.split('#',1)[0].startswith(database+':') and
                       'systemd' in line.split('#',1)[0].split()[1:] for line in lines):
                raise ValueError('Missing systemd NSS database')
    except (OSError,ValueError):
        raise SystemExit('DynamicUser requires libnss-systemd and systemd entries in /etc/nsswitch.conf passwd/group; install that prerequisite and retry')


def main():
    if os.geteuid()!=0:raise SystemExit('Run as root')
    artifacts=bundle(Path(__file__).resolve().parent)
    check_account_resolution()
    # Keep existing static or DynamicUser accounts and StateDirectory ownership.
    # The broker follows the current quic-lab NSS identity without provisioning users.
    for directory in ['/opt/quic-lab','/etc/quic-lab/interfaces','/opt/quic-lab/interfaces','/var/lib/quic-lab-installer']:
        path=Path(directory)
        if path.is_symlink():raise SystemExit('Unsafe installation directory')
        path.mkdir(mode=0o755 if directory.startswith('/opt/') else 0o700,parents=True,exist_ok=True)
        info=path.stat()
        if info.st_uid!=0 or info.st_mode&0o022:raise SystemExit('Installation directories must be root-owned and non-writable by others')
        if directory.startswith('/opt/'):path.chmod(0o755)
    for filename,payload in artifacts.items():
        atomic(Path('/opt/quic-lab')/filename,payload,0o755)
    unit=Path('/etc/systemd/system/quic-lab-vpn-control.service')
    if unit.exists() and not unit.read_text().startswith('# Managed by quic-lab VPN control installer'):
        raise SystemExit('Refusing to overwrite unmanaged control service')
    atomic(unit,UNIT.encode(),0o644)
    subprocess.run(['/usr/bin/systemctl','daemon-reload'],check=True)
    subprocess.run(['/usr/bin/systemctl','enable',unit.name],check=True)
    subprocess.run(['/usr/bin/systemctl','restart',unit.name],check=True)
    print('Installed VPN control broker; no VPN instances were changed')

if __name__=='__main__':main()
