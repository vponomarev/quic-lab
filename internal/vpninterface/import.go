package vpninterface

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"quiclab/internal/awgserver"
)

type ImportResult struct {
	Config  Config
	State   State
	Summary ImportSummary
}

// ImportSummary deliberately contains no keys or source names supplied by a client.
type ImportSummary struct {
	Digest        string   `json:"digest"`
	Instance      string   `json:"instance"`
	Protocol      string   `json:"protocol"`
	ServerAddress string   `json:"server_address"`
	Endpoint      string   `json:"endpoint"`
	ListenPort    int      `json:"listen_port"`
	DNS           string   `json:"dns"`
	MTU           int      `json:"mtu"`
	ClientRoutes  []string `json:"client_routes"`
	Keepalive     int      `json:"keepalive"`
	Transport     string   `json:"transport"`
	Total         int      `json:"total"`
	Enabled       int      `json:"enabled"`
	Disabled      int      `json:"disabled"`
	Exportable    int      `json:"exportable"`
	Addresses     []string `json:"addresses"`
}

type legacyClient struct {
	ID        *string `json:"id"`
	Private   string  `json:"privateKey"`
	Public    string  `json:"publicKey"`
	PSK       string  `json:"preSharedKey"`
	Address   string  `json:"address"`
	Name      string  `json:"name"`
	Enabled   *bool   `json:"enabled"`
	CreatedAt string  `json:"createdAt"`
	UpdatedAt string  `json:"updatedAt"`
}

// PreviewImport is pure: it never writes state or generates replacement keys.
// All settings formerly supplied by container environment must be explicit.
func PreviewImport(raw []byte, c Config) (ImportResult, error) {
	var result ImportResult
	fail := func() (ImportResult, error) {
		return ImportResult{}, errors.New("invalid or unsupported legacy VPN data")
	}
	if len(raw) > 4<<20 {
		return fail()
	}
	if c.ListenPort == 0 || c.Keepalive == nil || len(c.ClientAllowedIPs) == 0 || c.Transport == "" {
		return result, errors.New("import requires explicit listen_port, keepalive, client_allowed_ips and transport")
	}
	if e := c.Validate(); e != nil {
		return result, e
	}
	if e := uniqueJSON(raw); e != nil {
		return fail()
	}
	var doc struct {
		Server  map[string]json.RawMessage `json:"server"`
		Clients map[string]json.RawMessage `json:"clients"`
	}
	if strictJSON(raw, &doc, "server", "clients") != nil || doc.Server == nil || doc.Clients == nil || len(doc.Clients) > 4096 {
		return fail()
	}
	server := doc.Server
	allowed := map[string]bool{"privateKey": true, "publicKey": true, "address": true}
	fields := []string{"jc", "jmin", "jmax", "s1", "s2", "h1", "h2", "h3", "h4"}
	for _, f := range fields {
		allowed[f] = true
	}
	for f := range server {
		if !allowed[f] {
			return fail()
		}
	}
	var private, public, address string
	if json.Unmarshal(server["privateKey"], &private) != nil || json.Unmarshal(server["address"], &address) != nil {
		return fail()
	}
	if v, ok := server["publicKey"]; ok && json.Unmarshal(v, &public) != nil {
		return fail()
	}
	public, e := importPublic(private, public)
	if e != nil {
		return fail()
	}
	sourceAddr, e := netip.ParseAddr(address)
	if e != nil {
		p, err := netip.ParsePrefix(address)
		if err != nil {
			return fail()
		}
		sourceAddr = p.Addr()
	}
	prefix, _ := netip.ParsePrefix(c.Address)
	if sourceAddr != prefix.Addr() {
		return result, errors.New("import address must preserve legacy server host address")
	}
	state := State{Version: 1, Protocol: c.Protocol, Identity: awgserver.Identity{Private: private, Public: public}, Peers: []Peer{}}
	if c.Protocol == "awg" {
		values := make([]uint32, 9)
		for i, f := range fields {
			v, ok := server[f]
			if !ok {
				return fail()
			}
			n, err := legacyNumber(v)
			if err != nil {
				return fail()
			}
			values[i] = n
		}
		state.Parameters = &Parameters{JC: int(values[0]), JMin: int(values[1]), JMax: int(values[2]), S1: int(values[3]), S2: int(values[4])}
		copy(state.Identity.Headers[:], values[5:])
	} else {
		for _, f := range fields {
			if _, ok := server[f]; ok {
				return fail()
			}
		}
	}
	ids := make([]string, 0, len(doc.Clients))
	for id := range doc.Clients {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var old legacyClient
		if strictJSON(doc.Clients[id], &old, "id", "privateKey", "publicKey", "preSharedKey", "address", "name", "enabled", "createdAt", "updatedAt") != nil || old.Enabled == nil {
			return fail()
		}
		// wg-easy stores the source ID both as a map key and inside the client.
		// Older exports may omit it; contradictory identities are never merged.
		if old.ID != nil && *old.ID != id {
			return fail()
		}
		pub, err := importPublic(old.Private, old.Public)
		if err != nil {
			return fail()
		}
		clientAddr, err := netip.ParsePrefix(old.Address)
		if err != nil {
			ip, err := netip.ParseAddr(old.Address)
			if err != nil || !ip.Is4() {
				return fail()
			}
			if c.ClientPrefix < 1 || c.ClientPrefix > 32 {
				return result, errors.New("bare legacy client addresses require explicit client_prefix")
			}
			clientAddr = netip.PrefixFrom(ip, c.ClientPrefix)
		}
		if !clientAddr.Addr().Is4() {
			return fail()
		}
		seed := id
		if seed == "" {
			seed = pub
		}
		hash := sha256.Sum256([]byte(seed))
		state.Peers = append(state.Peers, Peer{ID: "p-" + hex.EncodeToString(hash[:10]), Name: old.Name, Enabled: *old.Enabled, SourceID: id, CreatedAt: old.CreatedAt, UpdatedAt: old.UpdatedAt, ClientAddress: clientAddr.String(), Peer: awgserver.Peer{Private: old.Private, Public: pub, PSK: old.PSK, Address: clientAddr.Addr().String()}})
	}
	if e := c.ValidateState(state); e != nil {
		return fail()
	}
	configJSON, e := json.Marshal(c)
	if e != nil {
		return fail()
	}
	digest := sha256.New()
	digest.Write([]byte("vpn-import-v1\x00"))
	digest.Write(raw)
	digest.Write([]byte{0})
	digest.Write(configJSON)
	summary := ImportSummary{Digest: hex.EncodeToString(digest.Sum(nil)), Instance: c.ID, Protocol: c.Protocol, ServerAddress: c.Address, Endpoint: c.Endpoint, ListenPort: c.ListenPort, DNS: c.DNS, MTU: c.MTU, ClientRoutes: append([]string(nil), c.ClientRoutes()...), Keepalive: *c.Keepalive, Transport: c.Transport, Total: len(state.Peers), Addresses: []string{}}
	for _, p := range state.Peers {
		if p.Enabled {
			summary.Enabled++
		} else {
			summary.Disabled++
		}
		if p.Private != "" {
			summary.Exportable++
		}
		summary.Addresses = append(summary.Addresses, p.ClientAddress)
	}
	return ImportResult{Config: c, State: state, Summary: summary}, nil
}

