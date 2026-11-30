#!/usr/bin/env python3
"""Create isolated WG/AWG ingress networks. Own only recorded resources."""
import argparse
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess

def validated(c):
 i=c["instance"]
 for k in ("id","namespace"):
  if not re.fullmatch(r"[a-z][a-z0-9-]{0,23}",i[k]):raise ValueError("Invalid "+k)
 if not re.fullmatch(r"[a-z][a-z0-9-]{0,14}",i["interface"]) or i["interface"] in ("lo","uplink0"):raise ValueError("Invalid interface")
 if i["protocol"] not in ("wg","awg"):raise ValueError("Invalid protocol")
 subnet=ipaddress.IPv4Interface(i["address"]).network
 transit=ipaddress.IPv4Network(c["transport"])
 if transit.prefixlen!=30 or not transit.subnet_of(ipaddress.IPv4Network("169.254.0.0/16")) or transit.overlaps(subnet):raise ValueError("transport must be a distinct link-local /30")
 port=int(i["endpoint"].rsplit(":",1)[1])
 listen_port=int(i.get("listen_port") or port)
 if not 1<=listen_port<=65535:raise ValueError("Invalid listen_port")
 if not 1<=port<=65535:raise ValueError("Invalid endpoint port")
 if not i["allowed_ips"]:raise ValueError("Missing allowed_ips")
 for x in i["allowed_ips"]:ipaddress.IPv4Network(x,strict=False)
 return i,subnet,transit,port

def plan(c):
 i,subnet,transit,port=validated(c);ns=i["namespace"];iface=i["interface"];listen_port=int(i.get("listen_port") or port)
 tag=hashlib.sha256(i["id"].encode()).hexdigest()[:8];host="qv"+tag
 hip,nip=str(transit[1]),str(transit[2]);chain="QLV_"+tag
 nsip=["ip","-n",ns];inside=["ip","netns","exec",ns]
 out=[["ip","netns","add",ns],["ip","link","add",host,"type","veth","peer","name","uplink0","netns",ns],
 ["ip","addr","add",hip+"/30","dev",host],["ip","link","set",host,"up"],
 nsip+["addr","add",nip+"/30","dev","uplink0"],nsip+["link","set","uplink0","up"],nsip+["link","set","lo","up"],nsip+["route","add","default","via",hip],
 inside+["sysctl","-w","net.ipv4.ip_forward=1"],inside+["sysctl","-w","net.ipv6.conf.all.disable_ipv6=1"],
 inside+["iptables","-w","-P","FORWARD","DROP"],
 inside+["iptables","-w","-A","FORWARD","-i","uplink0","-o",iface,"-m","conntrack","--ctstate","ESTABLISHED,RELATED","-j","ACCEPT"]]
 for allowed in i["allowed_ips"]:
  cidr=str(ipaddress.IPv4Network(allowed,strict=False))
  out.append(inside+["iptables","-w","-A","FORWARD","-i",iface,"-o","uplink0","-s",str(subnet),"-d",cidr,"-j","ACCEPT"])
 out += [inside+["iptables","-w","-t","nat","-A","POSTROUTING","-s",str(subnet),"-o","uplink0","-j","SNAT","--to-source",nip],
 ["iptables","-w","-t","filter","-N",chain],["iptables","-w","-t","nat","-N",chain],
 ["iptables","-w","-t","filter","-A",chain,"-i",host,"!","-s",nip+"/32","-j","DROP"],
 ["iptables","-w","-t","filter","-A",chain,"-i",host,"-s",nip+"/32","-j","RETURN"],
 ["iptables","-w","-t","filter","-A",chain,"-o",host,"-p","udp","--dport",str(listen_port),"-d",nip,"-j","ACCEPT"],
 ["iptables","-w","-t","filter","-A",chain,"-o",host,"-m","conntrack","--ctstate","ESTABLISHED,RELATED","-j","ACCEPT"],
 ["iptables","-w","-t","filter","-A",chain,"-o",host,"-j","DROP"],
 ["iptables","-w","-t","nat","-A",chain,"-p","udp","--dport",str(port),"-m","addrtype","--dst-type","LOCAL","-j","DNAT","--to-destination",nip+":"+str(listen_port)],
 ["iptables","-w","-t","filter","-I","FORWARD","1","-j",chain],
 ["iptables","-w","-t","nat","-I","PREROUTING","1","-j",chain],
 # Existing host egress guards must run before granting traffic that would
 # otherwise reach FORWARD's default policy. The early chain only authenticates
 # our source and protects incoming traffic; it must not bypass legacy guards.
 ["iptables","-w","-t","filter","-A","FORWARD","-i",host,"-s",nip+"/32","-j","ACCEPT"],
 ["iptables","-w","-t","nat","-A","POSTROUTING","-s",nip+"/32","!","-o",host,"-j","MASQUERADE"],
 ["sysctl","-w","net.ipv4.ip_forward=1"]]
 return out

def undo_for(a):
 if a[:3]==["ip","netns","add"]:return [["ip","netns","delete",a[3]]]
 if a[:3]==["ip","link","add"]:return [["ip","link","delete",a[3]]]
 if a[0]=="iptables":
  if "-N" in a:
   x=a.index("-N");return [a[:x]+["-X",a[x+1]],a[:x]+["-F",a[x+1]]]
  if "-I" in a:
   x=a.index("-I");return [a[:x]+["-D",a[x+1]]+a[x+3:]]
  if "-A" in a:
   x=a.index("-A");return [a[:x]+["-D"]+a[x+1:]]
 return []


