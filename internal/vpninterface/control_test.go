package vpninterface

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"testing"
)

func TestControlRejectsUnknownAction(t *testing.T) {
	_, err := (ControlClient{}).Execute(context.Background(), "shell", Config{})
	if err == nil {
		t.Fatal("unknown action accepted")
	}
}
func TestControlCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (ControlClient{Socket: "missing.sock"}).Execute(ctx, "status", Config{ID: "bad/../path"})
	if err == nil {
		t.Fatal("invalid request accepted")
	}
}

func TestControlUnixRoundTrip(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("Unix sockets unavailable: %v", err)
	}
	defer listener.Close()
	cfg := Config{ID: "test", Protocol: "wg", Namespace: "test-ns", Interface: "wg0", Endpoint: "vpn.example:51820", Address: "10.98.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, MTU: 1380, Transport: "169.254.90.0/30"}
	done := make(chan error, 1)
	go func() {
		conn, e := listener.Accept()
		if e != nil {
			done <- e
			return
		}
		defer conn.Close()
		var req struct {
			Action string `json:"action"`
			Config Config `json:"config"`
		}
		if e = json.NewDecoder(conn).Decode(&req); e != nil {
			done <- e
			return
		}
		if req.Action != "status" || req.Config.ID != "test" {
			done <- fmt.Errorf("unexpected request: %+v", req)
			return
		}
		_, e = io.WriteString(conn, "{\"active\":true,\"state\":\"active\",\"message\":\"\"}\n")
		done <- e
	}()
	status, err := (ControlClient{Socket: socket}).Execute(context.Background(), "status", cfg)
	if err != nil || !status.Active {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
