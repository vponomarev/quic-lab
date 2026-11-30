package vpninterface

import (
	"github.com/amnezia-vpn/amneziawg-go/conn"
	"github.com/amnezia-vpn/amneziawg-go/device"
	"github.com/amnezia-vpn/amneziawg-go/tun/tuntest"
	"quiclab/internal/awgserver"
	"strings"
	"testing"
)

func TestWorkerReconcilesWithoutCrossInstanceOrInvalidMutation(t *testing.T) {
	c := fixture("wg", "wg", "ql-wg")
	s := NewStore(t.TempDir())
	s.Create(c)
	s.Add(c, "phone")
	v, _ := s.Read(c)
	tunnel := tuntest.NewChannelTUN()
	d := device.NewDevice(tunnel.TUN(), conn.NewStdNetBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer d.Close()
	w := Worker{Config: c, Device: d}
	if e := w.Apply(v); e != nil {
		t.Fatal(e)
	}
	before, _ := d.IpcGet()
	if !strings.Contains(before, "allowed_ip=10.8.0.2/32") || strings.Contains(before, "s1=134") {
		t.Fatal("WG state", before)
	}
	bad := v
	bad.Peers = append([]Peer(nil), v.Peers...)
	bad.Peers[0].PSK = "bad"
	if w.Apply(bad) == nil {
		t.Fatal("bad state accepted")
	}
	after, _ := d.IpcGet()
	if before != after {
		t.Fatal("invalid update changed device")
	}
	v.Peers[0].Enabled = false
	if e := w.Apply(v); e != nil {
		t.Fatal(e)
	}
	after, _ = d.IpcGet()
	pub, _ := awgserver.KeyHex(v.Peers[0].Public)
	if strings.Contains(after, "public_key="+pub) {
		t.Fatal("revoked peer remains")
	}
}
