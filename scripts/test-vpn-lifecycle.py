import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

HERE = Path(__file__).parent

def load(name, file):
    spec = importlib.util.spec_from_file_location(name, HERE / file)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module

n = load('network_lifecycle', 'vpn-network.py')
m = load('installer_lifecycle', 'install-vpn-interface.py')

class LifecycleTests(unittest.TestCase):
    def test_write_ahead_survives_kill_after_resource_creation(self):
        with tempfile.TemporaryDirectory() as d:
            marker = Path(d) / 'plain.json'
            journal = {'namespace': 'ql-plain', 'undo': []}
            seen = []
            def run(cmd, **kwargs):
                seen.extend(json.loads(marker.read_text())['undo'])
                raise KeyboardInterrupt('simulated kill after kernel operation')
            with patch.object(n.subprocess, 'run', run):
                with self.assertRaises(KeyboardInterrupt):
                    n.execute_plan(marker, journal, [['ip', 'netns', 'add', 'ql-plain']])
            self.assertEqual(seen, [['ip', 'netns', 'delete', 'ql-plain']])
            with patch.object(n.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='')):
                n.cleanup_journal(marker)
            self.assertFalse(marker.exists())

    def test_failed_cleanup_keeps_dependencies_for_retry(self):
        with tempfile.TemporaryDirectory() as d:
            marker = Path(d) / 'plain.json'
            journal = {'namespace': 'ql-plain', 'undo': [['ip', 'netns', 'delete', 'ql-plain'], ['ip', 'link', 'delete', 'qv123']]}
            marker.write_text(json.dumps(journal))
            def run(cmd, **kw):
                return subprocess.CompletedProcess(cmd, 1 if cmd[:3] == ['ip', 'link', 'delete'] else 0, stdout='')
            with patch.object(n.subprocess, 'run', run), patch.object(n, 'already_absent', return_value=False):
                with self.assertRaises(RuntimeError):
                    n.cleanup_journal(marker)
            self.assertEqual(json.loads(marker.read_text())['undo'], journal['undo'])

    def test_interrupted_cleanup_marks_network_incomplete(self):
        with tempfile.TemporaryDirectory() as d:
            marker = Path(d) / 'plain.json'
            marker.write_text(json.dumps({'namespace': 'ql-plain', 'complete': True, 'undo': [['ip', 'netns', 'delete', 'ql-plain']]}))
            def run(cmd, **kwargs):
                if 'delete' in cmd:
                    raise KeyboardInterrupt('kill during cleanup')
                return subprocess.CompletedProcess(cmd, 0, stdout='')
            with patch.object(n.subprocess, 'run', run):
                with self.assertRaises(KeyboardInterrupt):
                    n.cleanup_journal(marker)
            self.assertFalse(json.loads(marker.read_text())['complete'])

    def test_failed_new_binary_leaves_installation_unchanged(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            binary = root / 'candidate'
            binary.write_bytes(b'bad executable')
            cfg = {'data_dir': '/var/lib/quic-lab/interfaces', 'instance': {'id': 'plain', 'namespace': 'ql-plain', 'protocol': 'wg'}}
            def run(cmd, **kw):
                if '--check-config' in cmd:
                    raise subprocess.CalledProcessError(1, cmd)
                raise AssertionError('system mutation before binary validation')
            with patch.object(m.subprocess, 'run', run):
                with self.assertRaises(subprocess.CalledProcessError):
                    m.install(cfg, binary, root=root)
            self.assertFalse((root / 'etc/systemd/system').exists())
            self.assertFalse((root / 'etc/quic-lab/interfaces/plain.json').exists())

    def test_readiness_rejects_oversized_status(self):
        with tempfile.TemporaryDirectory() as d:
            status = Path(d) / 'plain.status.json'
            status.write_text(json.dumps({'Updated': '2099-01-01T00:00:00Z', 'PID': 42, 'padding': 'x' * (4 * 1024 * 1024)}))
            with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='42\n')):
                with self.assertRaises(TimeoutError):
                    m.wait_ready('worker.service', status, 1700000000, timeout=0)

    @unittest.skipUnless(hasattr(__import__('os'), 'mkfifo'), 'Linux file-type safety')
    def test_readiness_rejects_symlink_and_fifo_without_blocking(self):
        import os
        with tempfile.TemporaryDirectory() as d:
            target = Path(d) / 'target'
            target.write_text(json.dumps({'Updated': '2099-01-01T00:00:00Z', 'PID': 42}))
            status = Path(d) / 'plain.status.json'
            status.symlink_to(target)
            with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='42\n')):
                with self.assertRaises(TimeoutError):
                    m.wait_ready('worker.service', status, 1700000000, timeout=0)
                status.unlink()
                os.mkfifo(status)
                with self.assertRaises(TimeoutError):
                    m.wait_ready('worker.service', status, 1700000000, timeout=0)

    def test_readiness_rejects_stale_status_and_wrong_pid(self):
        with tempfile.TemporaryDirectory() as d:
            status = Path(d) / 'plain.status.json'
            status.write_text(json.dumps({'Updated': '2020-01-01T00:00:00Z', 'PID': 42}))
            with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='42\n')):
                with self.assertRaises(TimeoutError):
                    m.wait_ready('worker.service', status, 1700000000, timeout=0)
            status.write_text(json.dumps({'Updated': '2099-01-01T00:00:00Z', 'PID': 43}))
            with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='42\n')):
                with self.assertRaises(TimeoutError):
                    m.wait_ready('worker.service', status, 1700000000, timeout=0)

