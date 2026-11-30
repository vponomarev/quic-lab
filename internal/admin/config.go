package admin

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"quiclab/internal/awgserver"
	"quiclab/internal/debugcapture"
	"quiclab/internal/protocol"
	"quiclab/internal/serverexit"
	"quiclab/internal/transit"
	"quiclab/internal/vlessserver"
	"quiclab/internal/vpninterface"
	"strconv"
	"strings"
)

type Profile struct {
	VLESSURI        string   `json:"vless_uri,omitempty"`
	ServerName      string   `json:"server_name,omitempty"`
	VerifyName      string   `json:"verify_name,omitempty"`
	ControlURL      string   `json:"control_url,omitempty"`
	DataVersion     int      `json:"data_version,omitempty"`
	AWGEnrollURL    string   `json:"awg_enroll_url,omitempty"`
	TransitEndpoint string   `json:"transit_endpoint,omitempty"`
	Transports      []string `json:"transports,omitempty"`
	AWGConfig       string   `json:"awg_config,omitempty"`
	Version         int      `json:"version"`
	Kind            string   `json:"kind"`
	Name            string   `json:"name,omitempty"`
	Endpoint        string   `json:"endpoint,omitempty"`
	QUIC            string   `json:"quic,omitempty"`
	HTTPS           string   `json:"https,omitempty"`
	Hostname        string   `json:"hostname"`
	Pin             string   `json:"pin,omitempty"`
	CA              string   `json:"ca,omitempty"`
	Certificate     string   `json:"certificate,omitempty"`
	Key             string   `json:"key,omitempty"`
	DNS             string   `json:"dns,omitempty"`
	Mode            int      `json:"mode,omitempty"`
	Routes          string   `json:"routes,omitempty"`
}
type Config struct {
	VPNInterfaces   []vpninterface.Config   `json:"vpn_interfaces,omitempty"`
	ServerExits     []serverexit.Definition `json:"server_exits,omitempty"`
	ManagementOnly  bool                    `json:"management_only,omitempty"`
	BackupMiB       int                     `json:"backup_mib,omitempty"`
	DiagnosticsDays int                     `json:"diagnostics_days,omitempty"`
	DiagnosticsMiB  int                     `json:"diagnostics_mib,omitempty"`
	VLESS           *vlessserver.Config     `json:"vless,omitempty"`
	DeviceLimit     int                     `json:"device_limit,omitempty"`
	Capabilities    protocol.Capabilities   `json:"capabilities,omitempty"`
	Capture         *debugcapture.Config    `json:"capture,omitempty"`
	EchoAWG         string                  `json:"echo_awg,omitempty"`
	Transit         *transit.Config         `json:"transit,omitempty"`
	AWG             *awgserver.Config       `json:"awg,omitempty"`
	APKPath         string                  `json:"apk_path,omitempty"`
	Listen          string                  `json:"listen"`
	PublicURL       string                  `json:"public_url"`
	Username        string                  `json:"username"`
	Password        string                  `json:"password"`
	DataDir         string                  `json:"data_dir"`
	Echo            Profile                 `json:"echo"`
	VPN             Profile                 `json:"vpn"`
}

func ReadConfig(file string) (Config, error) {
	var c Config
	b, e := os.ReadFile(file)
	if e != nil {
		return c, e
	}
	if e = json.Unmarshal(b, &c); e != nil {
		return c, e
	}
	return c, c.Validate()
}
func (c Config) Validate() error {
	if err := vpninterface.ValidateAll(c.VPNInterfaces); err != nil {
		return err
	}
	if c.ManagementOnly && len(c.VPNInterfaces) > 0 {
		return errors.New("management_only conflicts with VPN interfaces")
	}
	for _, i := range c.VPNInterfaces {
		if c.AWG != nil && i.Port() == c.AWG.Port() {
			return errors.New("VPN interface port conflicts with legacy AWG")
		}
		for _, v := range []string{c.Echo.Endpoint, c.VPN.QUIC} {
			_, p, _ := net.SplitHostPort(v)
			port, _ := strconv.Atoi(p)
			if port == i.Port() {
				return errors.New("VPN interface port conflicts with QUIC")
			}
		}
	}

	if _, err := serverexit.NewCatalog(c.ServerExits); err != nil {
		return err
	}
	if c.ManagementOnly && len(c.ServerExits) != 0 {
		return errors.New("management_only conflicts with server exits")
	}
	if c.ManagementOnly && (c.AWG != nil || c.VLESS != nil || c.Transit != nil || c.Capture != nil || c.EchoAWG != "") {
		return errors.New("management_only conflicts with transport workers or capture")
	}

	if c.BackupMiB < 0 || c.BackupMiB > 1048576 {
		return errors.New("invalid backup disk quota")
	}
	if c.DiagnosticsDays < 0 || c.DiagnosticsDays > 365 || c.DiagnosticsMiB < 0 || c.DiagnosticsMiB > 10240 {
		return errors.New("invalid diagnostics retention")
	}
	if c.DeviceLimit < 0 || c.DeviceLimit > MaxDeviceLimit {
		return errors.New("device_limit must be 1..512 or omitted")
	}
	if c.VLESS != nil {
		if e := c.VLESS.Validate(); e != nil {
			return e
		}
	}
	if c.Capture != nil {
		if e := c.Capture.Validate(); e != nil {
			return e
		}
	}
	if c.Transit != nil {
		if e := c.Transit.Validate(); e != nil {
			return e
		}
	}
	if c.AWG != nil {
		if e := c.AWG.Validate(); e != nil {
			return e
		}
	}
	u, e := url.Parse(c.PublicURL)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasSuffix(u.Path, "/") {
		return errors.New("public_url must be an HTTPS URL ending in /")
	}
	if c.Username == "" || len(c.Password) < 12 || c.Password == "CHANGE-ME-BEFORE-START" {
		return errors.New("set username and a unique password of at least 12 characters")
	}
	h, _, e := net.SplitHostPort(c.Listen)
	if e != nil || net.ParseIP(h) == nil || !net.ParseIP(h).IsLoopback() {
		return errors.New("admin listen must be loopback behind HTTPS reverse proxy")
	}
	if c.DataDir == "" {
		return errors.New("data_dir required")
	}
	if c.ManagementOnly {
		return nil
	}
	for _, v := range []string{c.Echo.Endpoint, c.VPN.QUIC, c.VPN.HTTPS} {
		h, p, e := net.SplitHostPort(v)
		n, _ := strconv.Atoi(p)
		if e != nil || h == "" || n < 1 || n > 65535 {
			return errors.New("echo and VPN endpoints must be host:port")
		}
	}
	if c.Echo.Hostname == "" || c.VPN.Hostname == "" {
		return errors.New("TLS hostnames required")
	}
	if c.VPN.Mode != 0 && c.VPN.Mode != 3 {
		return errors.New("provisioning mode must be all apps (0) or routes (3)")
	}
	if c.Echo.Key != "" || c.Echo.Certificate != "" || c.VPN.Key != "" || c.VPN.Certificate != "" {
		return errors.New("identity material is generated per user, not stored in profiles")
	}
	return nil
}
