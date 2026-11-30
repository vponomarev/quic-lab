// Package vpninterface manages independent WG/AWG ingress instances.
package vpninterface

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"

	"path/filepath"
	"quiclab/internal/awgserver"
	"quiclab/internal/backup"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
var ifaceRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,14}$`)

type Config struct {
	ListenPort       int      `json:"listen_port,omitempty"`
	ClientAllowedIPs []string `json:"client_allowed_ips,omitempty"`
	Keepalive        *int     `json:"keepalive,omitempty"`
	ClientPrefix     int      `json:"client_prefix,omitempty"`

	Transport  string   `json:"transport,omitempty"`
	ID         string   `json:"id"`
	Protocol   string   `json:"protocol"`
	Namespace  string   `json:"namespace"`
	Interface  string   `json:"interface"`
	Endpoint   string   `json:"endpoint"`
	Address    string   `json:"address"`
	DNS        string   `json:"dns"`
	AllowedIPs []string `json:"allowed_ips"`
	MTU        int      `json:"mtu"`
}

func (c Config) Port() int {
	_, p, _ := net.SplitHostPort(c.Endpoint)
	n, _ := strconv.Atoi(p)
	return n
}
func (c Config) Listen() int {
	if c.ListenPort != 0 {
		return c.ListenPort
	}
	return c.Port()
}
func (c Config) ClientRoutes() []string {
	if len(c.ClientAllowedIPs) > 0 {
		return c.ClientAllowedIPs
	}
	return c.AllowedIPs
}
func (c Config) PersistentKeepalive() int {
	if c.Keepalive != nil {
		return *c.Keepalive
	}
	return 25
}
func (c Config) Validate() error {
	if c.Listen() < 1 || c.Listen() > 65535 || c.PersistentKeepalive() < 0 || c.PersistentKeepalive() > 65535 || c.ClientPrefix < 0 || c.ClientPrefix > 32 {
		return errors.New("invalid listen port, client prefix or keepalive")
	}
	for _, v := range c.ClientAllowedIPs {
		if _, e := netip.ParsePrefix(v); e != nil {
			return errors.New("invalid client route")
		}
	}

	if c.Transport != "" {
		p, e := netip.ParsePrefix(c.Transport)
		link := netip.MustParsePrefix("169.254.0.0/16")
		pool, _ := netip.ParsePrefix(c.Address)
		if e != nil || p.Bits() != 30 || p != p.Masked() || !link.Contains(p.Addr()) || p.Overlaps(pool) {
			return errors.New("transport must be a separate link-local /30")
		}
	}

	if c.ID == "catalog" || !nameRE.MatchString(c.ID) || !nameRE.MatchString(c.Namespace) || !ifaceRE.MatchString(c.Interface) || c.Interface == "lo" || c.Interface == "uplink0" {
		return errors.New("invalid instance, namespace or interface name")
	}
	if c.Protocol != "wg" && c.Protocol != "awg" {
		return errors.New("protocol must be wg or awg")
	}
	h, _, e := net.SplitHostPort(c.Endpoint)
	if e != nil || h == "" || strings.ContainsAny(h, "\r\n\t ;#") || c.Port() < 1 || c.Port() > 65535 {
		return errors.New("invalid public endpoint")
	}
	if ip := net.ParseIP(h); ip != nil && ip.To4() == nil {
		return errors.New("IPv6 ingress endpoints are not supported")
	}
	a, e := netip.ParsePrefix(c.Address)
	if e != nil || !a.Addr().Is4() || a.Bits() < 16 || a.Bits() > 29 || a.Addr() == a.Masked().Addr() || !a.Contains(a.Addr().Next()) {
		return errors.New("address must be an IPv4 host /16../29")
	}
	d, e := netip.ParseAddr(c.DNS)
	if e != nil || !d.Is4() {
		return errors.New("DNS must be IPv4")
	}
	if c.MTU < 1280 || c.MTU > 1420 || len(c.AllowedIPs) == 0 {
		return errors.New("invalid MTU or missing allowed_ips")
	}
	for _, v := range c.AllowedIPs {
		p, e := netip.ParsePrefix(v)
		if e != nil || !p.Addr().Is4() {
			return errors.New("allowed_ips must contain IPv4 prefixes")
		}
	}
	return nil
}
func ValidateAll(cs []Config) error {
	if len(cs) > 32 {
		return errors.New("at most 32 VPN interfaces supported")
	}
	transports := map[string]bool{}

	ids, ns, ports := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, c := range cs {
		if e := c.Validate(); e != nil {
			return e
		}
		if ids[c.ID] || ns[c.Namespace] || ports[c.Port()] {
			return errors.New("instances require distinct IDs, namespaces and public UDP ports")
		}
		if c.Transport != "" {
			if transports[c.Transport] {
				return errors.New("duplicate transport subnet")
			}
			transports[c.Transport] = true
		}
		ids[c.ID] = true
		ns[c.Namespace] = true
		ports[c.Port()] = true
	}
	return nil
}

type Peer struct {
	ClientAddress string `json:"client_address,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	UpdatedAt     string `json:"updated_at,omitempty"`

	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	awgserver.Peer
}
type State struct {
	Version    int         `json:"version"`
	Parameters *Parameters `json:"parameters,omitempty"`

	Protocol string             `json:"protocol"`
	Identity awgserver.Identity `json:"identity"`
	Peers    []Peer             `json:"peers"`
}

