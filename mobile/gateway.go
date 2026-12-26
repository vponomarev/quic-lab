package mobile

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"
	"quiclab/internal/awg"
	"quiclab/internal/bond"
	"quiclab/internal/gateway"
	"quiclab/internal/protocol"
	"quiclab/internal/servertls"
	"quiclab/internal/vless"
)

type gatewayConfig struct {
	UnderlayAWGConfig   string `json:"underlay_awg_config,omitempty"`
	UnderlayVLESSConfig string `json:"underlay_vless_config,omitempty"`
	UnderlayEndpoint    string `json:"underlay_endpoint,omitempty"`
	VLESSConfig         string `json:"vless_config"`
	ServerName          string `json:"server_name,omitempty"`
	VerifyName          string `json:"verify_name,omitempty"`
	ControlURL          string `json:"control_url,omitempty"`
	AndroidVersionCode  int    `json:"android_version_code,omitempty"`
	DataVersion         int    `json:"data_version,omitempty"`
	BondCopyBudget      uint64 `json:"bond_copy_budget"`
	BondCellBudget      uint64 `json:"bond_cell_budget"`
	MaxAvailability     bool   `json:"max_availability"`
	InitialPath         string `json:"initial_path"`
	AWGProbeEndpoint    string `json:"awg_probe_endpoint"`
	TransitUDP          bool   `json:"transit_udp"`
	TransitEndpoint     string `json:"transit_endpoint"`
	DNS                 string `json:"dns"`
	AWGConfig           string `json:"awg_config"`
	Transport           string `json:"transport"`
	Endpoint            string `json:"endpoint"`
	Hostname            string `json:"hostname"`
	Certificate         string `json:"certificate"`
	Key                 string `json:"key"`
	CA                  string `json:"ca"`
}

// Gateway owns the proxy transport, separate from the existing echo experiment.
type Gateway struct {
	researchExit        researchExitRef
	research            *researchCollector
	vless               vless.Client
	exitEchoDialGate    diagnosticDialGate
	runtimeBond         *runtimeGateway
	muxOpenSlot         chan struct{}
	exitEchoParent      context.Context
	exitEchoWake        chan struct{}
	exitEchoProbeCancel context.CancelFunc
	exitEchoTarget      string
	exitEchoInterval    time.Duration
	exitEchoGeneration  uint64
	budget              *TrafficBudget
	bondCellUsed        uint64
	bondCellBlocked     bool
	bond                *bond.Mux
	bondToken           string
	bondPathGeneration  uint64
	bondDraining        []*bond.Mux
	bondBinders         map[string]SocketBinder
	probes              probePolicy
	direct              flowDialer // Set only before publishing a direct-only router backend.
	udpStream           bool
	datagrams           *gateway.DatagramMux
	awg                 *awg.Engine
	exitChecking        bool
	mu                  sync.Mutex
	q                   *Client
	mux                 *smux.Session
	cfg                 gatewayConfig
	tls                 *tls.Config
	sink                EventSink
	ctx                 context.Context
	cancel              context.CancelFunc
	tunStop             func()
	session             int64
}

func NewGateway(sink EventSink) *Gateway { return &Gateway{sink: sink} }
func (g *Gateway) emit(kind string, v map[string]any) {
	var show bool
	kind, show = g.probes.event(kind, v)
	if !show {
		return
	}
	if g.sink == nil {
		return
	}
	v["event"] = kind
	b, _ := json.Marshal(v)
	g.sink.OnEvent(string(b))
}
func (g *Gateway) Start(configJSON string, binder SocketBinder) error {
	return g.startWithContext(context.Background(), configJSON, binder)
}