def already_absent(cmd):
 # Distinguish a missing owned resource from an operational failure.
 if cmd[:3]==["ip","netns","delete"]:return not Path("/run/netns",cmd[3]).exists()
 if cmd[:3]==["ip","link","delete"]:return subprocess.run(["ip","link","show",cmd[3]],capture_output=True).returncode==1
 if cmd[0]=="iptables":
  for op in ("-D","-F","-X"):
   if op not in cmd:continue
   index=cmd.index(op);prefix=cmd[:index];chain=cmd[index+1]
   result=subprocess.run(prefix+["-S",chain],capture_output=True)
   if result.returncode==1:return True
   if result.returncode!=0:return False
   if op=="-D":return subprocess.run(prefix+["-C"]+cmd[index+1:],capture_output=True).returncode==1
 return False

def sync_directory(path):
    if os.name == "nt":
        return
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def save_journal(marker, journal):
    import tempfile
    fd, temporary = tempfile.mkstemp(dir=marker.parent, prefix=marker.name + ".")
    try:
        with os.fdopen(fd, "w") as stream:
            if hasattr(os, "fchmod"):
                os.fchmod(stream.fileno(), 0o600)
            json.dump(journal, stream)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, marker)
        sync_directory(marker.parent)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def execute_plan(marker, journal, commands):
    """Record compensation durably BEFORE the kernel can acquire a resource."""
    save_journal(marker, journal)
    for command in commands:
        journal["undo"].extend(undo_for(command))
        save_journal(marker, journal)
        subprocess.run(command, check=True, stdout=subprocess.DEVNULL)
    journal["complete"] = True
    save_journal(marker, journal)


def cleanup_journal(marker):
    journal = json.loads(marker.read_text())
    result = subprocess.run(["ip", "netns", "pids", journal["namespace"]],
                            capture_output=True, text=True)
    if result.stdout.strip():
        raise RuntimeError("Stop the instance worker before removing its namespace")
    if result.returncode and Path("/run/netns", journal["namespace"]).exists():
        raise RuntimeError("Cannot determine whether the namespace has live processes")
    journal["complete"] = False
    save_journal(marker, journal)
    # Stop on the first failure: lower entries are dependencies, not independent
    # resources. Keep the failed command and every dependency for a later retry.
    while journal["undo"]:
        command = journal["undo"][-1]
        result = subprocess.run(command, capture_output=True, text=True)
        if result.returncode and not already_absent(command):
            raise RuntimeError("Cleanup incomplete; retry stop: " + " ".join(command))
        journal["undo"].pop()
        save_journal(marker, journal)
    marker.unlink()
    sync_directory(marker.parent)


def main():
 import fcntl
 p=argparse.ArgumentParser(description=__doc__);p.add_argument("action",choices=["start","stop"]);p.add_argument("--config",required=True);a=p.parse_args()
 c=json.loads(Path(a.config).read_text());i,subnet,transit,port=validated(c);commands=plan(c)
 if os.geteuid()!=0:p.error("Run as root")
 root=Path("/run/quic-lab-vpn");root.mkdir(mode=0o700,exist_ok=True)
 with (root/"network.lock").open("a") as lock:
  fcntl.flock(lock,fcntl.LOCK_EX)
  marker=root/(i["id"]+".json")
  def clean():
   if not marker.exists():return
   cleanup_journal(marker)
  if a.action=="stop":clean();return
  if marker.exists():
   old=json.loads(marker.read_text())
   if old.get("complete"):
    if old.get("config") == c:return
    raise RuntimeError("Instance network already exists; stop before changing it")
   clean()
  for other in root.glob("*.json"):
   old=json.loads(other.read_text())
   if old["namespace"]==i["namespace"] or old["port"]==port or ipaddress.IPv4Network(old["transport"]).overlaps(transit):raise RuntimeError("Namespace, UDP port or transport already managed")
  routes=json.loads(subprocess.check_output(["ip","-j","-4","route","show","table","all"]))
  for r in routes:
   dst=r.get("dst","default")
   if dst!="default" and ipaddress.ip_network(dst,strict=False).overlaps(transit):raise RuntimeError("Transport overlaps a host route")
  import socket
  with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as sock:sock.bind(("0.0.0.0",port))
  # Refuse unmanaged namespaces/veth/chains before making changes.
  ns=i["namespace"];tag=hashlib.sha256(i["id"].encode()).hexdigest()[:8];host="qv"+tag;chain="QLV_"+tag
  if Path("/run/netns",ns).exists():raise RuntimeError("Unmanaged namespace exists")
  for cmd in [["ip","link","show",host],["iptables","-w","-t","filter","-S",chain],["iptables","-w","-t","nat","-S",chain]]:
   result=subprocess.run(cmd,capture_output=True)
   if result.returncode==0:raise RuntimeError("Unmanaged network resource exists")
   if result.returncode!=1:raise RuntimeError("Cannot inspect network resource: "+" ".join(cmd))
  journal={"version":2,"namespace":ns,"port":port,"transport":str(transit),"config":c,"undo":[],"complete":False}
  try:
   execute_plan(marker,journal,commands)
  except Exception:
   clean();raise
if __name__=="__main__":main()
