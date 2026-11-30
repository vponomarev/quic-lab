//go:build linux

package vpninterface

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"quiclab/internal/awg"
	"quiclab/internal/backup"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Run under unshare --mount --net with a private /run/netns mount.
func TestLiveOverlappingNamespaces(t *testing.T) {
	if os.Getenv("QUIC_LAB_VPN_NET_TEST") != "1" {
		t.Skip("requires isolated Linux network and mount namespaces")
	}
	helper, worker := os.Getenv("QUIC_LAB_VPN_HELPER"), os.Getenv("QUIC_LAB_VPN_WORKER")
	run := func(args ...string) {
		t.Helper()
		if b, e := exec.Command(args[0], args[1:]...).CombinedOutput(); e != nil {
			t.Fatalf("%v: %v %s", args, e, b)
		}
	}
	run("ip", "link", "set", "lo", "up")
	run("ip", "addr", "add", "192.0.2.1/32", "dev", "lo")
	listener, e := net.Listen("tcp4", "192.0.2.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	sources := make(chan string, 4)
	go func() {
		for {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); sources <- c.RemoteAddr().String(); io.Copy(c, c) }()
		}
	}()
	dir := t.TempDir()
	store := NewStore(dir)
	for n, protocol := range []string{"wg", "awg"} {
		c := fixture("live-"+protocol, protocol, "ql-live-"+protocol)
		c.Endpoint = fmt.Sprintf("vpn.example:%d", 52090+n)
		if e := store.Create(c); e != nil {
			t.Fatal(e)
		}
		peer, e := store.Add(c, "phone")
		if e != nil {
			t.Fatal(e)
		}
		s, _ := store.Read(c)
		cfg := map[string]any{"data_dir": dir, "instance": c, "transport": fmt.Sprintf("169.254.%d.0/30", 231+n)}
		b, _ := json.Marshal(cfg)
		file := filepath.Join(dir, c.ID+"-config.json")
		os.WriteFile(file, b, 0600)
		run("python3", helper, "start", "--config", file)
		t.Cleanup(func() {
			tag := fmt.Sprintf("%x", sha256.Sum256([]byte(c.ID)))[:8]
			// Simulate a firewall reload removing one owned hook before cleanup.
			run("iptables", "-w", "-t", "filter", "-D", "FORWARD", "-j", "QLV_"+tag)
			run("python3", helper, "stop", "--config", file)
			run("python3", helper, "stop", "--config", file)
		})
		// A missing namespace switch must never silently create a tunnel on the host.
		if out, e := exec.Command(worker, "-config", file).CombinedOutput(); e == nil || !strings.Contains(string(out), "not in its configured") {
			t.Fatalf("namespace guard: %v %s", e, out)
		}
		cmd := exec.Command("ip", "netns", "exec", c.Namespace, worker, "-config", file)
		cmd.Stderr = os.Stderr
		if e := cmd.Start(); e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { cmd.Process.Signal(syscall.SIGTERM); cmd.Wait() })
		for end := time.Now().Add(5 * time.Second); ; {
			if _, e := os.Stat(StatusPath(dir, c)); e == nil {
				break
			}
			if time.Now().After(end) {
				t.Fatal("worker did not publish status")
			}
			time.Sleep(50 * time.Millisecond)
		}

		if protocol == "wg" && os.Getenv("QUIC_LAB_WG_TOOL") != "" {
			wg := os.Getenv("QUIC_LAB_WG_TOOL")
			run("ip", "netns", "add", "ql-live-kernel")
			t.Cleanup(func() { run("ip", "netns", "del", "ql-live-kernel") })
			run("ip", "link", "add", "kernel-host", "type", "veth", "peer", "name", "eth0", "netns", "ql-live-kernel")
			t.Cleanup(func() { run("ip", "link", "del", "kernel-host") })
			run("ip", "addr", "add", "198.18.0.1/30", "dev", "kernel-host")
			run("ip", "link", "set", "kernel-host", "up")
			run("ip", "-n", "ql-live-kernel", "addr", "add", "198.18.0.2/30", "dev", "eth0")
			run("ip", "-n", "ql-live-kernel", "link", "set", "eth0", "up")
			run("ip", "-n", "ql-live-kernel", "link", "set", "lo", "up")
			run("ip", "-n", "ql-live-kernel", "link", "add", "wg-client", "type", "wireguard")
			kernelCfg := fmt.Sprintf("[Interface]\nPrivateKey = %s\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nAllowedIPs = 192.0.2.1/32\nEndpoint = 198.18.0.1:52090\nPersistentKeepalive = 1\n", peer.Private, s.Identity.Public, peer.PSK)
			kfile := filepath.Join(dir, "kernel.conf")
			os.WriteFile(kfile, []byte(kernelCfg), 0600)
			run("ip", "netns", "exec", "ql-live-kernel", wg, "setconf", "wg-client", kfile)
			run("ip", "-n", "ql-live-kernel", "addr", "add", "10.8.0.2/32", "dev", "wg-client")
			run("ip", "-n", "ql-live-kernel", "link", "set", "wg-client", "up")
			run("ip", "-n", "ql-live-kernel", "route", "add", "192.0.2.1/32", "dev", "wg-client")
			run("ip", "netns", "exec", "ql-live-kernel", "ping", "-c", "2", "-W", "3", "192.0.2.1")
			// Stop kernel peer before testing the same identity with the userspace client.
			run("ip", "-n", "ql-live-kernel", "link", "del", "wg-client")
		}
		if lock, err := backup.AcquireInstallationLock(filepath.Dir(dir), true); err == nil {
			lock.Close()
			t.Fatal("restore allowed while worker active")
		}
		conf, _ := c.Client(s, peer)
		parsed, e := awg.Parse(conf)
		if e != nil {
			t.Fatal(e)
		}
		engine, e := awg.Start(parsed, fmt.Sprintf("169.254.%d.2:%d", 231+n, 52090+n), nil)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(engine.Close)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		socket, e := engine.DialContext(ctx, "tcp", listener.Addr().String())
		cancel()
		if e != nil {
			t.Fatal(protocol, e)
		}
		socket.SetDeadline(time.Now().Add(5 * time.Second))
		message := "namespace-" + protocol
		socket.Write([]byte(message))
		reply := make([]byte, len(message))
		_, e = io.ReadFull(socket, reply)
		socket.Close()
		if e != nil || string(reply) != message {
			t.Fatal(protocol, "echo failed", e)
		}
		select {
		case src := <-sources:
			if !strings.HasPrefix(src, fmt.Sprintf("169.254.%d.2:", 231+n)) {
				t.Fatal("inner source escaped namespace", src)
			}
		case <-time.After(time.Second):
			t.Fatal("missing source")
		}
	}
	out, e := exec.Command("ip", "-4", "route", "show").Output()
	if e != nil || strings.Contains(string(out), "10.8.0.0") {
		t.Fatal("overlapping subnet leaked to host", string(out), e)
	}
}