func (g *Gateway) startWithContext(parent context.Context, configJSON string, binder SocketBinder) error {
	if err := parent.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancel != nil {
		return errors.New("gateway already running")
	}
	if e := json.Unmarshal([]byte(configJSON), &g.cfg); e != nil {
		return e
	}
	if _, err := g.cfg.validateUnderlay(); err != nil {
		return err
	}
	if g.cfg.hasUnderlay() && !g.cfg.MaxAvailability {
		return errors.New("underlay requires maximum availability")
	}
	g.budget = nil
	if b, ok := binder.(*budgetBinder); ok {
		g.budget = b.budget
		g.cfg.BondCellBudget = 0
	}
	if g.cfg.MaxAvailability && g.cfg.Transport != "quic" && g.cfg.Transport != "https" {
		return errors.New("maximum availability requires QUIC or HTTPS")
	}
	if g.cfg.Transport == "vless" {
		return g.startVLESSLocked(binder)
	}
	if g.cfg.Transport == "awg" {
		c, e := awg.Parse(g.cfg.AWGConfig)
		if e != nil {
			return e
		}
		if g.cfg.DNS != "" {
			if net.ParseIP(g.cfg.DNS).To4() == nil {
				return errors.New("IPv4 DNS required")
			}
			c.DNS = g.cfg.DNS
		}
		engine, e := awg.Start(c, g.cfg.Endpoint, binder)
		if e != nil {
			return e
		}
		g.awg = engine
		g.ctx, g.cancel = context.WithCancel(context.Background())
		g.session++
		g.emit("connected", map[string]any{"transport": "awg", "session": g.session, "detail": "AWG engine ready; waiting for tunnel probe"})
		probeEndpoint := g.cfg.AWGProbeEndpoint
		if probeEndpoint == "" {
			probeEndpoint = g.cfg.Endpoint
		}
		go g.awgHeartbeat(g.ctx, engine, probeEndpoint)
		if g.cfg.TransitEndpoint != "" {
			go g.transitHeartbeat(g.ctx, engine, g.cfg.TransitEndpoint)
		}
		return nil
	}
	if g.cfg.Transport != "quic" && g.cfg.Transport != "https" {
		return errors.New("choose quic, https, awg or vless")
	}
	physicalEndpoint := g.cfg.Endpoint
	if g.cfg.hasUnderlay() {
		physicalEndpoint = g.cfg.UnderlayEndpoint
	}
	host, _, e := net.SplitHostPort(physicalEndpoint)
	if e != nil || net.ParseIP(host).To4() == nil {
		return errors.New("numeric IPv4 endpoint required")
	}
	pair, e := tls.X509KeyPair([]byte(g.cfg.Certificate), []byte(g.cfg.Key))
	if e != nil {
		return fmt.Errorf("client identity: %w", e)
	}
	serverName, verifyName, e := g.cfg.tlsNames()
	if e != nil {
		return e
	}
	var roots *x509.CertPool
	if g.cfg.CA != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(g.cfg.CA)) {
			return errors.New("invalid server CA")
		}
	}
	g.tls, e = servertls.ClientConfig(servertls.ClientOptions{ServerName: serverName, VerifyName: verifyName, Roots: roots, Certificate: &pair})
	if e != nil {
		return e
	}
	g.tls.KeyLogWriter = debugKeyLog("vpn", serverName)
	if g.cfg.MaxAvailability {
		return g.startBond(binder)
	}
	if e = g.connectContext(parent, binder); e != nil {
		return e
	}
	return nil
}
func (g *Gateway) connect(binder SocketBinder) error {
	return g.connectContext(context.Background(), binder)
}
func (g *Gateway) connectContext(parent context.Context, binder SocketBinder) error {
	// This attempt owns a new lifetime: Reconnect canceled the old transport.
	// Capabilities must share the new lifetime, not inherit the canceled one.
	g.ctx, g.cancel = context.WithCancel(parent)
	if err := g.checkCapabilities(binder); err != nil {
		g.cancel()
		g.cancel = nil
		return err
	}
	if g.cfg.Transport == "quic" {
		g.q = NewClient(g.sink)
		g.q.probes = &g.probes
		g.q.gatewayTLS = g.tls.Clone()
		g.q.gatewayTLS.NextProtos = []string{gateway.ALPN}
		if e := g.q.startWithContext(g.ctx, g.cfg.Endpoint, g.cfg.Hostname, "", 100, binder); e != nil {
			g.cancel()
			g.cancel = nil
			g.q = nil
			return e
		}
		if g.q.conn.ConnectionState().SupportsDatagrams.Remote {
			g.datagrams = gateway.NewDatagramMux(g.q.conn)
		}
		if g.cfg.TransitEndpoint != "" {
			go g.transitHeartbeat(g.ctx, nil, g.cfg.TransitEndpoint)
		}
		return nil
	}
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	if binder != nil {
		dialer.Control = func(_, _ string, raw syscall.RawConn) error {
			var e error
			err := raw.Control(func(fd uintptr) { e = binder.Bind(int64(fd)) })
			if err != nil {
				return err
			}
			return e
		}
	}
	tr := &http.Transport{TLSClientConfig: g.tls.Clone(), DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		c, e := dialer.DialContext(ctx, "tcp4", g.cfg.Endpoint)
		if e != nil {
			return nil, e
		}
		return meterBoundConn(c, binder), nil
	}}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(g.ctx, 10*time.Second)
	defer cancel()
	_, port, _ := net.SplitHostPort(g.cfg.Endpoint)
	ws, _, e := websocket.Dial(ctx, "wss://"+net.JoinHostPort(g.cfg.Hostname, port)+"/tunnel", &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}})
	if e != nil {
		g.cancel()
		g.cancel = nil
		return e
	}
	ws.SetReadLimit(1 << 20)
	m, e := smux.Client(websocket.NetConn(g.ctx, ws, websocket.MessageBinary), gateway.MuxConfig())
	if e != nil {
		ws.CloseNow()
		g.cancel()
		g.cancel = nil
		return e
	}
	g.mux = m
	g.session++
	s, reply, e := gateway.OpenWithReply(g.ctx, func(context.Context) (gateway.Stream, error) {
		v, e := m.OpenStream()
		if e != nil {
			return nil, e
		}
		return gateway.NewMStream(v), nil
	}, "echo", "")
	if e != nil {
		m.Close()
		g.cancel()
		g.cancel = nil
		return e
	}
	g.udpStream = reply.UDPStream
	g.emit("connected", map[string]any{"transport": "https", "session": g.session, "detail": fmt.Sprintf("UDP over stream: %t", g.udpStream)})
	go g.heartbeat(g.ctx, m, s)
	if g.cfg.TransitEndpoint != "" {
		go g.transitHeartbeat(g.ctx, nil, g.cfg.TransitEndpoint)
	}
	return nil
}
func (g *Gateway) heartbeat(ctx context.Context, m *smux.Session, s gateway.Stream) {
	defer s.Close()
	start := time.Now()
	go func() {
		var seq uint64
		for g.probes.wait(ctx, 100*time.Millisecond) {
			seq++
			s.SetDeadline(time.Now().Add(45 * time.Second)) // allow a switch to 25s background probes
			if json.NewEncoder(s).Encode(protocol.Frame{Seq: seq, SentNS: time.Since(start).Nanoseconds()}) != nil {
				return
			}
		}
	}()
	scan := bufio.NewScanner(s)
	scan.Buffer(make([]byte, 1024), 4096)
	for scan.Scan() {
		var f protocol.Frame
		if json.Unmarshal(scan.Bytes(), &f) != nil {
			break
		}
		g.emit("echo", map[string]any{"rtt_ms": float64(time.Since(start).Nanoseconds()-f.SentNS) / 1e6, "connection_id": f.ConnectionID})
	}
	m.Close()
	if ctx.Err() == nil {
		g.emit("disconnected", map[string]any{"detail": "HTTPS tunnel closed; existing flows ended"})
	}
}
func (g *Gateway) open(ctx context.Context) (gateway.Stream, error) {
	g.mu.Lock()
	q, m, bonded := g.q, g.mux, g.bond
	g.mu.Unlock()
	if bonded != nil {
		stream, err := bonded.OpenStream(ctx)
		if err != bond.ErrDraining {
			return stream, err
		}
		g.mu.Lock()
		if g.bond == bonded {
			err = g.rotateBondLocked(ctx, bonded)
		} else {
			err = nil
		}
		replacement := g.bond
		g.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if replacement == nil {
			return nil, net.ErrClosed
		}
		return replacement.OpenStream(ctx)
	}
	if q != nil {
		q.op.Lock()
		c := q.conn
		q.op.Unlock()
		if c == nil {
			return nil, errors.New("QUIC disconnected")
		}
		s, e := c.OpenStreamSync(ctx)
		if e != nil {
			return nil, e
		}
		return gateway.QStream{Stream: s}, nil
	}
	if m != nil {
		return g.openMuxStream(ctx, m)
	}
	return nil, errors.New("gateway disconnected")
}
func (g *Gateway) PreparePath(key string, binder SocketBinder) error {
	g.mu.Lock()
	if g.cfg.Transport == "vless" {
		g.mu.Unlock()
		return errors.New("VLESS does not probe standby paths")
	}
	if g.awg != nil {
		g.mu.Unlock()
		return errors.New("AWG does not probe standby paths")
	}
	q := g.q
	cfg := g.cfg
	tc := g.tls.Clone()
	g.mu.Unlock()
	if q != nil {
		return q.PreparePath(key, binder)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	d := &net.Dialer{}
	if binder != nil {
		d.Control = func(_, _ string, raw syscall.RawConn) error {
			var e error
			err := raw.Control(func(fd uintptr) { e = binder.Bind(int64(fd)) })
			if err != nil {
				return err
			}
			return e
		}
	}
	started := time.Now()
	raw, e := d.DialContext(ctx, "tcp4", cfg.Endpoint)
	if e != nil {
		return e
	}
	c := tls.Client(meterBoundConn(raw, binder), tc)
	e = c.HandshakeContext(ctx)
	if e != nil {
		c.Close()
	}
	if e != nil {
		return e
	}
	c.Close()
	g.emit("standby_ready", map[string]any{"probe_ms": float64(time.Since(started)) / float64(time.Millisecond), "key": key})
	return nil
}
func (g *Gateway) MigrateTo(key string, binder SocketBinder) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cfg.Transport == "vless" {
		g.closeVLESSLocked()
		return g.startVLESSLocked(binder)
	}
	if g.awg != nil {
		return g.awg.Migrate(binder)
	}
	if g.q != nil {
		return g.q.MigrateTo(key, binder)
	}
	if g.cancel != nil {
		g.cancel()
	}
	if g.mux != nil {
		g.mux.Close()
		g.mux = nil
	}
	g.cancel = nil
	return g.connect(binder)
}
func (g *Gateway) InvalidatePath(key string) {
	g.mu.Lock()
	q := g.q
	g.mu.Unlock()
	if q != nil {
		q.InvalidatePath(key)
	}
}
func (g *Gateway) LocalAddress() string {
	g.mu.Lock()
	q := g.q
	isAWG := g.awg != nil
	isVLESS := g.vless != nil
	g.mu.Unlock()
	if isVLESS {
		return "vless"
	}
	if isAWG {
		return "awg"
	}
	if q != nil {
		return q.LocalAddress()
	}
	return "https"
}
func (g *Gateway) Stop() {
	g.mu.Lock()
	if g.research != nil {
		g.research.stop()
		g.research = nil
	}
	g.stopExitEchoLocked()
	if g.vless != nil {
		g.closeVLESSLocked()
	}
	g.terminateBondsLocked()
	for _, old := range g.bondDraining {
		old.Close()
	}
	g.bondDraining = nil
	g.bondBinders = nil
	if g.bond != nil {
		g.bond.Close()
		g.bond = nil
	}
	stop := g.tunStop
	g.tunStop = nil
	if g.cancel != nil {
		g.cancel()
		g.cancel = nil
	}
	if g.q != nil {
		g.q.Stop()
		g.q = nil
	}
	if g.mux != nil {
		g.mux.Close()
		g.mux = nil
	}
	g.datagrams = nil
	g.udpStream = false
	a := g.awg
	g.awg = nil
	g.mu.Unlock()
	if a != nil {
		a.Close()
	}
	if stop != nil {
		stop()
	}
}