func validPair(private, public string) bool {
	b, e := base64.StdEncoding.DecodeString(private)
	if e != nil {
		return false
	}
	k, e := ecdh.X25519().NewPrivateKey(b)
	return e == nil && base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()) == public
}
func (c Config) ValidateState(s State) error {
	if e := c.Validate(); e != nil {
		return e
	}
	if s.Version != 1 {
		return errors.New("unsupported VPN state version; explicit upgrade or restore required")
	}
	if len(s.Peers) > 4096 {
		return errors.New("peer limit exceeded")
	}
	if s.Protocol != c.Protocol || !validPair(s.Identity.Private, s.Identity.Public) {
		return errors.New("invalid server identity or protocol")
	}
	if c.Protocol == "awg" {
		if s.Parameters == nil || s.Parameters.Validate() != nil {
			return errors.New("invalid AWG parameters")
		}
		seen := map[uint32]bool{}
		for _, h := range s.Identity.Headers {
			if h <= 4 || seen[h] {
				return errors.New("invalid AWG headers")
			}
			seen[h] = true
		}
	}
	prefix, _ := netip.ParsePrefix(c.Address)
	ids, ips, keys := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range s.Peers {
		a, e := netip.ParseAddr(p.Address)
		if e != nil || !prefix.Contains(a) || a == prefix.Addr() || a == prefix.Masked().Addr() || !prefix.Contains(a.Next()) || ids[p.ID] || ips[p.Address] || keys[p.Public] || !nameRE.MatchString(p.ID) || !validPublic(p.Public) || (p.Private != "" && !validPair(p.Private, p.Public)) {
			return errors.New("invalid or duplicate peer")
		}
		if _, e := awgserver.KeyHex(p.PSK); p.PSK != "" && e != nil {
			return errors.New("invalid peer PSK")
		}
		if p.ClientAddress != "" {
			v, e := netip.ParsePrefix(p.ClientAddress)
			if e != nil || v.Addr() != a {
				return errors.New("client address does not match peer")
			}
		}
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 100 {
			return errors.New("invalid peer name")
		}
		ids[p.ID] = true
		ips[p.Address] = true
		keys[p.Public] = true
	}
	// Import preview must enforce the same on-disk bound before publishing
	// its catalog entry; formatting and source metadata can expand the input.
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil || len(raw) > 4<<20 {
		return errors.New("VPN state exceeds size limit")
	}
	return nil
}
func (c Config) ServerIPC(s State) string {
	key, _ := awgserver.KeyHex(s.Identity.Private)
	params := "jc=0\njmin=0\njmax=0\ns1=0\ns2=0\nh1=1\nh2=2\nh3=3\nh4=4\n"
	if c.Protocol == "awg" {
		params = s.Parameters.IPC(s.Identity.Headers)
	}
	return fmt.Sprintf("private_key=%s\nlisten_port=%d\n%s", key, c.Listen(), params)
}
func PeerIPC(p Peer) string {
	key, _ := awgserver.KeyHex(p.Public)
	psk, _ := awgserver.KeyHex(p.PSK)
	if p.PSK == "" {
		psk = strings.Repeat("0", 64)
	}
	return fmt.Sprintf("public_key=%s\npreshared_key=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\n", key, psk, p.Address)
}
func (c Config) IPC(s State) (string, error) {
	if e := c.ValidateState(s); e != nil {
		return "", e
	}
	out := c.ServerIPC(s)
	for _, p := range s.Peers {
		if p.Enabled {
			out += PeerIPC(p)
		}
	}
	return out, nil
}
func (c Config) Client(s State, p Peer) (string, error) {
	if e := c.ValidateState(s); e != nil {
		return "", e
	}
	if p.Private == "" {
		return "", errors.New("client private key is not stored; configuration export unavailable")
	}
	address := p.ClientAddress
	if address == "" {
		bits := c.ClientPrefix
		if bits == 0 {
			bits = 32
		}
		address = fmt.Sprintf("%s/%d", p.Address, bits)
	}
	out := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = %s\nDNS = %s\nMTU = %d\n", p.Private, address, c.DNS, c.MTU)
	if c.Protocol == "awg" {
		out += s.Parameters.Client(s.Identity.Headers)
	}
	out += fmt.Sprintf("\n[Peer]\nPublicKey = %s\n", s.Identity.Public)
	if p.PSK != "" {
		out += "PresharedKey = " + p.PSK + "\n"
	}
	out += fmt.Sprintf("AllowedIPs = %s\nEndpoint = %s\nPersistentKeepalive = %d\n", strings.Join(c.ClientRoutes(), ", "), c.Endpoint, c.PersistentKeepalive())
	return out, nil
}

