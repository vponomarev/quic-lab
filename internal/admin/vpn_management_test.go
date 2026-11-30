package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"quiclab/internal/awgserver"
	"quiclab/internal/vpninterface"
	"strings"
	"testing"
)

type fakeVPNControl struct{ actions []string }

func (f *fakeVPNControl) Execute(_ context.Context, action string, c vpninterface.Config) (vpninterface.ControlStatus, error) {
	f.actions = append(f.actions, action+":"+c.ID)
	return vpninterface.ControlStatus{Active: true}, nil
}
func TestVPNManagementImportPreviewAndLifecycle(t *testing.T) {
	c := config(t)
	s, _ := OpenStore(c.DataDir)
	w := NewWeb(c, s)
	control := &fakeVPNControl{}
	w.VPNControl = control
	h := w.Handler()
	login := call(h, "POST", "/login", url.Values{"username": {c.Username}, "password": {c.Password}}.Encode(), nil)
	cookie := login.Result().Cookies()[0]
	csrf := w.sessions[cookie.Value].CSRF
	identity, _ := awgserver.NewIdentity()
	peer, _ := awgserver.NewPeer("10.8.0.2")
	source, _ := json.Marshal(map[string]any{"server": map[string]any{"privateKey": identity.Private, "publicKey": identity.Public, "address": "10.8.0.1"}, "clients": map[string]any{"uuid": map[string]any{"name": "Imported", "address": peer.Address, "privateKey": peer.Private, "publicKey": peer.Public, "preSharedKey": peer.PSK, "enabled": false}}})
	fields := map[string]string{"action": "preview", "csrf": csrf, "id": "imported", "protocol": "wg", "endpoint": "vpn.example:51820", "address": "10.8.0.1/24", "transport": "169.254.231.0/30", "dns": "1.1.1.1", "routes": "0.0.0.0/0, ::/0", "mtu": "1280", "keepalive": "0", "client_prefix": "24", "listen_port": "51820"}
	upload := func(token string) *httptest.ResponseRecorder {
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		for k, v := range fields {
			if k == "csrf" {
				v = token
			}
			form.WriteField(k, v)
		}
		file, _ := form.CreateFormFile("source", "wg0.json")
		file.Write(source)
		form.Close()
		r := httptest.NewRequest("POST", "https://vpn.example/vpn-interfaces/manage", &b)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Origin", w.origin)
		r.AddCookie(cookie)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, r)
		return out
	}
	if r := upload("bad"); r.Code != 403 {
		t.Fatalf("CSRF upload %d %s", r.Code, r.Body.String())
	}
	r := upload(csrf)
	if r.Code != 200 {
		t.Fatalf("preview %d %s", r.Code, r.Body.String())
	}
	for _, secret := range []string{identity.Private, peer.Private, peer.PSK} {
		if strings.Contains(r.Body.String(), secret) {
			t.Fatal("preview leaks secret")
		}
	}
	if _, err := os.Stat(filepath.Join(c.DataDir, "interfaces")); !os.IsNotExist(err) {
		t.Fatal("preview mutated durable state")
	}
	var token string
	var preview vpnImportPreview
	for k, v := range w.vpnPreviews {
		token = k
		preview = v
	}
	apply := url.Values{"action": {"import-apply"}, "csrf": {csrf}, "preview": {token}, "digest": {"changed"}}
	if r := call(h, "POST", "/vpn-interfaces/manage", apply.Encode(), cookie); r.Code != 400 {
		t.Fatal("digest bypass")
	}
	// Simulate interruption after publishing the catalog but before identity.
	if err := w.vpnStore.Register(preview.Result.Config, nil); err != nil {
		t.Fatal(err)
	}
	apply.Set("digest", preview.Result.Summary.Digest)
	if r := call(h, "POST", "/vpn-interfaces/manage", apply.Encode(), cookie); r.Code != 303 {
		t.Fatalf("apply %d %s", r.Code, r.Body.String())
	}
	state, err := w.vpnStore.Read(preview.Result.Config)
	if err != nil || state.Identity.Private != identity.Private || state.Peers[0].Enabled {
		t.Fatal("import state not preserved", err)
	}
	if r := call(h, "POST", "/vpn-interfaces/manage", apply.Encode(), cookie); r.Code != 400 {
		t.Fatal("preview replay accepted")
	}
	if len(control.actions) != 0 {
		t.Fatal("import starts service implicitly")
	}
	for _, action := range []string{"apply", "stop", "restart"} {
		form := url.Values{"action": {action}, "csrf": {csrf}, "id": {"imported"}}
		if r := call(h, "POST", "/vpn-interfaces/manage", form.Encode(), cookie); r.Code != 303 {
			t.Fatalf("control %s: %d %s", action, r.Code, r.Body.String())
		}
	}
	if len(control.actions) != 3 {
		t.Fatal("control actions missing")
	}
	r = call(h, "GET", "/vpn-interfaces/status", "", cookie)
	if r.Code != http.StatusOK || strings.Contains(r.Body.String(), identity.Private) || strings.Contains(r.Body.String(), peer.Private) {
		t.Fatal("status leaks keys")
	}
}

func TestVPNSettingsPreserveServerForwardingPolicy(t *testing.T) {
	c := config(t)
	v := vpninterface.Config{ID: "restricted", Protocol: "wg", Namespace: "ql-restricted", Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.8.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"10.0.0.0/8"}, ClientAllowedIPs: []string{"0.0.0.0/0"}, MTU: 1280}
	c.VPNInterfaces = []vpninterface.Config{v}
	s, _ := OpenStore(c.DataDir)
	w := NewWeb(c, s)
	if e := w.vpnStore.Create(v); e != nil {
		t.Fatal(e)
	}
	h := w.Handler()
	login := call(h, "POST", "/login", url.Values{"username": {c.Username}, "password": {c.Password}}.Encode(), nil)
	cookie := login.Result().Cookies()[0]
	form := url.Values{"action": {"settings"}, "id": {v.ID}, "csrf": {w.sessions[cookie.Value].CSRF}, "endpoint": {v.Endpoint}, "dns": {"8.8.8.8"}, "mtu": {"1280"}, "keepalive": {"25"}, "routes": {"0.0.0.0/0"}}
	if r := call(h, "POST", "/vpn-interfaces/manage", form.Encode(), cookie); r.Code != 303 {
		t.Fatalf("settings %d %s", r.Code, r.Body.String())
	}
	all, e := w.vpnStore.Configs(c.VPNInterfaces)
	if e != nil || len(all) != 1 || len(all[0].AllowedIPs) != 1 || all[0].AllowedIPs[0] != "10.0.0.0/8" {
		t.Fatal("server forwarding policy widened", e)
	}
}

func TestVPNUploadRejectsSessionBeforeParsing(t *testing.T) {
	c := config(t)
	s, _ := OpenStore(c.DataDir)
	w := NewWeb(c, s)
	r := httptest.NewRequest("POST", "https://vpn.example/vpn-interfaces/manage", strings.NewReader("invalid multipart"))
	r.Header.Set("Content-Type", "multipart/form-data; boundary=missing")
	out := httptest.NewRecorder()
	w.Handler().ServeHTTP(out, r)
	if out.Code != http.StatusSeeOther {
		t.Fatalf("upload parsed before session check: %d", out.Code)
	}
}
