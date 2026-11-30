import importlib.util
from pathlib import Path
import socket
import unittest
from unittest.mock import patch
spec=importlib.util.spec_from_file_location('control',Path(__file__).with_name('vpn-control.py'))
control=importlib.util.module_from_spec(spec);spec.loader.exec_module(control)
CFG=dict(id='test',protocol='wg',namespace='test-ns',interface='wg0',endpoint='vpn.example:51820',address='10.98.0.1/24',dns='1.1.1.1',allowed_ips=['0.0.0.0/0'],mtu=1380,transport='169.254.90.0/30')
class Tests(unittest.TestCase):
 def test_validation(self):
  control.validate(CFG)
  for field,value in [('id','../x'),('namespace','a\nExecStart=x'),('interface','lo'),('transport','10.0.0.0/30'),('endpoint','host;evil:53'),('mtu',True),('extra','x')]:
   with self.subTest(field=field),self.assertRaises(ValueError):control.validate(dict(CFG,**{field:value}))
 def test_unknown_action(self):
  with patch.object(control,'read_json',side_effect=AssertionError('read')):
   with self.assertRaises(ValueError):control.execute({'action':'shell','config':CFG})
 def test_catalog_mismatch(self):
  with patch.object(control,'read_json',return_value=[]):
   with self.assertRaises(ValueError):control.execute({'action':'apply','config':CFG})
 def test_stop_order(self):
  calls=[]
  def run(argv,**kwargs):
   calls.append(argv);return type('R',(),{'returncode':3,'stdout':b''})()
  with patch.object(control,'read_json',side_effect=[[],{'instance':CFG}]),patch.object(control,'run',side_effect=run):value=control.execute({'action':'stop','config':CFG})
  self.assertEqual([x[1] for x in calls],['stop','stop','is-active']);self.assertIn('worker-test.service',calls[0][-1]);self.assertFalse(value['active'])
 def test_packet_limit_and_malformed(self):
  for raw in [b'{' + b'x'*control.MAX_REQUEST+b'\n',b'{bad}\n']:
   a,b=socket.socketpair()
   try:
    b.sendall(raw)
    with self.assertRaises(ValueError):control.receive(a)
   finally:a.close();b.close()
 def test_timeout(self):
  a,b=socket.socketpair()
  try:
   a.settimeout(.01)
   with self.assertRaises(TimeoutError):control.receive(a)
  finally:a.close();b.close()
 def test_kernel_uid(self):
  class Peer:
   def getsockopt(self,*args):return control.struct.pack('3i',123,456,789)
  with patch.object(control.socket,'SO_PEERCRED',17,create=True):
   self.assertTrue(control.authorized(Peer(),456));self.assertFalse(control.authorized(Peer(),789))
 def test_pending_settings_can_stop_installed_id(self):
  old=dict(CFG,dns='9.9.9.9')
  with patch.object(control,'read_json',side_effect=[[CFG],{'instance':old}]),patch.object(control,'run') as run:
   run.return_value.returncode=3
   control.execute({'action':'stop','config':CFG})
   self.assertEqual(run.call_args_list[0].args[0][1],'stop')
 def test_dynamic_account_disappearance_closes_socket_access(self):
  account=type('Account',(),{'pw_uid':61234,'pw_gid':61234})()
  with patch.object(control.os,'chown',create=True) as chown,patch.object(control.os,'chmod') as chmod:
   control.socket_permissions(account)
   self.assertIn(unittest.mock.call(control.SOCKET,0,61234),chown.call_args_list)
   control.socket_permissions(None)
   self.assertEqual(chmod.call_args_list[-1],unittest.mock.call(control.SOCKET,0o600))
 def test_installer_dispatch_is_fixed_and_bounded(self):
  argv=control.installer_command(CFG,Path('/run/quic-lab-vpn-control/apply-test/admin.json'))
  self.assertEqual(argv[0],'/usr/bin/systemd-run')
  self.assertIn('--property=RuntimeMaxSec=240',argv)
  self.assertIn('--unit=quic-lab-vpn-install-test',argv)
  self.assertEqual(argv[-2:],['--binary','/opt/quic-lab/quic-lab-vpn'])
  self.assertIn('/opt/quic-lab/install-vpn-interface.py',argv)
 def test_install_bundle_requires_and_includes_worker(self):
  import tempfile
  spec=importlib.util.spec_from_file_location('install_control',Path(__file__).with_name('install-vpn-control.py'))
  install=importlib.util.module_from_spec(spec);spec.loader.exec_module(install)
  with tempfile.TemporaryDirectory() as directory:
   root=Path(directory)
   for name in ['vpn-control.py','install-vpn-interface.py','vpn-network.py']:(root/name).write_bytes(b'# helper')
   with self.assertRaises((ValueError,FileNotFoundError)):install.bundle(root)
   (root/'quic-lab-vpn').write_bytes(b'\x7fELF'+b'worker')
   self.assertEqual(install.bundle(root)['quic-lab-vpn'],b'\x7fELFworker')
if __name__=='__main__':unittest.main()
