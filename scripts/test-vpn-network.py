import importlib.util
import unittest
from pathlib import Path
spec=importlib.util.spec_from_file_location("network",Path(__file__).with_name("vpn-network.py"))
n=importlib.util.module_from_spec(spec);spec.loader.exec_module(n)
def config(id="plain",ns="ql-plain",transport="169.254.231.0/30",port=51820):
 return {"data_dir":"/var/lib/quic-lab/interfaces","instance":{"id":id,"namespace":ns,"interface":"wg0","protocol":"wg","address":"10.8.0.1/24","endpoint":f"vpn.example:{port}","allowed_ips":["0.0.0.0/0"],"dns":"1.1.1.1","mtu":1280},"transport":transport}
class NetworkTest(unittest.TestCase):
 def test_inner_subnet_is_not_routed_on_host(self):
  p=n.plan(config()); host=[a for a in p if a[0]=="ip" and "-n" not in a and "netns" not in a]
  self.assertFalse(any("10.8.0.0/24" in a for a in host))
  self.assertTrue(any("SNAT" in a and "169.254.231.2" in a and "ql-plain" in a for a in p))
  self.assertTrue(any("DNAT" in a and "169.254.231.2:51820" in a for a in p))
 def test_distinct_namespaces_and_transport(self):
  a=n.plan(config());b=n.plan(config("obfuscated","ql-obfuscated","169.254.232.0/30",51821))
  self.assertNotEqual(a,b)
  self.assertTrue(any("ql-obfuscated" in x for x in b))
 def test_advertised_port_maps_to_separate_worker_listen_port(self):
  c=config(port=51820);c["instance"]["listen_port"]=51825
  commands=n.plan(c)
  dnat=next(cmd for cmd in commands if "DNAT" in cmd)
  self.assertEqual(dnat[dnat.index("--dport")+1],"51820")
  self.assertEqual(dnat[dnat.index("--to-destination")+1],"169.254.231.2:51825")
  incoming=next(cmd for cmd in commands if cmd[0]=="iptables" and "--dport" in cmd and "ACCEPT" in cmd)
  self.assertEqual(incoming[incoming.index("--dport")+1],"51825")
  self.assertEqual(n.validated(c)[3],51820)
 def test_nonmasked_allowed_route_matches_model_semantics(self):
  c=config();c["instance"]["allowed_ips"]=["10.50.20.7/24"]
  rules=n.plan(c)
  rule=next(x for x in rules if x[:4]==["ip","netns","exec","ql-plain"] and "-d" in x)
  self.assertEqual(rule[rule.index("-d")+1],"10.50.20.0/24")
 def test_reject_unsafe_or_overlapping_config(self):
  for field,value in [("namespace","../root"),("interface","lo"),("id","x;id")]:
   c=config();c["instance"][field]=value
   with self.assertRaises(ValueError):n.plan(c)
  c=config();c["transport"]="10.8.0.0/30"
  with self.assertRaises(ValueError):n.plan(c)

class InstallerTest(unittest.TestCase):
 def test_worker_and_network_units_cannot_collide(self):
  spec=importlib.util.spec_from_file_location("installer",Path(__file__).with_name("install-vpn-interface.py"));m=importlib.util.module_from_spec(spec);spec.loader.exec_module(m)
  names=[]
  for id in ("plain","network-plain","worker-plain"):
   i=config(id=id)["instance"]
   paths=m.unit_names(i)
   names.extend(paths)
  self.assertEqual(len(names),len(set(names)))
if __name__=="__main__":unittest.main()
