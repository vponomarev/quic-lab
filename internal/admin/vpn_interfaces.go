package admin

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/skip2/go-qrcode"
	"html/template"
	"net/http"
	"quiclab/internal/vpninterface"
	"strings"
	"time"
)

func (w *Web) vpnInterfaceRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /vpn-interfaces", w.vpnInterfaces)
	m.HandleFunc("POST /vpn-interfaces/action", w.vpnInterfaceAction)
	w.vpnManagementRoutes(m)
}

type vpnPeerView struct {
	ID, Name, Address string
	Enabled           bool
	Handshake         string
	RX, TX            uint64
}
type vpnInstanceView struct {
	Config  vpninterface.Config
	Peers   []vpnPeerView
	Status  string
	Missing bool
}

func (w *Web) vpnRows() ([]vpnInstanceView, error) {
	configs, e := w.vpnStore.Configs(w.Config.VPNInterfaces)
	if e != nil {
		return nil, e
	}
	rows := []vpnInstanceView{}
	for _, c := range configs {
		row := vpnInstanceView{Config: c, Status: "Нет свежего подтверждения от worker"}
		state, e := w.vpnStore.Read(c)
		if e != nil {
			row.Status = "Состояние недоступно: восстановите ключи из резервной копии либо явно инициализируйте новый интерфейс"
			row.Missing = true
			rows = append(rows, row)
			continue
		}
		var status vpninterface.Status
		b, e := vpninterface.ReadBounded(vpninterface.StatusPath(w.vpnStore.Dir, c))
		fresh := e == nil && json.Unmarshal(b, &status) == nil && time.Since(status.Updated) >= 0 && time.Since(status.Updated) < 5*time.Second
		if fresh {
			if status.Revision == vpninterface.Revision(c, state) {
				row.Status = "Настройки применены"
			} else {
				row.Status = "Ожидает применения"
			}
		}
		for _, p := range state.Peers {
			v := vpnPeerView{ID: p.ID, Name: p.Name, Address: p.Address, Enabled: p.Enabled, Handshake: "—"}
			if fresh {
				for _, st := range status.Peers {
					if st.ID == p.ID {
						v.RX = st.RX
						v.TX = st.TX
						if st.Handshake > 0 {
							v.Handshake = time.Unix(st.Handshake, 0).UTC().Format(time.RFC3339)
						}
					}
				}
			}
			row.Peers = append(row.Peers, v)
		}
		rows = append(rows, row)
	}
	return rows, nil
}
func (w *Web) vpnInterfaces(rw http.ResponseWriter, r *http.Request) {
	session, ok := w.authorized(rw, r, false)
	if !ok {
		return
	}
	rows, e := w.vpnRows()
	if e != nil {
		http.Error(rw, "Cannot read VPN catalog", 500)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	vpnInterfacesTemplate.Execute(rw, struct {
		Base, CSRF string
		Rows       []vpnInstanceView
	}{w.base, session.CSRF, rows})
}
func (w *Web) vpnInterfaceAction(rw http.ResponseWriter, r *http.Request) {
	if _, ok := w.authorized(rw, r, true); !ok {
		return
	}
	var c vpninterface.Config
	found := false
	configs, err := w.vpnStore.Configs(w.Config.VPNInterfaces)
	if err != nil {
		http.Error(rw, "Cannot read VPN catalog", 500)
		return
	}
	for _, v := range configs {
		if v.ID == r.Form.Get("interface") {
			c = v
			found = true
			break
		}
	}
	if !found {
		http.NotFound(rw, r)
		return
	}
	if e := w.vpnStore.Ensure(c); e != nil {
		http.Error(rw, "Cannot initialize VPN instance", 500)
		return
	}
	err = nil
	switch r.Form.Get("action") {
	case "add":
		_, err = w.vpnStore.Add(c, r.Form.Get("name"))
	case "enable", "disable":
		err = w.vpnStore.SetEnabled(c, r.Form.Get("peer"), r.Form.Get("action") == "enable")
	case "config", "qr":
		state, e := w.vpnStore.Read(c)
		if e != nil {
			http.Error(rw, "Cannot read VPN instance", 500)
			return
		}
		for _, p := range state.Peers {
			if p.ID != r.Form.Get("peer") {
				continue
			}
			conf, e := c.Client(state, p)
			if e != nil {
				http.Error(rw, "Cannot export peer", 500)
				return
			}
			rw.Header().Set("Cache-Control", "no-store")
			rw.Header().Set("Referrer-Policy", "no-referrer")
			if r.Form.Get("action") == "config" {
				rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
				digest := sha256.Sum256([]byte(c.ID + "/" + p.ID))
				rw.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vpn-%x.conf"`, digest[:5]))
				rw.Write([]byte(conf))
				return
			}
			png, e := qrcode.Encode(conf, qrcode.Medium, 384)
			if e != nil {
				http.Error(rw, "Cannot encode QR", 500)
				return
			}
			rw.Header().Set("Content-Type", "text/html; charset=utf-8")
			vpnQRTemplate.Execute(rw, struct {
				Base, Name string
				Image      template.URL
			}{w.base, p.Name, template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png))})
			return
		}
		http.NotFound(rw, r)
		return
	default:
		http.Error(rw, "Unknown action", 400)
		return
	}
	if err != nil {
		http.Error(rw, "VPN change failed: "+err.Error(), 400)
		return
	}
	http.Redirect(rw, r, w.base+"vpn-interfaces", http.StatusSeeOther)
}

var vpnQRTemplate = template.Must(template.New("vpn-qr").Parse(`<!doctype html><html lang="ru"><meta charset="utf-8"><title>QR подключения</title><link rel="stylesheet" href="{{.Base}}ui.css"><main><a href="{{.Base}}vpn-interfaces">Назад</a><h1>{{.Name}}</h1><p>QR содержит конфигурацию и приватный ключ подключения. Передавайте владельцу устройства.</p><img src="{{.Image}}" alt="QR конфигурации VPN"></main></html>`))
var vpnInterfacesTemplate = template.Must(template.New("vpn-interfaces").Funcs(template.FuncMap{"routes": func(c vpninterface.Config) string { return strings.Join(c.ClientRoutes(), ", ") }}).Parse(vpnInterfacesHTML))

//go:embed vpn_interfaces.html
var vpnInterfacesHTML string
