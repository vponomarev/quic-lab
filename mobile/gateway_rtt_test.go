package mobile

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"github.com/quic-go/quic-go"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"quiclab/internal/gateway"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestGatewayRTTToggleWithoutReconnect(t *testing.T) {
	for _, mode := range []string{"quic", "https"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			g, sink := rttTestGateway(t, mode)
			connected := 0
			await := func(want string, limit time.Duration) {
				t.Helper()
				timer := time.NewTimer(limit)
				defer timer.Stop()
				for {
					select {
					case e := <-sink.events:
						kind := e["event"]
						if kind == "connected" {
							connected++
							if connected > 1 {
								t.Fatal("unexpected reconnect")
							}
						}
						if kind == "disconnected" {
							t.Fatal(e)
						}
						if want == "health" && kind == "echo" {
							t.Fatal("disabled RTT leaked")
						}
						if kind == want {
							return
						}
					case <-timer.C:
						t.Fatalf("missing %s", want)
					}
				}
			}
			await("health", 7*time.Second)
			await("health", 7*time.Second)
			await("health", 7*time.Second) // past the old 15-second HTTPS read deadline
			g.SetRTT(true, 1000)
			await("echo", 3*time.Second)
			g.SetRTT(false, 25000)
			await("health", 28*time.Second)
			g.SetRTT(true, 1000)
			await("echo", 3*time.Second)
			if !g.IsConnected() {
				t.Fatal("transport lost")
			}
		})
	}
}

func rttTestGateway(t *testing.T, mode string) (*Gateway, *policySink) {
	t.Helper()
	pair, cp, kp := testIdentity(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(ca, []byte(cp), 0600)
	tc, e := gateway.TLS(pair, ca)
	if e != nil {
		t.Fatal(e)
	}
	srv, _ := gateway.New("127.0.0.0/8", slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var addr string
	if mode == "quic" {
		ln, e := quic.ListenAddr("127.0.0.1:0", tc, &quic.Config{MaxIdleTimeout: 90 * time.Second, KeepAlivePeriod: gateway.VPNKeepAlive})
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { ln.Close() })
		addr = ln.Addr().String()
		go srv.ServeQUIC(ctx, ln)
	} else {
		cfg := tc.Clone()
		cfg.NextProtos = []string{"http/1.1"}
		ln, e := tls.Listen("tcp", "127.0.0.1:0", cfg)
		if e != nil {
			t.Fatal(e)
		}
		hs := &http.Server{Handler: http.HandlerFunc(srv.WebSocket)}
		t.Cleanup(func() { hs.Close() })
		addr = ln.Addr().String()
		go hs.Serve(ln)
	}
	sink := &policySink{make(chan map[string]any, 256)}
	g := NewGateway(sink)
	g.SetRTT(false, 1000)
	cfg, _ := json.Marshal(gatewayConfig{Transport: mode, Endpoint: addr, Hostname: "localhost", Certificate: cp, Key: kp, CA: cp})
	if e := g.Start(string(cfg), nil); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(g.Stop)

	return g, sink
}

// Keep an inbound-only TCP flow across the real 90s server echo deadline.
// No client-side traffic may be needed to receive the first message.
func TestSleepingVPNReceivesWithoutOutgoingTraffic(t *testing.T) {
	if testing.Short() {
		t.Skip("requires server echo timeout")
	}
	for _, mode := range []string{"quic", "https"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			g, sink := rttTestGateway(t, mode)
			g.SetRTT(true, 1000)
			awaitEcho := func() string {
				t.Helper()
				timeout := time.After(4 * time.Second)
				for {
					select {
					case ev := <-sink.events:
						if ev["event"] == "disconnected" {
							t.Fatal(ev)
						}
						if ev["event"] == "echo" {
							return ev["connection_id"].(string)
						}
					case <-timeout:
						t.Fatal("missing foreground echo")
					}
				}
			}
			id := awaitEcho()
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			st, err := g.dialStream(context.Background(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			peer, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			g.SetRTT(false, 900000)
			time.Sleep(93 * time.Second)
			if !g.IsConnected() {
				t.Fatal("idle echo killed the data tunnel")
			}
			if len(sink.events) > 0 {
				t.Fatalf("unexpected background activity: %v", <-sink.events)
			}
			if _, err = peer.Write([]byte("ring")); err != nil {
				t.Fatal(err)
			}
			st.SetDeadline(time.Now().Add(3 * time.Second))
			var got [4]byte
			if _, err = io.ReadFull(st, got[:]); err != nil || string(got[:]) != "ring" {
				t.Fatalf("incoming message: %q, %v", got, err)
			}
			g.SetRTT(true, 1000)
			if id != awaitEcho() {
				t.Fatal("resumed checks on a different connection")
			}
		})
	}
}

// A rejected echo stream must not turn a sleeping transport into a retry loop.
func TestSleepingProbeBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first, peer := net.Pipe()
		defer peer.Close()
		g := NewGateway(nil)
		g.SetRTT(false, 900000)
		var attempts atomic.Int32
		open := func(context.Context) (gateway.Stream, error) {
			attempts.Add(1)
			return nil, io.ErrClosedPipe
		}
		go g.probes.vpnHeartbeat(ctx, researchPipeStream{first}, open, g.emit)
		synctest.Wait()
		for i := int32(0); i < 2; i++ {
			time.Sleep(899 * time.Second)
			synctest.Wait()
			if attempts.Load() != i {
				t.Fatalf("early probe %d", attempts.Load())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if attempts.Load() != i+1 {
				t.Fatalf("missing probe %d", i+1)
			}
		}
		g.SetRTT(true, 1000)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if attempts.Load() != 3 {
			t.Fatal("foreground checks did not resume")
		}
	})
}

func TestSleepingVPNReportsTransportLoss(t *testing.T) {
	for _, mode := range []string{"quic", "https"} {
		t.Run(mode, func(t *testing.T) {
			g, sink := rttTestGateway(t, mode)
			g.SetRTT(false, 900000)
			if mode == "quic" {
				g.q.conn.CloseWithError(0, "lost")
			} else {
				g.mux.Close()
			}
			deadline := time.After(2 * time.Second)
			for {
				select {
				case ev := <-sink.events:
					if ev["event"] == "disconnected" {
						if g.IsConnected() {
							t.Fatal("transport still connected")
						}
						return
					}
				case <-deadline:
					t.Fatal("transport loss hidden by sleep interval")
				}
			}
		})
	}
}
