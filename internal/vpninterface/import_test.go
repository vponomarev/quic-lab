package vpninterface

import (
	"encoding/json"
	"fmt"
	"quiclab/internal/awgserver"
	"strings"
	"testing"
)

func importFixture(t *testing.T) ([]byte, Config) {
	t.Helper()
	server, e := awgserver.NewIdentity()
	if e != nil {
		t.Fatal(e)
	}
	peer, e := awgserver.NewPeer("10.44.0.2")
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(map[string]any{"server": map[string]any{"privateKey": server.Private, "publicKey": server.Public, "address": "10.44.0.1"}, "clients": map[string]any{"old-uuid": map[string]any{"privateKey": peer.Private, "publicKey": peer.Public, "preSharedKey": peer.PSK, "address": peer.Address, "name": "Phone", "enabled": false, "createdAt": "2024-01-02T03:04:05Z", "updatedAt": "2024-01-03T03:04:05Z"}}})
	keep := 0
	return raw, Config{ID: "imported", Protocol: "wg", Namespace: "vpn-imported", Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.44.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, ClientAllowedIPs: []string{"0.0.0.0/0"}, MTU: 1280, ListenPort: 51820, Keepalive: &keep, ClientPrefix: 24, Transport: "169.254.44.0/30"}
}

func TestImportPreservesIdentityAndDisabledPeer(t *testing.T) {
	raw, c := importFixture(t)
	r, e := PreviewImport(raw, c)
	if e != nil {
		t.Fatal(e)
	}
	p := r.State.Peers[0]
	if p.Enabled || p.SourceID != "old-uuid" || p.ClientAddress != "10.44.0.2/24" || p.CreatedAt != "2024-01-02T03:04:05Z" || r.Summary.Exportable != 1 {
		t.Fatalf("metadata lost: %+v", r.Summary)
	}
	b, _ := json.Marshal(r.Summary)
	if strings.Contains(string(b), p.Private) || strings.Contains(string(b), p.PSK) || strings.Contains(string(b), r.State.Identity.Private) {
		t.Fatal("summary contains key")
	}
	again, e := PreviewImport(raw, c)
	if e != nil || again.Summary.Digest != r.Summary.Digest || again.State.Peers[0].ID != p.ID {
		t.Fatal("unstable preview")
	}
	c.MTU = 1300
	changed, e := PreviewImport(raw, c)
	if e != nil || changed.Summary.Digest == r.Summary.Digest {
		t.Fatal("digest does not bind settings")
	}
}

func TestImportLegacyClientID(t *testing.T) {
	for _, protocol := range []string{"wg", "awg"} {
		for _, clientID := range []string{"old-uuid", "different-id", "OLD-UUID"} {
			t.Run(protocol+"/"+clientID, func(t *testing.T) {
				raw, c := importFixture(t)
				c.Protocol = protocol
				var doc map[string]any
				if e := json.Unmarshal(raw, &doc); e != nil {
					t.Fatal(e)
				}
				client := doc["clients"].(map[string]any)["old-uuid"].(map[string]any)
				client["id"] = clientID
				if protocol == "awg" {
					server := doc["server"].(map[string]any)
					for k, v := range map[string]any{"jc": "5", "jmin": 50, "jmax": "1000", "s1": 134, "s2": 90, "h1": "101", "h2": 102, "h3": 103, "h4": 104} {
						server[k] = v
					}
				}
				raw, e := json.Marshal(doc)
				if e != nil {
					t.Fatal(e)
				}
				r, e := PreviewImport(raw, c)
				if clientID != "old-uuid" {
					if e == nil {
						t.Fatal("mismatched embedded client ID accepted")
					}
					return
				}
				if e != nil {
					t.Fatal(e)
				}
				if len(r.State.Peers) != 1 || r.State.Peers[0].SourceID != "old-uuid" {
					t.Fatal("embedded source ID not preserved")
				}
				delete(client, "id")
				raw, e = json.Marshal(doc)
				if e != nil {
					t.Fatal(e)
				}
				withoutID, e := PreviewImport(raw, c)
				if e != nil {
					t.Fatal("optional ID required", e)
				}
				if withoutID.State.Peers[0].ID != r.State.Peers[0].ID {
					t.Fatal("optional ID changes stable peer ID")
				}
				client["ID"] = "old-uuid"
				raw, e = json.Marshal(doc)
				if e != nil {
					t.Fatal(e)
				}
				if _, e := PreviewImport(raw, c); e == nil {
					t.Fatal("case-aliased ID field accepted")
				}
			})
		}
	}
}

func TestImportRejectsImplicitOrChangedSettings(t *testing.T) {
	for _, mutate := range []func(*Config){func(c *Config) { c.ListenPort = 0 }, func(c *Config) { c.Keepalive = nil }, func(c *Config) { c.ClientPrefix = 0 }, func(c *Config) { c.ClientAllowedIPs = nil }, func(c *Config) { c.Transport = "" }, func(c *Config) { c.Address = "10.44.0.3/24" }} {
		raw, c := importFixture(t)
		mutate(&c)
		if _, e := PreviewImport(raw, c); e == nil {
			t.Fatal("accepted implicit/changed settings")
		}
	}
}

