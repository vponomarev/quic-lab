#!/usr/bin/python3
"""Root-only, bounded local VPN lifecycle broker. No secret state is returned."""
import ipaddress
import json
import os
from pathlib import Path
import re
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import time

SOCKET = '/run/quic-lab-vpn-control/control.sock'
CATALOG = Path('/var/lib/quic-lab/interfaces/catalog.json')
PROJECTIONS = Path('/etc/quic-lab/interfaces')
MAX_REQUEST = 16384
ACTIONS = {'apply', 'start', 'stop', 'restart', 'status'}
FIELDS = {'id','protocol','namespace','interface','endpoint','address','dns','allowed_ips','mtu','transport','listen_port','client_allowed_ips','keepalive','client_prefix'}


def validate(c):
    if not isinstance(c, dict) or set(c) - FIELDS:
        raise ValueError('Invalid configuration fields')
    for key in ('id', 'namespace', 'interface'):
        limit = 14 if key == 'interface' else 23
        if not isinstance(c.get(key), str) or not re.fullmatch(r'[a-z][a-z0-9-]{0,'+str(limit)+'}', c[key]):
            raise ValueError('Invalid resource name')
    if c['interface'] in ('lo','uplink0') or c.get('protocol') not in ('wg','awg'):
        raise ValueError('Invalid interface or protocol')
    if not isinstance(c.get('endpoint'),str) or not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}:[0-9]{1,5}',c['endpoint']):
        raise ValueError('Invalid endpoint')
    if not 1 <= int(c['endpoint'].rsplit(':',1)[1]) <= 65535:
        raise ValueError('Invalid port')
    for key, low, high, default in [('mtu',1280,1420,0),('listen_port',0,65535,0),('keepalive',0,65535,25),('client_prefix',0,32,0)]:
        value=c.get(key,default)
        if type(value) is not int or not low <= value <= high:
            raise ValueError('Invalid numeric configuration')
    address=ipaddress.IPv4Interface(c['address'])
    if not 16 <= address.network.prefixlen <= 29 or address.ip in (address.network.network_address,address.network.broadcast_address):
        raise ValueError('Invalid pool')
    ipaddress.IPv4Address(c['dns'])
    transit=ipaddress.IPv4Network(c['transport'])
    if transit.prefixlen != 30 or not transit.subnet_of(ipaddress.IPv4Network('169.254.0.0/16')) or transit.overlaps(address.network):
        raise ValueError('Invalid transport')
    for key in ('allowed_ips','client_allowed_ips'):
        routes=c.get(key,[])
        if not isinstance(routes,list) or len(routes)>256 or (key=='allowed_ips' and not routes):
            raise ValueError('Invalid routes')
        for route in routes:
            if not isinstance(route,str): raise ValueError('Invalid route')
            (ipaddress.IPv4Network if key=='allowed_ips' else ipaddress.ip_network)(route,strict=False)
    return c


def read_json(path, trusted=False):
    fd=os.open(path,os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd,'rb') as stream:
        info=os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size>1048576:
            raise ValueError('Invalid configuration file')
        if trusted and (info.st_uid != 0 or info.st_mode & 0o022):
            raise ValueError('Unsafe installed configuration')
        data=stream.read(1048577)
        if len(data)>1048576: raise ValueError('Configuration too large')
        return json.loads(data)


def run(argv, check=True):
    # Never relay subprocess output: validation may involve secret state.
    return subprocess.run(argv,check=check,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,
                          timeout=300,env={'PATH':'/usr/sbin:/usr/bin:/sbin:/bin','LANG':'C'})


def installer_command(c, source):
    # This unit has the same host-network authority as the fixed network helper.
    # Mount-namespace sandboxing would prevent cleanup of host netns mounts.
    # Never accept a command, property, unit name or path from the wire.
    validate(c)
    return ['/usr/bin/systemd-run','--quiet','--wait','--collect','--service-type=exec',
            '--unit=quic-lab-vpn-install-'+c['id'],
            '--property=RuntimeMaxSec=240','--property=TimeoutStopSec=15',
            '--property=KillMode=control-group','--property=NoNewPrivileges=yes',
            '--property=UMask=0077','--property=TasksMax=64','--property=MemoryMax=512M',
            '--property=RestrictAddressFamilies=AF_UNIX AF_NETLINK AF_INET AF_INET6',
            '--property=CapabilityBoundingSet=CAP_SYS_ADMIN CAP_NET_ADMIN CAP_NET_RAW CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_FOWNER CAP_CHOWN CAP_SETUID CAP_SETGID CAP_SYS_PTRACE',
            '--property=StandardOutput=null','--property=StandardError=null',
            '/usr/bin/python3','/opt/quic-lab/install-vpn-interface.py','--admin-config',str(source),
            '--instance',c['id'],'--transport',c['transport'],'--binary','/opt/quic-lab/quic-lab-vpn']


