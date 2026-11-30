package vpninterface

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(id, protocol, ns string) Config {
	return Config{ID: id, Protocol: protocol, Namespace: ns, Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.8.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, MTU: 1280}
}
func TestIndependentPoolsAndStandardExport(t *testing.T) {
	dir := t.TempDir()
	a := fixture("wg", "wg", "ql-wg")
	b := fixture("awg", "awg", "ql-awg")
	b.Endpoint = "vpn.example:51821"
	s := NewStore(dir)
	for _, c := range []Config{a, b} {
		if err := s.Create(c); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(c, "phone"); err != nil {
			t.Fatal(err)
		}
	}
	x, err := s.Read(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := s.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	if x.Peers[0].Address != "10.8.0.2" || y.Peers[0].Address != "10.8.0.2" || x.Peers[0].Public == y.Peers[0].Public {
		t.Fatal("pools or identities not independent")
	}
	conf, err := a.Client(x, x.Peers[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conf, "\nJc =") || strings.Contains(conf, "\nH1 =") || !strings.Contains(conf, "PrivateKey = "+x.Peers[0].Private) {
		t.Fatal("not a standard WG profile")
	}
	conf, err = b.Client(y, y.Peers[0])
	if err != nil || !strings.Contains(conf, "Jc = 5") {
		t.Fatal("AWG export", err)
	}
	if err := s.SetEnabled(a, x.Peers[0].ID, false); err != nil {
		t.Fatal(err)
	}
	x, _ = s.Read(a)
	y, _ = s.Read(b)
	if x.Peers[0].Enabled || !y.Peers[0].Enabled {
		t.Fatal("cross-instance revocation")
	}
}
func TestNamespaceAndPoolValidation(t *testing.T) {
	a := fixture("one", "wg", "ql-one")
	b := fixture("two", "awg", "ql-two")
	b.Endpoint = "vpn.example:51821"
	if err := ValidateAll([]Config{a, b}); err != nil {
		t.Fatal(err)
	}
	b.Namespace = a.Namespace
	if ValidateAll([]Config{a, b}) == nil {
		t.Fatal("shared namespace accepted")
	}
	for _, ns := range []string{"", "../root", "x/y", "x;id"} {
		a.Namespace = ns
		if a.Validate() == nil {
			t.Fatal("unsafe namespace", ns)
		}
	}
}
func TestInvalidPeerDoesNotProduceIPC(t *testing.T) {
	c := fixture("wg", "wg", "ql-wg")
	s := NewStore(t.TempDir())
	if err := s.Create(c); err != nil {
		t.Fatal(err)
	}
	s.Add(c, "phone")
	v, _ := s.Read(c)
	if _, err := c.IPC(v); err != nil {
		t.Fatal(err)
	}
	v.Peers[0].Address = "10.9.0.2"
	if _, err := c.IPC(v); err == nil {
		t.Fatal("out-of-pool peer accepted")
	}
}

func TestStatusCannotOverwriteAnotherInstance(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	a := fixture("office", "wg", "ql-office")
	b := fixture("office-status", "wg", "ql-other")
	store.Create(a)
	store.Create(b)
	before, _ := store.Read(b)
	if e := WriteJSON(StatusPath(dir, a), Status{}); e != nil {
		t.Fatal(e)
	}
	after, e := store.Read(b)
	if e != nil || after.Identity.Private != before.Identity.Private {
		t.Fatal("status overwrote identity", e)
	}
	if StatusPath(dir, a) == filepath.Join(dir, "office-status.json") {
		t.Fatal("unsafe status filename")
	}
}

func TestIPv6EndpointRejectedAndConfigurationRevision(t *testing.T) {
	c := fixture("plain", "wg", "ql-plain")
	s := NewStore(t.TempDir())
	s.Create(c)
	state, _ := s.Read(c)
	changed := c
	changed.Endpoint = "vpn.example:51821"
	if Revision(c, state) == Revision(changed, state) {
		t.Fatal("endpoint change acknowledged by old worker")
	}
	c.Endpoint = "[2001:db8::1]:51820"
	if c.Validate() == nil {
		t.Fatal("IPv6 endpoint accepted without IPv6 ingress")
	}
}

func TestMissingStateNeverRegenerated(t *testing.T) {
	c := fixture("wg", "wg", "ql-wg")
	s := NewStore(t.TempDir())
	if s.Ensure(c) == nil {
		t.Fatal("missing state accepted or created")
	}
	if _, err := os.Stat(s.path(c)); !os.IsNotExist(err) {
		t.Fatal("Ensure generated identity")
	}
	if err := s.Create(c); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Read(c)
	if s.Create(c) == nil {
		t.Fatal("explicit creation overwrote existing identity")
	}
	os.Remove(s.path(c))
	if s.Ensure(c) == nil {
		t.Fatal("lost identity replaced")
	}
	_ = before
}

func TestOversizedStateNeverPublished(t *testing.T) {
	c := fixture("size", "wg", "ql-size")
	store := NewStore(t.TempDir())
	if err := store.Create(c); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(c, "peer"); err != nil {
		t.Fatal(err)
	}
	state, err := store.Read(c)
	if err != nil {
		t.Fatal(err)
	}
	state.Peers[0].SourceID = strings.Repeat("x", 4<<20)
	other := NewStore(t.TempDir())
	if err := other.CreateState(c, state); err == nil {
		t.Fatal("oversized create accepted")
	}
	if _, err := other.Read(c); err == nil {
		t.Fatal("oversized state published")
	}
	if err := WriteJSON(store.path(c), state); err == nil {
		t.Fatal("oversized update accepted")
	}
	if _, err := store.Read(c); err != nil {
		t.Fatal("valid state lost", err)
	}
}
