package vpninterface

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// ControlClient talks only to the local privileged lifecycle broker.
type ControlClient struct{ Socket string }
type ControlStatus struct {
	Active  bool   `json:"active"`
	State   string `json:"state"`
	Message string `json:"message"`
}

func (c ControlClient) Execute(ctx context.Context, action string, cfg Config) (ControlStatus, error) {
	var status ControlStatus
	switch action {
	case "apply", "start", "stop", "restart", "status":
	default:
		return status, errors.New("unsupported VPN control action")
	}
	if err := cfg.Validate(); err != nil {
		return status, err
	}
	if c.Socket == "" {
		c.Socket = "/run/quic-lab-vpn-control/control.sock"
	}
	ctx, cancel := context.WithTimeout(ctx, 310*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return status, fmt.Errorf("VPN control unavailable: %w", err)
	}
	defer conn.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	request, err := json.Marshal(struct {
		Action string `json:"action"`
		Config Config `json:"config"`
	}{action, cfg})
	if err != nil {
		return status, err
	}
	if len(request)+1 > 16384 {
		return status, errors.New("VPN control request too large")
	}
	if _, err = conn.Write(append(request, '\n')); err != nil {
		return status, err
	}
	line, err := bufio.NewReaderSize(conn, 16384).ReadSlice('\n')
	if err != nil {
		return status, fmt.Errorf("invalid VPN control response: %w", err)
	}
	var response struct {
		ControlStatus
		Error string `json:"error"`
	}
	if err = json.Unmarshal(line, &response); err != nil {
		return status, errors.New("invalid VPN control response")
	}
	if response.Error != "" {
		return response.ControlStatus, errors.New(response.Error)
	}
	if response.State != "active" && response.State != "inactive" {
		return status, errors.New("invalid VPN control status")
	}
	return response.ControlStatus, nil
}