def execute(request):
    if not isinstance(request,dict) or set(request) != {'action','config'} or request['action'] not in ACTIONS:
        raise ValueError('Unsupported request')
    action=request['action']; c=validate(request['config'])
    try:
        catalog=read_json(CATALOG)
    except (OSError,ValueError):
        if action!='stop': raise
        catalog=[]
    if not isinstance(catalog,list) or len(catalog)>256:
        raise ValueError('Invalid catalog')
    matches=[entry for entry in catalog if isinstance(entry,dict) and entry.get('id')==c['id']]
    desired=len(matches)==1 and matches[0]==c
    try:
        installed=read_json(PROJECTIONS/(c['id']+'.json'),trusted=True)
    except FileNotFoundError:
        installed=None
    existing=isinstance(installed,dict) and installed.get('instance')==c
    if action=='apply':
        if not desired: raise ValueError('Configuration does not match catalog')
    elif action=='stop':
        if not existing and not desired: raise ValueError('Configuration does not match installed or desired instance')
    elif not desired or (action in ('start','restart') and not existing):
        raise ValueError('Apply current configuration first')
    worker='quic-lab-vpn-worker-'+c['id']+'.service'
    network='quic-lab-vpn-network-'+c['id']+'.service'
    if action in ('apply','start','restart'):
        # The installer owns preflight, durable rollback, and fresh-worker readiness.
        with tempfile.TemporaryDirectory(prefix='apply-',dir='/run/quic-lab-vpn-control') as directory:
            source=Path(directory)/'admin.json'
            source.write_text(json.dumps({'data_dir':'/var/lib/quic-lab','vpn_interfaces':[c]}))
            source.chmod(0o600)
            run(installer_command(c,source))
    elif action=='stop':
        run(['/usr/bin/systemctl','stop',worker])
        run(['/usr/bin/systemctl','stop',network])
    active=run(['/usr/bin/systemctl','is-active','--quiet',worker],check=False).returncode==0
    return {'active':active,'state':'active' if active else 'inactive','message':''}


def authorized(conn, uid):
    _, peer_uid, _=struct.unpack('3i',conn.getsockopt(socket.SOL_SOCKET,socket.SO_PEERCRED,12))
    return peer_uid==uid


def receive(conn):
    data=bytearray()
    deadline=time.monotonic()+3
    while True:
        remaining=deadline-time.monotonic()
        if remaining<=0: raise TimeoutError('Request deadline exceeded')
        current=conn.gettimeout()
        conn.settimeout(min(current,remaining) if current is not None else remaining)
        chunk=conn.recv(min(4096,MAX_REQUEST+1-len(data)))
        if not chunk: raise ValueError('Incomplete request')
        data.extend(chunk)
        if len(data)>MAX_REQUEST: raise ValueError('Request too large')
        if b'\n' in data:
            line,tail=bytes(data).split(b'\n',1)
            if tail: raise ValueError('Only one request is permitted')
            return json.loads(line)


def socket_permissions(account):
    # DynamicUser may disappear or change UID/GID across service restarts.
    # Permissions restrict reachability; fresh SO_PEERCRED validation is authoritative.
    gid=account.pw_gid if account is not None else 0
    os.chown(Path(SOCKET).parent,0,gid)
    os.chmod(Path(SOCKET).parent,0o750 if account is not None else 0o700)
    os.chown(SOCKET,0,gid)
    os.chmod(SOCKET,0o660 if account is not None else 0o600)


def main():
    import pwd
    if os.geteuid()!=0: raise SystemExit('Root required')
    os.umask(0o077)
    directory=Path(SOCKET).parent
    directory.mkdir(mode=0o700,exist_ok=True)
    if Path(SOCKET).exists():
        if not stat.S_ISSOCK(os.lstat(SOCKET).st_mode): raise SystemExit('Unsafe socket path')
        os.unlink(SOCKET)
    with socket.socket(socket.AF_UNIX,socket.SOCK_STREAM) as server:
        server.bind(SOCKET)
        server.listen(8)
        server.settimeout(1)
        # Single in-flight operation serializes lifecycle changes, with bounded backlog.
        while True:
            try: account=pwd.getpwnam('quic-lab')
            except KeyError: account=None
            if account is not None and account.pw_uid==0: account=None
            socket_permissions(account)
            try: conn,_=server.accept()
            except socket.timeout: continue
            with conn:
                conn.settimeout(3)
                try:
                    uid=pwd.getpwnam('quic-lab').pw_uid
                    if uid==0 or not authorized(conn,uid):
                        raise ValueError('Unauthorized peer')
                    result=execute(receive(conn))
                except Exception as error:
                    print('VPN control failure: '+type(error).__name__,file=sys.stderr,flush=True)
                    result={'active':False,'state':'error','message':'VPN control operation failed; check service journal','error':'VPN control request rejected or operation failed'}
                try: conn.sendall(json.dumps(result).encode()+b'\n')
                except (OSError,TimeoutError): pass

if __name__=='__main__': main()
