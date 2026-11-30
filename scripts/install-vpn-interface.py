#!/usr/bin/env python3
"""Install one named WG/AWG instance already declared in admin.json."""
import argparse
import base64
import datetime
import hashlib
import time
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import stat
import sys
import tempfile
spec=importlib.util.spec_from_file_location("network",Path(__file__).with_name("vpn-network.py"));network=importlib.util.module_from_spec(spec);spec.loader.exec_module(network)
MARKER="# Managed by quic-lab VPN interface installer"
def durable_mkdir(path, mode=0o755):
 if path.is_dir():return
 durable_mkdir(path.parent)
 path.mkdir(mode=mode,exist_ok=True)
 path.chmod(mode)
 network.sync_directory(path.parent)


def atomic(path,data,mode):
 durable_mkdir(path.parent)
 fd,tmp=tempfile.mkstemp(dir=path.parent)
 try:
  with os.fdopen(fd,"wb") as f:
   if hasattr(os, "fchmod"):os.fchmod(f.fileno(),mode)
   f.write(data);f.flush();os.fsync(f.fileno())
  os.replace(tmp,path)
  network.sync_directory(path.parent)
 finally:
  if os.path.exists(tmp):os.unlink(tmp)
def unit_names(i):
 return (f"quic-lab-vpn-network-{i['id']}.service",f"quic-lab-vpn-worker-{i['id']}.service")
def units(i, release=None):
 name=i["id"];ns=i["namespace"];cfg=f"/etc/quic-lab/interfaces/{name}.json"
 release=release or f"/opt/quic-lab/interfaces/{name}/current"
 net=f"""{MARKER}
[Unit]
Description=QUIC Lab isolated network {name}
After=network-online.target
Wants=network-online.target
Before=quic-lab-vpn-worker-{name}.service
[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutStartSec=90
TimeoutStopSec=90
ExecStart=/usr/bin/python3 {release}/vpn-network.py start --config {cfg}
ExecStopPost=/usr/bin/python3 {release}/vpn-network.py stop --config {cfg}
"""
 worker=f"""{MARKER}
[Unit]
Description=QUIC Lab {i['protocol']} ingress {name}
Requires=quic-lab-vpn-network-{name}.service
After=quic-lab-vpn-network-{name}.service
BindsTo=quic-lab-vpn-network-{name}.service
[Service]
Type=simple
User=quic-lab
DynamicUser=yes
StateDirectory=quic-lab quic-lab-control
StateDirectoryMode=0700
UMask=0077
NetworkNamespacePath=/run/netns/{ns}
LoadCredential=instance.json:{cfg}
ExecStart={release}/quic-lab-vpn -config ${{CREDENTIALS_DIRECTORY}}/instance.json
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE
Restart=on-failure
RestartSec=3
TimeoutStopSec=30
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
[Install]
WantedBy=multi-user.target
"""
 return net,worker

def systemctl(*args, check=True):
    return subprocess.run(["systemctl", *args], check=check, capture_output=True, text=True)


