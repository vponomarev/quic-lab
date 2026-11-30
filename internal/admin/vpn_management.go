package admin

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/netip"
	"os"
	"quiclab/internal/vpninterface"
	"reflect"
	"strconv"
	"strings"
	"time"
)

type vpnController interface {
	Execute(context.Context, string, vpninterface.Config) (vpninterface.ControlStatus, error)
}
type vpnImportPreview struct {
	Owner  string
	Until  time.Time
	Result vpninterface.ImportResult
}

func (w *Web) vpnManagementRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /vpn-interfaces/manage", w.vpnManage)
	m.HandleFunc("GET /vpn-interfaces/status", func(rw http.ResponseWriter, r *http.Request) {
		if _, ok := w.authorized(rw, r, false); !ok {
			return
		}
		rows, e := w.vpnRows()
		if e != nil {
			http.Error(rw, "Cannot read catalog", 500)
			return
		}
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("Content-Type", "application/json")
		json.NewEncoder(rw).Encode(rows)
	})
	m.HandleFunc("GET /vpn-interfaces.js", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		rw.Write([]byte(vpnRefreshJS))
	})
}
func routeLists(raw string) ([]string, []string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	v4 := []string{}
	if len(parts) == 0 {
		return nil, nil, errors.New("client routes required")
	}
	for _, s := range parts {
		p, e := netip.ParsePrefix(s)
		if e != nil {
			return nil, nil, errors.New("invalid client route")
		}
		if p.Addr().Is4() {
			v4 = append(v4, s)
		}
	}
	if len(v4) == 0 {
		return nil, nil, errors.New("at least one IPv4 route required")
	}
	return v4, parts, nil
}
func formInt(r *http.Request, key string) (int, error) { return strconv.Atoi(r.Form.Get(key)) }
func configFromForm(r *http.Request) (vpninterface.Config, error) {
	id := r.Form.Get("id")
	c := vpninterface.Config{ID: id, Namespace: "ql-" + id, Interface: "wg0", Protocol: r.Form.Get("protocol"), Endpoint: r.Form.Get("endpoint"), Address: r.Form.Get("address"), Transport: r.Form.Get("transport"), DNS: r.Form.Get("dns")}
	var e error
	if c.MTU, e = formInt(r, "mtu"); e != nil {
		return c, errors.New("MTU required")
	}
	k, e := formInt(r, "keepalive")
	if e != nil {
		return c, errors.New("keepalive required")
	}
	c.Keepalive = &k
	if c.ClientPrefix, e = formInt(r, "client_prefix"); e != nil || c.ClientPrefix < 1 {
		return c, errors.New("client prefix required")
	}
	if v := r.Form.Get("listen_port"); v != "" {
		c.ListenPort, e = strconv.Atoi(v)
		if e != nil {
			return c, errors.New("invalid listen port")
		}
	}
	c.AllowedIPs, c.ClientAllowedIPs, e = routeLists(r.Form.Get("routes"))
	if e != nil {
		return c, e
	}
	if c.Transport == "" {
		return c, errors.New("transport subnet required")
	}
	return c, c.Validate()
}
func (w *Web) checkVPNConfigs(c vpninterface.Config, replace bool) error {
	configs, e := w.vpnStore.Configs(w.Config.VPNInterfaces)
	if e != nil {
		return e
	}
	found := false
	for n, old := range configs {
		if old.ID == c.ID {
			if !replace {
				// A failed create may have published only the catalog. Retry
				// identical input only when no identity file exists.
				_, stateErr := w.vpnStore.Read(old)
				if !reflect.DeepEqual(old, c) || !errors.Is(stateErr, os.ErrNotExist) {
					return errors.New("instance already exists")
				}
			}
			configs[n] = c
			found = true
		}
	}
	if !found {
		configs = append(configs, c)
	}
	all := w.Config
	all.VPNInterfaces = configs
	return all.Validate()
}
func (w *Web) vpnManage(rw http.ResponseWriter, r *http.Request) {
	// Reject unauthenticated/cross-origin requests before reading upload bodies.
	if _, ok := w.authorized(rw, r, false); !ok {
		return
	}
	if r.Header.Get("Origin") != w.origin {
		http.Error(rw, "Invalid origin", 403)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if e := r.ParseMultipartForm(1 << 20); e != nil {
			http.Error(rw, "Invalid or oversized upload", 400)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
	}
	session, ok := w.authorized(rw, r, true)
	if !ok {
		return
	}
	action := r.Form.Get("action")
	fail := func(e error) { http.Error(rw, e.Error(), 400) }
	if action == "preview" || action == "create" {
		c, e := configFromForm(r)
		if e != nil {
			fail(e)
			return
		}
		if e = w.checkVPNConfigs(c, false); e != nil {
			fail(e)
			return
		}
		if action == "create" {
			if e = w.vpnStore.Register(c, w.Config.VPNInterfaces); e == nil {
				e = w.vpnStore.Create(c)
			}
			if e != nil {
				fail(e)
				return
			}
		} else {
			f, _, e := r.FormFile("source")
			if e != nil {
				fail(errors.New("wg0.json file required"))
				return
			}
			defer f.Close()
			raw, e := io.ReadAll(io.LimitReader(f, (4<<20)+1))
			if e != nil || len(raw) > 4<<20 {
				fail(errors.New("invalid or oversized import"))
				return
			}
			result, e := vpninterface.PreviewImport(raw, c)
			if e != nil {
				fail(e)
				return
			}
			token := randomID()
			w.mu.Lock()
			if w.vpnPreviews == nil {
				w.vpnPreviews = map[string]vpnImportPreview{}
			}
			for key, v := range w.vpnPreviews {
				if time.Now().After(v.Until) {
					delete(w.vpnPreviews, key)
				}
			}
			if len(w.vpnPreviews) >= 8 {
				w.mu.Unlock()
				http.Error(rw, "Too many pending imports; retry later", 429)
				return
			}
			w.vpnPreviews[token] = vpnImportPreview{Owner: session.CSRF, Until: time.Now().Add(10 * time.Minute), Result: result}
			w.mu.Unlock()
			summary, _ := json.MarshalIndent(result.Summary, "", "  ")
			rw.Header().Set("Content-Type", "text/html; charset=utf-8")
			rw.Header().Set("Cache-Control", "no-store")
			vpnPreviewTemplate.Execute(rw, struct{ Base, CSRF, Token, Digest, Summary string }{w.base, session.CSRF, token, result.Summary.Digest, string(summary)})
			return
		}
	} else if action == "import-apply" {
		w.mu.Lock()
		preview, ok := w.vpnPreviews[r.Form.Get("preview")]
		w.mu.Unlock()
		if !ok || preview.Owner != session.CSRF || time.Now().After(preview.Until) || preview.Result.Summary.Digest != r.Form.Get("digest") {
			fail(errors.New("import preview expired or changed"))
			return
		}
		result := preview.Result
		if e := w.checkVPNConfigs(result.Config, false); e != nil {
			fail(e)
			return
		}
		if e := w.vpnStore.Register(result.Config, w.Config.VPNInterfaces); e != nil {
			fail(e)
			return
		}
		if e := w.vpnStore.CreateState(result.Config, result.State); e != nil {
			fail(e)
			return
		}
		w.mu.Lock()
		delete(w.vpnPreviews, r.Form.Get("preview"))
		w.mu.Unlock()
	} else {
		configs, e := w.vpnStore.Configs(w.Config.VPNInterfaces)
		if e != nil {
			fail(e)
			return
		}
		var c vpninterface.Config
		for _, v := range configs {
			if v.ID == r.Form.Get("id") {
				c = v
				break
			}
		}
		if c.ID == "" {
			http.NotFound(rw, r)
			return
		}
		switch action {
		case "initialize":
			e = w.vpnStore.Register(c, w.Config.VPNInterfaces)
			if e == nil {
				e = w.vpnStore.Create(c)
			}
		case "settings":
			c.Endpoint = r.Form.Get("endpoint")
			c.DNS = r.Form.Get("dns")
			c.MTU, e = formInt(r, "mtu")
			if e != nil {
				break
			}
			var k int
			k, e = formInt(r, "keepalive")
			if e != nil {
				break
			}
			c.Keepalive = &k
			_, c.ClientAllowedIPs, e = routeLists(r.Form.Get("routes"))
			if e != nil {
				break
			}
			e = w.checkVPNConfigs(c, true)
			if e == nil {
				e = w.vpnStore.Update(c, w.Config.VPNInterfaces)
			}
		case "apply", "start", "stop", "restart":
			if action != "stop" {
				e = w.vpnStore.Ensure(c)
				if e != nil {
					break
				}
				e = w.vpnStore.Register(c, w.Config.VPNInterfaces)
				if e != nil {
					break
				}
			}
			// Lifecycle transactions can include a readiness timeout and rollback.
			// Override the normal short response deadline only for this route.
			_ = http.NewResponseController(rw).SetWriteDeadline(time.Now().Add(315 * time.Second))
			ctx, cancel := context.WithTimeout(r.Context(), 310*time.Second)
			defer cancel()
			_, e = w.VPNControl.Execute(ctx, action, c)
			if e != nil {
				http.Error(rw, "Service operation did not confirm success; settings and keys retained. "+e.Error(), 503)
				return
			}
		default:
			fail(errors.New("unknown operation"))
			return
		}
		if e != nil {
			fail(e)
			return
		}
	}
	http.Redirect(rw, r, w.base+"vpn-interfaces", http.StatusSeeOther)
}

var vpnPreviewTemplate = template.Must(template.New("vpn-import-preview").Parse(`<!doctype html><html lang="ru"><meta charset="utf-8"><title>Проверка импорта</title><link rel="stylesheet" href="{{.Base}}ui.css"><main><h1>Проверка импорта</h1><p>Данные проверены, настройки ещё не сохранены. Сверьте endpoint, маску, DNS, MTU и маршруты с исходной панелью. IPv6-маршруты сохраняются в клиентском файле, но IPv6-трафик сервером не обслуживается.</p><pre>{{.Summary}}</pre><form method="post" action="{{.Base}}vpn-interfaces/manage"><input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="action" value="import-apply"><input type="hidden" name="preview" value="{{.Token}}"><input type="hidden" name="digest" value="{{.Digest}}"><button>Сохранить проверенный импорт</button></form><a href="{{.Base}}vpn-interfaces">Отмена</a></main></html>`))

const vpnRefreshJS = `(()=>{const script=document.currentScript;const url=new URL('vpn-interfaces/status',script.src);let busy=false;setInterval(async()=>{if(busy||document.hidden)return;busy=true;try{const r=await fetch(url,{credentials:'same-origin'});if(!r.ok||!r.headers.get('content-type')?.includes('application/json'))return;for(const row of await r.json()){const section=[...document.querySelectorAll('[data-instance]')].find(x=>x.dataset.instance===row.Config.id);if(!section)continue;section.querySelector('[data-instance-status]').textContent=row.Status;for(const p of row.Peers||[]){const tr=[...section.querySelectorAll('[data-peer]')].find(x=>x.dataset.peer===p.ID);if(tr){tr.querySelector('[data-handshake]').textContent=p.Handshake;tr.querySelector('[data-traffic]').textContent=p.RX+' / '+p.TX;}}}}catch{}finally{busy=false}},5000)})();`
