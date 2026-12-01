//go:build linux

package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"quiclab/internal/awgserver"
	"quiclab/internal/vpninterface"
	"testing"
)

func importInput(t *testing.T) (string, string, string, vpninterface.Config) {
	t.Helper()
	dir := t.TempDir()
	identity, _ := awgserver.NewIdentity()
	peer, _ := awgserver.NewPeer("10.8.0.2")
	keep := 25
	cfg := vpninterface.Config{ID: "imported", Protocol: "wg", Namespace: "ql-imported", Interface: "wg0", Endpoint: "vpn.example:51820", ListenPort: 51820, Address: "10.8.0.1/24", DNS: "1.1.1.1", AllowedIPs: []string{"0.0.0.0/0"}, ClientAllowedIPs: []string{"0.0.0.0/0"}, ClientPrefix: 24, Keepalive: &keep, MTU: 1280, Transport: "169.254.231.0/30"}
	source, _ := json.Marshal(map[string]any{"server": map[string]any{"privateKey": identity.Private, "publicKey": identity.Public, "address": "10.8.0.1"}, "clients": map[string]any{"original": map[string]any{"id": "original", "name": "phone", "address": peer.Address, "privateKey": peer.Private, "publicKey": peer.Public, "preSharedKey": peer.PSK, "enabled": true}}})
	result, e := vpninterface.PreviewImport(source, cfg)
	if e != nil {
		t.Fatal(e)
	}
	config, _ := json.Marshal(cfg)
	src := filepath.Join(dir, "source.json")
	settings := filepath.Join(dir, "config.json")
	if e := os.WriteFile(src, source, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(settings, config, 0600); e != nil {
		t.Fatal(e)
	}
	return src, settings, result.Summary.Digest, cfg
}
func invokeImport(t *testing.T, args ...string) error {
	t.Helper()
	oldArgs, oldFlags, oldStdout := os.Args, flag.CommandLine, os.Stdout
	f, e := os.CreateTemp(t.TempDir(), "output")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { os.Args = oldArgs; flag.CommandLine = oldFlags; os.Stdout = oldStdout; f.Close() }()
	os.Args = append([]string{"vpn-import"}, args...)
	flag.CommandLine = flag.NewFlagSet("vpn-import", flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	os.Stdout = f
	return run()
}
func TestImportCLIRejectsWrongDestinationOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to create a different-owner fixture")
	}
	for _, missingLeaf := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing", true: "new-child"}[missingLeaf], func(t *testing.T) {
			src, cfg, digest, _ := importInput(t)
			base := t.TempDir()
			if e := os.Chown(base, 65534, 65534); e != nil {
				t.Fatal(e)
			}
			dest := base
			if missingLeaf {
				dest = filepath.Join(base, "interfaces")
			}
			err := invokeImport(t, "--source", src, "--config", cfg, "--data-dir", dest, "--apply", "--expect-digest", digest)
			if err == nil {
				t.Fatal("root import created keys owned by root in another service user's store")
			}
			if _, e := os.Stat(filepath.Join(dest, "imported.json")); !os.IsNotExist(e) {
				t.Fatal("rejected import wrote state", e)
			}
		})
	}
}
func TestImportCLIPreviewApplyAndNoOverwrite(t *testing.T) {
	src, cfg, digest, c := importInput(t)
	dest := filepath.Join(t.TempDir(), "interfaces")
	if e := invokeImport(t, "--source", src, "--config", cfg, "--data-dir", dest); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(dest); !os.IsNotExist(e) {
		t.Fatal("preview created destination")
	}
	if e := invokeImport(t, "--source", src, "--config", cfg, "--data-dir", dest, "--apply", "--expect-digest", "wrong"); e == nil {
		t.Fatal("wrong digest accepted")
	}
	args := []string{"--source", src, "--config", cfg, "--data-dir", dest, "--apply", "--expect-digest", digest}
	if e := invokeImport(t, args...); e != nil {
		t.Fatal(e)
	}
	before, e := os.ReadFile(filepath.Join(dest, "imported.json"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e := vpninterface.NewStore(dest).Read(c); e != nil {
		t.Fatal(e)
	}
	if e := invokeImport(t, args...); e == nil {
		t.Fatal("overwrite accepted")
	}
	after, _ := os.ReadFile(filepath.Join(dest, "imported.json"))
	if string(before) != string(after) {
		t.Fatal("existing keys changed")
	}
}