// TestLiveBoundedLoad is an opt-in stability exercise, not a capacity benchmark.
// It runs 24 synthetic clients (12 each WG/AWG) with concurrent TCP/UDP echo.
// QUIC_LAB_VPN_LOAD_DURATION defaults to 30s and is bounded to 5s..2m.
func TestLiveBoundedLoad(t *testing.T) {
	if os.Getenv("QUIC_LAB_VPN_NET_TEST") != "1" || os.Getenv("QUIC_LAB_VPN_LOAD_TEST") != "1" {
		t.Skip("requires opt-in isolated Linux VPN load fixture")
	}
	duration := 30 * time.Second
	if raw := os.Getenv("QUIC_LAB_VPN_LOAD_DURATION"); raw != "" {
		var err error
		duration, err = time.ParseDuration(raw)
		if err != nil || duration < 5*time.Second || duration > 2*time.Minute {
			t.Fatal("load duration must be 5s..2m")
		}
	}
	helper, worker := os.Getenv("QUIC_LAB_VPN_HELPER"), os.Getenv("QUIC_LAB_VPN_WORKER")
	if helper == "" || worker == "" {
		t.Fatal("helper and worker paths required")
	}
	run := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if out, e := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput(); e != nil {
			t.Fatalf("fixture command %s failed: %v %s", args[0], e, out)
		}
	}
	run("ip", "link", "set", "lo", "up")
	run("ip", "addr", "replace", "192.0.2.2/32", "dev", "lo")
	tcp, e := net.Listen("tcp4", "192.0.2.2:0")
	if e != nil {
		t.Fatal(e)
	}
	defer tcp.Close()
	udp, e := net.ListenPacket("udp4", "192.0.2.2:0")
	if e != nil {
		t.Fatal(e)
	}
	defer udp.Close()
	go func() {
		for {
			c, e := tcp.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); c.SetDeadline(time.Now().Add(duration + time.Minute)); io.Copy(c, c) }()
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, e := udp.ReadFrom(buf)
			if e != nil {
				return
			}
			if _, e = udp.WriteTo(buf[:n], addr); e != nil {
				return
			}
		}
	}()
	type client struct {
		engine   *awg.Engine
		config   string
		endpoint string
		id       string
		protocol string
	}
	type instance struct {
		config  Config
		state   State
		file    string
		cmd     *exec.Cmd
		done    chan error
		clients []*client
	}
	var instances []*instance
	store := NewStore(t.TempDir())
	stop := func(in *instance) {
		t.Helper()
		if in.cmd == nil {
			return
		}
		in.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-in.done:
		case <-time.After(5 * time.Second):
			in.cmd.Process.Kill()
			<-in.done
			t.Error("worker required forced shutdown")
		}
		in.cmd = nil
	}
	start := func(in *instance) {
		t.Helper()
		cmd := exec.Command("ip", "netns", "exec", in.config.Namespace, worker, "-config", in.file)
		cmd.Stderr = os.Stderr
		if e := cmd.Start(); e != nil {
			t.Fatal(e)
		}
		in.cmd = cmd
		in.done = make(chan error, 1)
		go func() { in.done <- cmd.Wait() }()
	}
	waitStatus := func(in *instance, want State) {
		t.Helper()
		end := time.Now().Add(8 * time.Second)
		for time.Now().Before(end) {
			raw, e := os.ReadFile(StatusPath(store.Dir, in.config))
			var status Status
			if e == nil && json.Unmarshal(raw, &status) == nil && status.PID == in.cmd.Process.Pid && status.Revision == Revision(in.config, want) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("worker did not confirm desired revision")
	}
	openClient := func(cl *client) {
		t.Helper()
		parsed, e := awg.Parse(cl.config)
		if e != nil {
			t.Fatal(e)
		}
		cl.engine, e = awg.Start(parsed, cl.endpoint, nil)
		if e != nil {
			t.Fatal(e)
		}
	}
	for n, protocol := range []string{"wg", "awg"} {
		c := fixture("load-"+protocol, protocol, "ql-load-"+protocol)
		c.Endpoint = fmt.Sprintf("vpn.example:%d", 52110+n)
		c.Transport = fmt.Sprintf("169.254.%d.0/30", 241+n)
		if e := store.Create(c); e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 12; i++ {
			if _, e := store.Add(c, fmt.Sprintf("synthetic-%02d", i)); e != nil {
				t.Fatal(e)
			}
		}
		s, e := store.Read(c)
		if e != nil {
			t.Fatal(e)
		}
		in := &instance{config: c, state: s, file: filepath.Join(store.Dir, c.ID+"-config.json")}
		instances = append(instances, in)
		if e := WriteJSON(in.file, map[string]any{"data_dir": store.Dir, "instance": c, "transport": c.Transport}); e != nil {
			t.Fatal(e)
		}
		run("python3", helper, "start", "--config", in.file)
		t.Cleanup(func() {
			for _, cl := range in.clients {
				if cl.engine != nil {
					cl.engine.Close()
				}
			}
			stop(in)
			run("python3", helper, "stop", "--config", in.file)
		})
		start(in)
		waitStatus(in, s)
		for _, p := range s.Peers {
			conf, e := c.Client(s, p)
			if e != nil {
				t.Fatal(e)
			}
			cl := &client{config: conf, endpoint: fmt.Sprintf("169.254.%d.2:%d", 241+n, 52110+n), id: p.ID, protocol: protocol}
			openClient(cl)
			in.clients = append(in.clients, cl)
		}
	}
	addresses := map[string]string{"tcp4": tcp.Addr().String(), "udp4": udp.LocalAddr().String()}
	exchange := func(cl *client, network string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, e := cl.engine.DialContext(ctx, network, addresses[network])
		if e != nil {
			return e
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(timeout))
		payload := bytes.Repeat([]byte(cl.protocol+"/"+cl.id+"/"), 24)
		if _, e = conn.Write(payload); e != nil {
			return e
		}
		reply := make([]byte, len(payload))
		if _, e = io.ReadFull(conn, reply); e != nil {
			return e
		}
		if !bytes.Equal(payload, reply) {
			return fmt.Errorf("echo payload mismatch")
		}
		return nil
	}
	// Warmup is outside the measurement window; every client must prove both paths.
	for _, in := range instances {
		for _, cl := range in.clients {
			for _, network := range []string{"tcp4", "udp4"} {
				if e := exchange(cl, network, 5*time.Second); e != nil {
					t.Fatalf("warmup %s %s: %v", cl.protocol, network, e)
				}
			}
		}
	}
	loadCtx, cancelLoad := context.WithTimeout(context.Background(), duration)
	defer cancelLoad()
	type loadResult struct {
		protocol, network string
		count             int
		err               error
	}
	results := make(chan loadResult, 48)
	var wg sync.WaitGroup
	for _, in := range instances {
		for _, cl := range in.clients {
			for _, network := range []string{"tcp4", "udp4"} {
				wg.Add(1)
				go func(cl *client, network string) {
					defer wg.Done()
					r := loadResult{protocol: cl.protocol, network: network}
					defer func() { results <- r }()
					for {
						select {
						case <-loadCtx.Done():
							return
						default:
						}
						if e := exchange(cl, network, 3*time.Second); e != nil {
							r.err = e
							cancelLoad()
							return
						}
						r.count++
						select {
						case <-loadCtx.Done():
							return
						case <-time.After(100 * time.Millisecond):
						}
					}
				}(cl, network)
			}
		}
	}
	wg.Wait()
	close(results)
	counts := map[string]int{}
	for r := range results {
		if r.err != nil {
			t.Errorf("load %s/%s failed after %d exchanges: %v", r.protocol, r.network, r.count, r.err)
		}
		if r.count == 0 {
			t.Error("client completed no load exchanges")
		}
		counts[r.protocol+"/"+r.network] += r.count
	}
	if t.Failed() {
		return
	}
	t.Logf("bounded %s stability window, 12 peers/protocol, completed echoes: %v", duration, counts)
	for _, in := range instances {
		if e := store.SetEnabled(in.config, in.clients[0].id, false); e != nil {
			t.Fatal(e)
		}
		revoked, e := store.Read(in.config)
		if e != nil {
			t.Fatal(e)
		}
		waitStatus(in, revoked)
		for _, network := range []string{"tcp4", "udp4"} {
			if e := exchange(in.clients[0], network, 1500*time.Millisecond); e == nil {
				t.Fatalf("revoked %s peer still passes %s traffic", in.config.Protocol, network)
			}
			if e := exchange(in.clients[1], network, 3*time.Second); e != nil {
				t.Fatalf("revocation affected active %s peer: %v", in.config.Protocol, e)
			}
		}
		stop(in)
		start(in)
		waitStatus(in, revoked)
		after, e := store.Read(in.config)
		if e != nil || !reflect.DeepEqual(revoked, after) {
			t.Fatal("worker restart changed persisted keys/state", e)
		}
		// Recreate clients with their original exported keys to force a fresh
		// handshake after the server lost its ephemeral session state.
		for i, cl := range in.clients {
			cl.engine.Close()
			cl.engine = nil
			openClient(cl)
			for _, network := range []string{"tcp4", "udp4"} {
				err := exchange(cl, network, 3*time.Second)
				if i == 0 && err == nil {
					t.Fatalf("restart re-enabled revoked %s peer", cl.protocol)
				}
				if i > 0 && err != nil {
					t.Fatalf("restart recovery %s/%s: %v", cl.protocol, network, err)
				}
			}
		}
	}
}