type Store struct {
	mu  sync.Mutex
	Dir string
}

func NewStore(dir string) *Store      { return &Store{Dir: dir} }
func (s *Store) path(c Config) string { return filepath.Join(s.Dir, c.ID+".json") }
func (s *Store) Read(c Config) (State, error) {
	var v State
	if e := c.Validate(); e != nil {
		return v, e
	}
	b, e := ReadBounded(s.path(c))
	if e != nil {
		return v, e
	}
	if e = json.Unmarshal(b, &v); e != nil {
		return v, errors.New("invalid instance state JSON")
	}
	return v, c.ValidateState(v)
}
func StatusPath(dir string, c Config) string { return filepath.Join(dir, c.ID+".status.json") }

func WriteJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if len(b) > 4<<20 {
		return errors.New("VPN state exceeds size limit")
	}
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".vpn-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e := backup.Replace(f.Name(), path); e != nil {
		return e
	}
	return syncDir(filepath.Dir(path))
}
func (s *Store) Ensure(c Config) error { _, e := s.Read(c); return e }
func (s *Store) Create(c Config) error {
	i, e := awgserver.NewIdentity()
	if e != nil {
		return e
	}
	state := State{Version: 1, Protocol: c.Protocol, Identity: *i, Peers: []Peer{}}
	if c.Protocol == "awg" {
		state.Parameters = DefaultParameters()
	}
	return s.CreateState(c, state)
}
func (s *Store) CreateState(c Config, state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := c.ValidateState(state); e != nil {
		return e
	}
	if e := os.MkdirAll(s.Dir, 0700); e != nil {
		return e
	}
	return backup.Publish(s.path(c), func() error {
		// Link a fully written inode into place; never overwrite another creator.
		b, e := json.MarshalIndent(state, "", "  ")
		if len(b) > 4<<20 {
			return errors.New("VPN state exceeds size limit")
		}
		if e != nil {
			return e
		}
		f, e := os.CreateTemp(s.Dir, ".create-*")
		if e != nil {
			return e
		}
		defer os.Remove(f.Name())
		if e = f.Chmod(0600); e == nil {
			_, e = f.Write(b)
		}
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		if e = os.Link(f.Name(), s.path(c)); e != nil {
			return e
		}
		return syncDir(s.Dir)
	})
}
func ReadBounded(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 4<<20+1))
	if len(b) > 4<<20 {
		return nil, errors.New("VPN state exceeds size limit")
	}
	return b, e
}
func syncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func validPublic(value string) bool {
	b, e := base64.StdEncoding.DecodeString(value)
	if e != nil || len(b) != 32 {
		return false
	}
	for _, v := range b {
		if v != 0 {
			return true
		}
	}
	return false
}

func (s *Store) Add(c Config, name string) (Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p Peer
	if strings.TrimSpace(name) == "" || len(name) > 100 {
		return p, errors.New("name must contain 1..100 bytes")
	}
	v, e := s.Read(c)
	if e != nil {
		return p, e
	}
	if len(v.Peers) >= 4096 {
		return p, errors.New("peer limit exceeded")
	}
	used := map[string]bool{}
	for _, p := range v.Peers {
		used[p.Address] = true
	}
	prefix, _ := netip.ParsePrefix(c.Address)
	for ip := prefix.Masked().Addr().Next(); prefix.Contains(ip.Next()); ip = ip.Next() {
		if ip == prefix.Addr() || used[ip.String()] {
			continue
		}
		key, e := awgserver.NewPeer(ip.String())
		if e != nil {
			return p, e
		}
		p = Peer{ID: "p-" + strings.ReplaceAll(ip.String(), ".", "-"), Name: name, Enabled: true, Peer: *key}
		v.Peers = append(v.Peers, p)
		return p, WriteJSON(s.path(c), v)
	}
	return p, errors.New("address pool exhausted")
}
func (s *Store) SetEnabled(c Config, id string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, e := s.Read(c)
	if e != nil {
		return e
	}
	for n := range v.Peers {
		if v.Peers[n].ID == id {
			v.Peers[n].Enabled = enabled
			return WriteJSON(s.path(c), v)
		}
	}
	return errors.New("unknown peer")
}