def timestamp(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp()


def read_status(path):
    limit = 4 * 1024 * 1024
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    fd = os.open(path, flags)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size > limit:
            raise ValueError("Invalid worker status file")
        data = stream.read(limit + 1)
        if len(data) > limit:
            raise ValueError("Worker status exceeds size limit")
        value = json.loads(data)
        if not isinstance(value, dict):
            raise ValueError("Invalid worker status object")
        return value


def wait_ready(worker, status, since, timeout=30):
    deadline = time.monotonic() + timeout
    while True:
        pid_result = systemctl("show", "--property=MainPID", "--value", worker, check=False)
        try:
            pid = int(pid_result.stdout.strip())
            value = read_status(status)
            if (pid_result.returncode == 0 and pid > 0 and value.get("PID") == pid
                    and timestamp(value["Updated"]) >= since):
                return
        except (OSError, ValueError, KeyError, TypeError):
            pass
        if time.monotonic() >= deadline:
            raise TimeoutError("No fresh worker status matching systemd MainPID: " + worker)
        time.sleep(0.2)


def snapshot(path):
    if path.is_symlink():
        raise RuntimeError("Refusing symlink target: " + str(path))
    if not path.exists():
        return None
    return {"data": base64.b64encode(path.read_bytes()).decode(), "mode": path.stat().st_mode & 0o777}


def cleanup_network(root, name):
    # Failed oneshot units can be inactive while retaining a retryable journal.
    # Run the compatible journal cleanup under the helper's network lock before
    # replacing a config, even when systemd has nothing left to stop.
    if (root / "run/quic-lab-vpn" / (name + ".json")).exists():
        config = root / "etc/quic-lab/interfaces" / (name + ".json")
        subprocess.run([sys.executable, str(Path(__file__).with_name("vpn-network.py")),
                        "stop", "--config", str(config)], check=True)


def rollback(manifest, root):
    transaction = json.loads(manifest.read_text())
    net, worker = transaction["units"]
    # The current configuration/helper must remain present until its resources
    # have gone away. A failed stop leaves the manifest for recovery on retry.
    if transaction.get("phase") != "restoring":
        for unit in (worker, net):
            loaded = systemctl("show", "--property=LoadState", "--value", unit, check=False)
            if loaded.stdout.strip() != "not-found":
                systemctl("stop", unit)
        cleanup_network(root, net.removeprefix("quic-lab-vpn-network-").removesuffix(".service"))
        if not transaction["enabled"] and (root / "etc/systemd/system" / worker).exists():
            systemctl("disable", worker)
        transaction["phase"] = "restoring"
        network.save_journal(manifest, transaction)
    for relative, previous in transaction["files"].items():
        path = root / relative
        if previous is None:
            path.unlink(missing_ok=True)
            if path.parent.exists():
                network.sync_directory(path.parent)
        else:
            atomic(path, base64.b64decode(previous["data"]), previous["mode"])
    systemctl("daemon-reload")
    if transaction["enabled"]:
        systemctl("enable", worker)
    if transaction["network_active"]:
        systemctl("start", net)
    if transaction["worker_active"]:
        systemctl("start", worker)
    manifest.unlink()
    network.sync_directory(manifest.parent)


def install(config, binary, root=Path("/"), timeout=30):
    """Install one instance under a durable, retryable rollback transaction.

    Call under the installer lock. Release files are immutable and never shared
    between instances; retaining old versions makes rollback independent of the
    binary supplied by the next invocation.
    """
    instance = config["instance"]
    name = instance["id"]
    state = root / "var/lib/quic-lab-installer" / name
    durable_mkdir(state, 0o700)
    manifest = state / "transaction.json"
    if manifest.exists():
        rollback(manifest, root)
    worker_bytes = binary.read_bytes()
    helper_bytes = Path(__file__).with_name("vpn-network.py").read_bytes()
    digest = hashlib.sha256(worker_bytes + helper_bytes).hexdigest()
    release = Path("opt/quic-lab/interfaces") / name / digest
    release_path = root / release
    # The broker deliberately uses UMask=0077. Releases contain executable
    # program code, not keys, and every owned ancestor must be traversable by
    # DynamicUser workers, including paths created by an interrupted attempt.
    for directory in (root / "opt/quic-lab/interfaces", release_path.parent, release_path):
        if directory.is_symlink():
            raise RuntimeError("Refusing symlink release directory: " + str(directory))
        durable_mkdir(directory)
        directory.chmod(0o755)
    for filename, payload in (("quic-lab-vpn", worker_bytes), ("vpn-network.py", helper_bytes)):
        target = release_path / filename
        if target.exists():
            if target.is_symlink() or target.read_bytes() != payload:
                raise RuntimeError("Immutable release was modified: " + str(target))
        else:
            atomic(target, payload, 0o755)
    candidate = state / "candidate.json"
    payload = (json.dumps(config, indent=2) + "\n").encode()
    atomic(candidate, payload, 0o600)
    try:
        subprocess.run([str(release_path / "quic-lab-vpn"), "--check-config", "-config", str(candidate)],
                       check=True, timeout=30)
    finally:
        candidate.unlink(missing_ok=True)
    net_name, worker_name = unit_names(instance)
    net_text, worker_text = units(instance, "/" + release.as_posix())
    cfg = Path("etc/quic-lab/interfaces") / (name + ".json")
    files = {
        cfg.as_posix(): (payload, 0o600),
        "etc/systemd/system/" + net_name: (net_text.encode(), 0o644),
        "etc/systemd/system/" + worker_name: (worker_text.encode(), 0o644),
    }
    for relative in files:
        path = root / relative
        if path.exists() and relative.endswith(".service") and not path.read_text().startswith(MARKER):
            raise RuntimeError("Unmanaged unit exists: " + str(path))
    transaction = {
        "version": 1,
        "units": [net_name, worker_name],
        "files": {relative: snapshot(root / relative) for relative in files},
        "network_active": systemctl("is-active", "--quiet", net_name, check=False).returncode == 0,
        "worker_active": systemctl("is-active", "--quiet", worker_name, check=False).returncode == 0,
        "enabled": systemctl("is-enabled", "--quiet", worker_name, check=False).returncode == 0,
    }
    network.save_journal(manifest, transaction)
    try:
        # Stop only this instance, using its old configuration and release.
        if transaction["worker_active"]:
            systemctl("stop", worker_name)
        if transaction["network_active"]:
            systemctl("stop", net_name)
        cleanup_network(root, name)
        for relative, (data, mode) in files.items():
            atomic(root / relative, data, mode)
        systemctl("daemon-reload")
        systemctl("enable", worker_name)
        since = time.time()
        systemctl("start", worker_name)
        status = root / config["data_dir"].lstrip("/") / (name + ".status.json")
        wait_ready(worker_name, status, since, timeout)
    except Exception:
        rollback(manifest, root)
        raise
    manifest.unlink()
    network.sync_directory(manifest.parent)


def main():
    import fcntl
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--admin-config", default="/etc/quic-lab/admin.json")
    parser.add_argument("--instance", required=True)
    parser.add_argument("--transport", required=True)
    parser.add_argument("--binary", type=Path, default=Path(__file__).with_name("quic-lab-vpn"))
    parser.add_argument("--readiness-timeout", type=float, default=30)
    args = parser.parse_args()
    if os.geteuid() != 0:
        parser.error("Run as root")
    admin = json.loads(Path(args.admin_config).read_text())
    matches = [i for i in admin.get("vpn_interfaces", []) if i["id"] == args.instance]
    if len(matches) != 1:
        parser.error("Expected exactly one matching vpn_interfaces entry")
    instance = matches[0]
    if admin["data_dir"] != "/var/lib/quic-lab":
        parser.error("Systemd installer requires data_dir=/var/lib/quic-lab")
    if instance.get("transport") != args.transport:
        parser.error("Set the same transport /30 in admin.json entry first")
    config = {"data_dir": "/var/lib/quic-lab/interfaces", "instance": instance, "transport": args.transport}
    network.plan(config)
    if not (Path(config["data_dir"]) / (instance["id"] + ".json")).is_file():
        parser.error("Open WG / AWG in the admin panel first to initialize this instance")
    if not args.binary.is_file():
        parser.error("Missing quic-lab-vpn binary")
    if not 0 < args.readiness_timeout <= 300:
        parser.error("Readiness timeout must be greater than zero and at most 300 seconds")
    state = Path("/var/lib/quic-lab-installer")
    durable_mkdir(state, 0o700)
    with (state / "install.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        install(config, args.binary, timeout=args.readiness_timeout)
    print("Installed", instance["id"], "with verified fresh worker status")


if __name__ == "__main__":
    main()
