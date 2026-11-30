package vpninterface
import("testing";"os")
func TestCatalogPersistAndRejectConflicts(t *testing.T){
 s:=NewStore(t.TempDir());a:=fixture("one","wg","ql-one");a.Transport="169.254.231.0/30"
 if e:=s.Register(a,nil);e!=nil{t.Fatal(e)};list,e:=s.Configs(nil);if e!=nil||len(list)!=1||list[0].ID!="one"{t.Fatal("catalog",e)}
 b:=fixture("two","wg","ql-two");b.Transport=a.Transport;b.Endpoint="vpn.example:51821";if s.Register(b,nil)==nil{t.Fatal("conflicting transport accepted")}
 os.WriteFile(s.Dir+"/catalog.json",[]byte("invalid"),0600);if _,e:=s.Configs(nil);e==nil{t.Fatal("corrupt catalog ignored")}
}
