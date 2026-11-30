package admin

import (
	"mime"
	"net/url"
	"path/filepath"
	"quiclab/internal/vpninterface"
	"strings"
	"testing"
)

func TestVPNInterfaceAuthorizationExportAndIsolation(t *testing.T) {
	c := config(t)
	c.VPNInterfaces = []vpninterface.Config{{ID: "plain", Protocol: "wg", Namespace: "ql-plain", Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.8.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, MTU: 1280}}
	s, e := OpenStore(c.DataDir)
	if e != nil {
		t.Fatal(e)
	}
	web := NewWeb(c, s)
	h := web.Handler()
	if e := web.vpnStore.Create(c.VPNInterfaces[0]); e != nil {
		t.Fatal(e)
	}
	if r := call(h, "GET", "/vpn-interfaces", "", nil); r.Code != 303 {
		t.Fatal("unauthenticated interface listing", r.Code)
	}
	login := call(h, "POST", "/login", url.Values{"username": {c.Username}, "password": {c.Password}}.Encode(), nil)
	cookie := login.Result().Cookies()[0]
	if r := call(h, "POST", "/vpn-interfaces/action", "action=add&interface=plain&name=phone", cookie); r.Code != 403 {
		t.Fatal("CSRF bypass", r.Code)
	}
	form := url.Values{"csrf": {web.sessions[cookie.Value].CSRF}, "interface": {"plain"}, "action": {"add"}, "name": {"<phone>"}}
	r := call(h, "POST", "/vpn-interfaces/action", form.Encode(), cookie)
	if r.Code != 303 {
		t.Fatal(r.Code, r.Body.String())
	}
	state, e := web.vpnStore.Read(c.VPNInterfaces[0])
	if e != nil {
		t.Fatal(e)
	}
	form.Set("peer", state.Peers[0].ID)
	r = call(h, "GET", "/vpn-interfaces", "", cookie)
	if r.Code != 200 || strings.Contains(r.Body.String(), state.Peers[0].Private) || strings.Contains(r.Body.String(), "<phone>") {
		t.Fatal("listing leaks secret or unescaped name")
	}
	form.Set("action", "config")
	r = call(h, "POST", "/vpn-interfaces/action", form.Encode(), cookie)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "PrivateKey = ") || strings.Contains(r.Body.String(), "Jc =") {
		t.Fatal("WG export", r.Code, r.Body.String())
	}
	_, params, _ := mime.ParseMediaType(r.Header().Get("Content-Disposition"))
	if len(strings.TrimSuffix(filepath.Base(params["filename"]), ".conf")) > 15 {
		t.Fatal("export filename cannot be used by wg-quick")
	}
	form.Set("action", "qr")
	r = call(h, "POST", "/vpn-interfaces/action", form.Encode(), cookie)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "data:image/png;base64,") {
		t.Fatal("QR export")
	}
	form.Set("action", "disable")
	r = call(h, "POST", "/vpn-interfaces/action", form.Encode(), cookie)
	if r.Code != 303 {
		t.Fatal("disable", r.Code)
	}
	state, _ = web.vpnStore.Read(c.VPNInterfaces[0])
	if state.Peers[0].Enabled {
		t.Fatal("peer still desired enabled")
	}
}

func TestVPNPageDoesNotInitializeMissingIdentity(t *testing.T) {
	c := config(t)
	c.VPNInterfaces = []vpninterface.Config{{ID: "plain", Protocol: "wg", Namespace: "ql-plain", Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.8.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, MTU: 1280}}
	s, _ := OpenStore(c.DataDir)
	w := NewWeb(c, s)
	h := w.Handler()
	login := call(h, "POST", "/login", url.Values{"username": {c.Username}, "password": {c.Password}}.Encode(), nil)
	cookie := login.Result().Cookies()[0]
	r := call(h, "GET", "/vpn-interfaces", "", cookie)
	if r.Code != 200 {
		t.Fatal("one broken instance hides entire page", r.Code)
	}
	if w.vpnStore.Ensure(c.VPNInterfaces[0]) == nil {
		t.Fatal("GET created missing keys")
	}
}