func importPublic(private, public string) (string, error) {
	if private != "" {
		b, e := base64.StdEncoding.DecodeString(private)
		if e != nil {
			return "", errors.New("invalid key")
		}
		k, e := ecdh.X25519().NewPrivateKey(b)
		if e != nil {
			return "", errors.New("invalid key")
		}
		derived := base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
		if public != "" && public != derived {
			return "", errors.New("key mismatch")
		}
		public = derived
	}
	if !validPublic(public) {
		return "", errors.New("invalid key")
	}
	return public, nil
}
func legacyNumber(raw json.RawMessage) (uint32, error) {
	s := string(raw)
	if strings.HasPrefix(s, "\"") {
		if json.Unmarshal(raw, &s) != nil {
			return 0, errors.New("invalid parameter")
		}
	}
	n, e := strconv.ParseUint(s, 10, 32)
	return uint32(n), e
}
func strictJSON(raw []byte, v any, fields ...string) error {
	// encoding/json matches struct fields case-insensitively even with
	// DisallowUnknownFields. Check exact schema names before struct decoding;
	// client map IDs remain case-sensitive and are not schema field names.
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return errors.New("invalid JSON object")
	}
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}
	for field := range object {
		if !allowed[field] {
			return errors.New("unsupported JSON field")
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

// Reject duplicate fields before decoding; encoding/json otherwise accepts the last value.
func uniqueJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 32 {
			return errors.New("JSON nesting limit")
		}
		tok, e := d.Token()
		if e != nil {
			return e
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, e := d.Token()
				if e != nil {
					return e
				}
				s, ok := key.(string)
				if !ok || seen[s] {
					return errors.New("duplicate field")
				}
				seen[s] = true
				if e = value(depth + 1); e != nil {
					return e
				}
			}
		case '[':
			for d.More() {
				if e = value(depth + 1); e != nil {
					return e
				}
			}
		default:
			return errors.New("unexpected delimiter")
		}
		_, e = d.Token()
		return e
	}
	if e := value(0); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}
