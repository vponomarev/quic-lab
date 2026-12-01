"""No system services, containers or networks are touched by these tests."""
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec=importlib.util.spec_from_file_location('acceptance',Path(__file__).with_name('test-vpn-systemd.py'))
acceptance=importlib.util.module_from_spec(spec);spec.loader.exec_module(acceptance)

class GuardTest(unittest.TestCase):
 def test_no_docker_launcher_remains(self):
  self.assertFalse(hasattr(acceptance,'docker_acceptance'), 'privileged Docker launcher must be removed')
 def test_missing_marker_rejects_before_probing_or_mutating(self):
  with tempfile.TemporaryDirectory() as d,patch.object(acceptance,'run',side_effect=AssertionError('unexpected command')):
   with self.assertRaises(RuntimeError):acceptance.require_disposable_vm(Path(d)/'marker')
 def test_container_or_baremetal_rejected(self):
  for container,vm in [(True,True),(False,False)]:
   with self.subTest(container=container,vm=vm),tempfile.TemporaryDirectory() as d:
    marker=Path(d)/'marker';marker.write_text('quic-lab disposable acceptance VM\n')
    def probe(*args,**kwargs):
     code=0 if (container if '--container' in args else vm) else 1
     return type('R',(),{'returncode':code})()
    with patch.object(acceptance.os,'geteuid',return_value=0,create=True),patch.object(acceptance,'run',side_effect=probe):
     with self.assertRaises(RuntimeError):acceptance.require_disposable_vm(marker)
 def test_marked_vm_allows_only_readonly_probes(self):
  with tempfile.TemporaryDirectory() as d:
   marker=Path(d)/'marker';marker.write_text('quic-lab disposable acceptance VM\n');calls=[]
   def probe(*args,**kwargs):
    calls.append(args);return type('R',(),{'returncode':1 if '--container' in args else 0})()
   with patch.object(acceptance.os,'geteuid',return_value=0,create=True),patch.object(acceptance,'run',side_effect=probe):acceptance.require_disposable_vm(marker)
   self.assertEqual(calls,[('systemd-detect-virt','--container','--quiet'),('systemd-detect-virt','--vm','--quiet')])

if __name__=='__main__':unittest.main()