// IsConnected reports transport liveness without treating a retained TUN as a
// connected VPN. Android owns retry scheduling and network selection.
func (g *Gateway) IsConnected() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.vless != nil {
		return g.ctx != nil && g.ctx.Err() == nil
	}
	if g.bond != nil {
		return g.bond.Context().Err() == nil
	}
	if g.awg != nil {
		return g.ctx != nil && g.ctx.Err() == nil
	}
	if g.q != nil {
		g.q.op.Lock()
		defer g.q.op.Unlock()
		return g.q.conn != nil && g.q.conn.Context().Err() == nil
	}
	return g.mux != nil && !g.mux.IsClosed()
}

// Reconnect replaces only the outer transport. Keep the Android TUN and its
// routing in place; old proxy streams end, new application flows can recover.
func (g *Gateway) Reconnect(binder SocketBinder) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.research.reset()
	if g.cfg.MaxAvailability {
		return errors.New("maximum availability requires RestartBond with path name")
	}
	if g.cfg.Transport == "vless" {
		g.closeVLESSLocked()
		return g.startVLESSLocked(binder)
	}
	if g.cfg.Transport == "awg" {
		return errors.New("AWG uses path migration")
	}
	if g.cancel != nil {
		g.cancel()
		g.cancel = nil
	}
	if g.q != nil {
		g.q.Stop()
		g.q = nil
	}
	if g.mux != nil {
		g.mux.Close()
		g.mux = nil
	}
	g.datagrams = nil
	g.udpStream = false
	return g.connect(binder)
}
