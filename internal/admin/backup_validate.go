package admin

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"quiclab/internal/awg"
	"quiclab/internal/awgserver"
	"quiclab/internal/backup"
	"quiclab/internal/cellgeo"
	"quiclab/internal/mdm"
	"quiclab/internal/transit"
	"quiclab/internal/vlessserver"
	"quiclab/internal/vpninterface"
	"reflect"
	"strings"
)

func ValidateBackup(v *backup.Verified, restoring bool, validateServer ...func([]byte) error) error {
	if v == nil {
		return errors.New("missing verified backup")
	}
	read := func(name string) ([]byte, error) {
		p := filepath.Join(v.Dir, name)
		info, e := os.Stat(p)
		if e != nil {
			return nil, e
		}
		if !info.Mode().IsRegular() || info.Size() > 64<<20 {
			return nil, errors.New("backup component exceeds size limit")
		}
		return os.ReadFile(p)
	}
	allowedConfig := map[string]bool{"awg.json": true, "admin.json": true, "server.json": true, "cert.pem": true, "key.pem": true, "client-ca.pem": true, "transit.json": true, "vless-cert.pem": true, "vless-key.pem": true}
	var initial Config
	if raw, e := read("config/admin.json"); e != nil || json.Unmarshal(raw, &initial) != nil || initial.Validate() != nil {
		initial.VPNInterfaces = nil // Preserve validation order; the full config check follows below.
	}
	vpnPaths := map[string]bool{}
	for _, c := range initial.VPNInterfaces {
		vpnPaths["data/interfaces/"+c.ID+".json"] = true
		allowedConfig["interfaces/"+c.ID+".json"] = true
	}
	for _, entry := range v.Manifest.Entries {
		path := entry.Path
		ok := vpnPaths[path] || path == "data/interfaces/catalog.json" || path == "data/identities.json" || path == "data/mdm/state.json" || path == "data/vless/vless-state.json"
		if strings.HasPrefix(path, "config/") {
			ok = allowedConfig[strings.TrimPrefix(path, "config/")]
		}
		if v.Manifest.Kind == backup.Full {
			ok = ok || path == "data/cellgeo/cells.sqlite" || strings.HasPrefix(path, "data/mdm/radio/") && strings.HasSuffix(path, ".json") || strings.HasPrefix(path, "data/client-diagnostics/") && (strings.HasSuffix(path, ".json") || strings.HasSuffix(path, "/version.meta")) || strings.HasPrefix(path, "data/downloads/capture/") && (strings.HasSuffix(path, ".pcapng") || strings.HasSuffix(path, ".pcap"))
		}
		if !ok {
			return errors.New("unsupported backup component")
		}
	}
	cellPath := filepath.Join(v.Dir, "data/cellgeo/cells.sqlite")
	if err := cellgeo.ValidateBackup(cellPath); err != nil && !os.IsNotExist(err) {
		return errors.New("invalid backup cell database")
	}
	raw, err := read("config/admin.json")
	if err != nil {
		return errors.New("missing admin configuration")
	}
	var cfg Config
	if json.Unmarshal(raw, &cfg) != nil || cfg.Validate() != nil {
		return errors.New("invalid backup admin configuration")
	}
	if err := validateVPNCatalog(filepath.Join(v.Dir, "data/interfaces"), cfg.VPNInterfaces); err != nil {
		return err
	}
	for _, c := range cfg.VPNInterfaces {
		rawState, e := read("data/interfaces/" + c.ID + ".json")
		var state vpninterface.State
		if e != nil || json.Unmarshal(rawState, &state) != nil || c.ValidateState(state) != nil {
			return errors.New("invalid or missing VPN interface identity")
		}
		raw, e := read("config/interfaces/" + c.ID + ".json")
		if e != nil {
			return errors.New("missing VPN interface worker configuration")
		}
		var worker struct {
			DataDir   string              `json:"data_dir"`
			Instance  vpninterface.Config `json:"instance"`
			Transport string              `json:"transport"`
		}
		if json.Unmarshal(raw, &worker) != nil || worker.DataDir != filepath.Join(cfg.DataDir, "interfaces") || worker.Transport != c.Transport || !reflect.DeepEqual(worker.Instance, c) {
			return errors.New("inconsistent VPN interface configuration")
		}
	}
	raw, err = read("config/server.json")
	if err != nil {
		return errors.New("missing server configuration")
	}
	var server struct {
		Listen   string `json:"listen"`
		Cert     string `json:"cert"`
		Key      string `json:"key"`
		Admin    string `json:"admin_config"`
		ClientCA string `json:"client_ca"`
	}
	if json.Unmarshal(raw, &server) != nil || server.Listen == "" || server.Cert == "" || server.Key == "" || server.Admin == "" {
		return errors.New("invalid backup server configuration")
	}
	for _, validate := range validateServer {
		if e := validate(raw); e != nil {
			return errors.New("invalid backup server configuration")
		}
	}
	if server.ClientCA != "" {
		ca, e := read("config/client-ca.pem")
		if e != nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
			return errors.New("missing or invalid client CA")
		}
	}
	if cfg.AWG != nil {
		raw, e := read("config/awg.json")
		if e != nil {
			return errors.New("missing AWG worker configuration")
		}
		var worker struct {
			DataDir string           `json:"data_dir"`
			AWG     awgserver.Config `json:"awg"`
		}
		if json.Unmarshal(raw, &worker) != nil || worker.DataDir != cfg.DataDir || !reflect.DeepEqual(worker.AWG, *cfg.AWG) {
			return errors.New("inconsistent AWG worker configuration")
		}
	}
	if cfg.Transit != nil {
		raw, err = read("config/transit.json")
		if err != nil {
			return errors.New("missing uplink credentials")
		}
		var uplink struct {
			Transit transit.Config `json:"transit"`
			AWG     string         `json:"awg_config"`
		}
		if json.Unmarshal(raw, &uplink) != nil || uplink.Transit.Validate() != nil {
			return errors.New("invalid uplink configuration")
		}
		if _, err = awg.Parse(uplink.AWG); err != nil {
			return errors.New("invalid uplink credentials")
		}
	}
	for _, names := range [][2]string{{"config/cert.pem", "config/key.pem"}, {"config/vless-cert.pem", "config/vless-key.pem"}} {
		cp, ce := read(names[0])
		kp, ke := read(names[1])
		if names[0] == "config/vless-cert.pem" && os.IsNotExist(ce) && os.IsNotExist(ke) {
			continue
		}
		if ce != nil || ke != nil {
			return errors.New("missing backup TLS material")
		}
		if _, err = tls.X509KeyPair(cp, kp); err != nil {
			return errors.New("invalid backup TLS key pair")
		}
	}
	if worker, e := read("data/vless/vless-state.json"); e == nil {
		if e = vlessserver.ValidateBackupState(worker); e != nil {
			return e
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	raw, err = read("data/identities.json")
	if err != nil {
		return err
	}
	var state diskState
	if json.Unmarshal(raw, &state) != nil || state.Version != 2 || state.Users == nil || state.Devices == nil {
		return errors.New("invalid backup identities")
	}
	if state.VLESSPending != nil {
		return errors.New("backup contains incomplete VLESS update")
	}
	current := cfg.VLESS
	if state.VLESS != nil {
		current = state.VLESS
	}
	if current != nil {
		if current.Validate() != nil {
			return errors.New("invalid durable VLESS configuration")
		}
		if current.Security == "tls" {
			if _, e := read("config/vless-cert.pem"); e != nil {
				return errors.New("missing current VLESS TLS material")
			}
			if _, e := read("config/vless-key.pem"); e != nil {
				return errors.New("missing current VLESS TLS material")
			}
		}
	}
	ca, err := tls.X509KeyPair([]byte(state.CA), []byte(state.Key))
	if err != nil {
		return errors.New("invalid backup CA")
	}
	cert, err := x509.ParseCertificate(ca.Certificate[0])
	if err != nil || !cert.IsCA {
		return errors.New("invalid backup CA")
	}
	for id, u := range state.Users {
		if id != u.ID || u.Name == "" {
			return errors.New("invalid backup user")
		}
	}
	for id, d := range state.Devices {
		if id != d.ID || state.Users[d.UserID].ID != d.UserID {
			return errors.New("invalid backup device reference")
		}
		pair, e := tls.X509KeyPair([]byte(d.Certificate), []byte(d.Key))
		if e != nil {
			return errors.New("invalid backup device key")
		}
		leaf, e := x509.ParseCertificate(pair.Certificate[0])
		if e != nil || leaf.CheckSignatureFrom(cert) != nil {
			return errors.New("invalid backup device certificate")
		}
	}
	raw, err = read("data/mdm/state.json")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	out, err := mdm.BackupState(raw, v.Manifest.Kind, restoring)
	if err != nil {
		return err
	}
	var bindings struct {
		Bindings map[string]struct{ UserID string }
	}
	if json.Unmarshal(raw, &bindings) != nil {
		return errors.New("invalid MDM backup")
	}
	for _, b := range bindings.Bindings {
		if b.UserID != "" && state.Users[b.UserID].ID != b.UserID {
			return errors.New("MDM backup references missing user")
		}
	}
	if !restoring {
		return nil
	}
	name := filepath.Join(v.Dir, "data/mdm/state.json")
	tmp, err := os.CreateTemp(filepath.Dir(name), ".restore-state-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(out)
	ce := tmp.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(tmp.Name(), name); err != nil {
		return err
	}
	hash := sha256.Sum256(out)
	for i := range v.Manifest.Entries {
		if v.Manifest.Entries[i].Path == "data/mdm/state.json" {
			v.Manifest.Entries[i].Size = int64(len(out))
			v.Manifest.Entries[i].SHA256 = hex.EncodeToString(hash[:])
		}
	}
	return nil
}

// Legacy backups without a catalog remain valid. A present catalog may contain
// a subset of startup definitions, but it must not override or add definitions
// absent from the generated admin configuration.
func validateVPNCatalog(dir string, expected []vpninterface.Config) error {
	actual, err := vpninterface.NewStore(dir).Configs(expected)
	if err != nil {
		return errors.New("invalid VPN interface catalog")
	}
	if len(actual) != len(expected) {
		return errors.New("inconsistent VPN interface catalog; retry backup")
	}
	byID := make(map[string]vpninterface.Config, len(expected))
	for _, c := range expected {
		byID[c.ID] = c
	}
	for _, c := range actual {
		if old, ok := byID[c.ID]; !ok || !reflect.DeepEqual(old, c) {
			return errors.New("inconsistent VPN interface catalog; retry backup")
		}
	}
	return nil
}