class InstallerRollbackTests(unittest.TestCase):
    def run_failure(self, failure):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        binary = root / 'binary'
        binary.write_bytes(b'new-worker')
        cfg = {'data_dir': '/var/lib/quic-lab/interfaces', 'instance': {'id': 'plain', 'namespace': 'ql-plain', 'protocol': 'wg'}}
        prior = {
            'etc/quic-lab/interfaces/plain.json': b'{"previous": true}',
            'etc/systemd/system/quic-lab-vpn-network-plain.service': (m.MARKER + '\nold-network').encode(),
            'etc/systemd/system/quic-lab-vpn-worker-plain.service': (m.MARKER + '\nold-worker').encode(),
            'opt/quic-lab/interfaces/sibling/release/quic-lab-vpn': b'sibling-worker',
        }
        for path, data in prior.items():
            target = root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)
        commands = []
        def run(cmd, **kwargs):
            commands.append(cmd)
            return subprocess.CompletedProcess(cmd, 0, stdout='42\n')
        with patch.object(m.subprocess, 'run', run), patch.object(m, 'wait_ready', side_effect=failure):
            with self.assertRaises(type(failure)):
                m.install(cfg, binary, root=root)
        return root, binary, cfg, prior, commands, run

    def test_timeout_restores_old_configuration_units_and_sibling_binary(self):
        root, binary, cfg, prior, commands, run = self.run_failure(TimeoutError('readiness'))
        for path, data in prior.items():
            self.assertEqual((root / path).read_bytes(), data)
        self.assertFalse((root / 'var/lib/quic-lab-installer/plain/transaction.json').exists())
        self.assertFalse(any('sibling' in ' '.join(cmd) for cmd in commands))

    def test_kill_keeps_manifest_and_next_attempt_restores_prior_installation(self):
        root, binary, cfg, prior, commands, run = self.run_failure(KeyboardInterrupt('kill'))
        manifest = root / 'var/lib/quic-lab-installer/plain/transaction.json'
        self.assertTrue(manifest.exists())
        with patch.object(m.subprocess, 'run', run):
            m.rollback(manifest, root)
        for path, data in prior.items():
            self.assertEqual((root / path).read_bytes(), data)
        self.assertFalse(manifest.exists())

    @unittest.skipIf(__import__('os').name == 'nt', 'POSIX directory modes')
    def test_releases_are_executable_under_broker_restrictive_umask(self):
        import os
        import stat
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            binary = root / 'binary'
            binary.write_bytes(b'worker')
            cfg = {'data_dir': '/var/lib/quic-lab/interfaces', 'instance': {'id': 'plain', 'namespace': 'ql-plain', 'protocol': 'wg'}}
            old_mask = os.umask(0o077)
            try:
                with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='')), patch.object(m, 'wait_ready'):
                    m.install(cfg, binary, root=root)
            finally:
                os.umask(old_mask)
            release = next((root / 'opt/quic-lab/interfaces/plain').iterdir())
            for path in (release.parent.parent, release.parent, release):
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o755)

    def test_new_install_timeout_removes_enablement_before_units(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            binary = root / 'binary'
            binary.write_bytes(b'worker')
            cfg = {'data_dir': '/var/lib/quic-lab/interfaces', 'instance': {'id': 'plain', 'namespace': 'ql-plain', 'protocol': 'wg'}}
            worker = root / 'etc/systemd/system/quic-lab-vpn-worker-plain.service'
            def run(cmd, **kwargs):
                if cmd[:2] == ['systemctl', 'disable'] and not worker.exists():
                    raise RuntimeError('cannot disable removed unit')
                rc = 1 if any(x in cmd for x in ('is-active', 'is-enabled')) else 0
                return subprocess.CompletedProcess(cmd, rc, stdout='')
            with patch.object(m.subprocess, 'run', run), patch.object(m, 'wait_ready', side_effect=TimeoutError('readiness')):
                with self.assertRaises(TimeoutError):
                    m.install(cfg, binary, root=root)
            self.assertFalse(worker.exists())
            self.assertFalse((root / 'var/lib/quic-lab-installer/plain/transaction.json').exists())

    def test_inactive_network_journal_is_cleaned_before_config_replacement(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            binary = root / 'binary'
            binary.write_bytes(b'worker')
            cfg = {'data_dir': '/var/lib/quic-lab/interfaces', 'instance': {'id': 'plain', 'namespace': 'ql-plain', 'protocol': 'wg'}}
            journal = root / 'run/quic-lab-vpn/plain.json'
            journal.parent.mkdir(parents=True)
            journal.write_text('{}')
            target = root / 'etc/quic-lab/interfaces/plain.json'
            target.parent.mkdir(parents=True)
            target.write_bytes(b'old-config')
            def run(cmd, **kwargs):
                if 'stop' in cmd and '--config' in cmd:
                    self.assertEqual(target.read_bytes(), b'old-config')
                    journal.unlink()
                if cmd[:2] == ['systemctl', 'daemon-reload']:
                    self.assertFalse(journal.exists(), 'old network resources must be removed before replacement')
                rc = 1 if any(x in cmd for x in ('is-active', 'is-enabled')) else 0
                return subprocess.CompletedProcess(cmd, rc, stdout='')
            with patch.object(m.subprocess, 'run', run), patch.object(m, 'wait_ready'):
                m.install(cfg, binary, root=root)
            self.assertFalse(journal.exists())

    def test_fresh_matching_status_is_ready(self):
        with tempfile.TemporaryDirectory() as d:
            status = Path(d) / 'plain.status.json'
            status.write_text(json.dumps({'Updated': '2026-01-01T00:00:00Z', 'PID': 42}))
            with patch.object(m.subprocess, 'run', return_value=subprocess.CompletedProcess([], 0, stdout='42\n')):
                m.wait_ready('worker.service', status, 1700000000, timeout=0)

if __name__ == '__main__':
    unittest.main()
