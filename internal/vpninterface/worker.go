package vpninterface

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"quiclab/internal/awgserver"
	"strconv"
	"strings"
	"time"
)

type Device interface {
	IpcSet(string) error
	IpcGet() (string, error)
}
type Worker struct {
	Config Config
	Device Device
	server string
	peers  map[string]string
}

func (w *Worker) Apply(s State) error {
	if e := w.Config.ValidateState(s); e != nil {
		return e
	}
	server := w.Config.ServerIPC(s)
	if w.server != "" && w.server != server {
		return errors.New("server identity changed: restart instance")
	}
	desired := map[string]string{}
	for _, p := range s.Peers {
		if p.Enabled {
			k, _ := awgserver.KeyHex(p.Public)
			desired[k] = PeerIPC(p)
		}
	}
	if w.server == "" {
		if e := w.Device.IpcSet(server); e != nil {
			return errors.New("device rejected server settings")
		}
		w.server = server
		w.peers = map[string]string{}
	}
	for k := range w.peers {
		if _, ok := desired[k]; !ok {
			if e := w.Device.IpcSet("public_key=" + k + "\nremove=true\n"); e != nil {
				return errors.New("peer revocation failed")
			}
			delete(w.peers, k)
		}
	}
	for k, v := range desired {
		if w.peers[k] != v {
			if e := w.Device.IpcSet(v); e != nil {
				return errors.New("peer update failed")
			}
			w.peers[k] = v
		}
	}
	return nil
}
func Revision(c Config, s State) string {
	b, _ := json.Marshal(struct {
		Config Config
		State  State
	}{c, s})
	v := sha256.Sum256(b)
	return hex.EncodeToString(v[:])
}

type PeerStatus struct {
	ID        string
	Handshake int64
	RX        uint64
	TX        uint64
}
type Status struct {
	PID      int
	Updated  time.Time
	Revision string
	Peers    []PeerStatus
}

func (w *Worker) Snapshot(s State) (Status, error) {
	v := Status{PID: os.Getpid(), Updated: time.Now().UTC(), Revision: Revision(w.Config, s)}
	raw, e := w.Device.IpcGet()
	if e != nil {
		return v, errors.New("cannot read device status")
	}
	ids := map[string]string{}
	for _, p := range s.Peers {
		k, _ := awgserver.KeyHex(p.Public)
		ids[k] = p.ID
	}
	var p *PeerStatus
	for _, line := range strings.Split(raw, "\n") {
		k, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if k == "public_key" {
			if id := ids[value]; id != "" {
				v.Peers = append(v.Peers, PeerStatus{ID: id})
				p = &v.Peers[len(v.Peers)-1]
			} else {
				p = nil
			}
			continue
		}
		if p == nil {
			continue
		}
		switch k {
		case "last_handshake_time_sec":
			p.Handshake, _ = strconv.ParseInt(value, 10, 64)
		case "rx_bytes":
			p.RX, _ = strconv.ParseUint(value, 10, 64)
		case "tx_bytes":
			p.TX, _ = strconv.ParseUint(value, 10, 64)
		}
	}
	return v, nil
}
