package gateway

import (
	"testing"
	"time"

	"github.com/xtaci/smux"
)

func TestMuxKeepAlive(t *testing.T) {
	cfg := MuxConfig()
	if err := smux.VerifyConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.KeepAliveDisabled || cfg.KeepAliveInterval != 30*time.Second || cfg.KeepAliveTimeout != 90*time.Second {
		t.Fatalf("unexpected smux keepalive: disabled=%t interval=%v timeout=%v", cfg.KeepAliveDisabled, cfg.KeepAliveInterval, cfg.KeepAliveTimeout)
	}
}