func TestImportAWGParametersAndUnknownWireData(t *testing.T) {
	raw, c := importFixture(t)
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	s := doc["server"].(map[string]any)
	for k, v := range map[string]any{"jc": "5", "jmin": 50, "jmax": "1000", "s1": 134, "s2": 90, "h1": "101", "h2": 102, "h3": 103, "h4": 104} {
		s[k] = v
	}
	c.Protocol = "awg"
	raw, _ = json.Marshal(doc)
	r, e := PreviewImport(raw, c)
	if e != nil {
		t.Fatal(e)
	}
	if r.State.Parameters.JMax != 1000 || r.State.Identity.Headers[0] != 101 {
		t.Fatal("parameters changed")
	}
	s["i1"] = "unsupported"
	raw, _ = json.Marshal(doc)
	if _, e = PreviewImport(raw, c); e == nil {
		t.Fatal("accepted unsupported wire parameters")
	}
	delete(s, "i1")
	delete(s, "h4")
	raw, _ = json.Marshal(doc)
	if _, e = PreviewImport(raw, c); e == nil {
		t.Fatal("accepted missing header")
	}
}

func TestImportRejectsDuplicateJSONAndOversize(t *testing.T) {
	raw, c := importFixture(t)
	raw = append([]byte(`{"server":{},`), raw[1:]...)
	if _, e := PreviewImport(raw, c); e == nil {
		t.Fatal("accepted duplicate object key")
	}
	if _, e := PreviewImport(make([]byte, 4<<20+1), c); e == nil {
		t.Fatal("accepted oversized source")
	}
}

func TestImportPublicOnlyAndExplicitMask(t *testing.T) {
	raw, c := importFixture(t)
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	server := doc["server"].(map[string]any)
	delete(server, "publicKey")
	client := doc["clients"].(map[string]any)["old-uuid"].(map[string]any)
	delete(client, "privateKey")
	delete(client, "preSharedKey")
	client["address"] = "10.44.0.2/32"
	c.ClientPrefix = 0
	raw, _ = json.Marshal(doc)
	result, e := PreviewImport(raw, c)
	if e != nil {
		t.Fatal(e)
	}
	if result.Summary.Exportable != 0 || result.State.Peers[0].ClientAddress != "10.44.0.2/32" || result.State.Peers[0].PSK != "" {
		t.Fatal("public-only peer or explicit mask lost")
	}
	if _, e = c.Client(result.State, result.State.Peers[0]); e == nil {
		t.Fatal("public-only peer export accepted")
	}
}

func TestImportRejectsDuplicatePeerAndMissingEnabled(t *testing.T) {
	raw, c := importFixture(t)
	var doc map[string]any
	json.Unmarshal(raw, &doc)
	clients := doc["clients"].(map[string]any)
	clients["duplicate"] = clients["old-uuid"]
	raw, _ = json.Marshal(doc)
	if _, e := PreviewImport(raw, c); e == nil {
		t.Fatal("duplicate peer accepted")
	}
	delete(clients, "duplicate")
	client := clients["old-uuid"].(map[string]any)
	delete(client, "enabled")
	raw, _ = json.Marshal(doc)
	if _, e := PreviewImport(raw, c); e == nil {
		t.Fatal("unspecified enabled state accepted")
	}
}

func TestImportRejectsCaseAliasedFields(t *testing.T) {
	for _, level := range []string{"top", "server", "client"} {
		for _, duplicate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/duplicate=%t", level, duplicate), func(t *testing.T) {
				raw, c := importFixture(t)
				var doc map[string]any
				if e := json.Unmarshal(raw, &doc); e != nil {
					t.Fatal(e)
				}
				object, key, alias := doc, "server", "Server"
				if level == "server" {
					object = doc["server"].(map[string]any)
					key, alias = "privateKey", "PrivateKey"
				}
				if level == "client" {
					object = doc["clients"].(map[string]any)["old-uuid"].(map[string]any)
					key, alias = "enabled", "Enabled"
				}
				object[alias] = object[key]
				if !duplicate {
					delete(object, key)
				}
				raw, e := json.Marshal(doc)
				if e != nil {
					t.Fatal(e)
				}
				if _, e := PreviewImport(raw, c); e == nil {
					t.Fatal("case-aliased schema field accepted")
				}
			})
		}
	}
}

func TestImportRejectsExpandedStateDuringPreview(t *testing.T) {
	raw, c := importFixture(t)
	var source map[string]any
	if e := json.Unmarshal(raw, &source); e != nil {
		t.Fatal(e)
	}
	clients := source["clients"].(map[string]any)
	client := clients["old-uuid"]
	delete(clients, "old-uuid")
	clients[strings.Repeat("x", (4<<20)-len(raw)-40)] = client
	raw, e := json.Marshal(source)
	if e != nil || len(raw) > 4<<20 {
		t.Fatal("fixture exceeds input cap", len(raw), e)
	}
	if _, e = PreviewImport(raw, c); e == nil {
		t.Fatal("preview accepted unreadable expanded state")
	}
}
