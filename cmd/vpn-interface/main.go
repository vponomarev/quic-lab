//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"github.com/amnezia-vpn/amneziawg-go/conn"
	"github.com/amnezia-vpn/amneziawg-go/device"
	"github.com/amnezia-vpn/amneziawg-go/tun"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"quiclab/internal/backup"
	"quiclab/internal/vpninterface"
	"syscall"
	"time"
)

func main() {
	if e := run(); e != nil {
		log.Fatal(e)
	}
}
func run() error {
	file := flag.String("config", "", "instance config JSON")
	check := flag.Bool("check-config", false, "validate configuration and stored keys without changing network state")
	flag.Parse()
	b, e := os.ReadFile(*file)
	if e != nil {
		return e
	}
	var cfg struct {
		DataDir  string              `json:"data_dir"`
		Instance vpninterface.Config `json:"instance"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return errors.New("invalid worker configuration")
	}
	c := cfg.Instance
	if e = c.Validate(); e != nil {
		return e
	}
	if !filepath.IsAbs(cfg.DataDir) {
		return errors.New("data_dir must be absolute")
	}
	if *check {
		_, e := vpninterface.NewStore(cfg.DataDir).Read(c)
		return e
	}
	expected, e := os.Stat(filepath.Join("/run/netns", c.Namespace))
	if e != nil {
		return e
	}
	actual, e := os.Stat("/proc/self/ns/net")
	if e != nil {
		return e
	}
	if !os.SameFile(expected, actual) {
		return errors.New("worker is not in its configured network namespace")
	}
	installation, e := backup.AcquireInstallationLock(filepath.Dir(cfg.DataDir), false)
	if e != nil {
		return e
	}
	defer installation.Close()
	lock, e := os.OpenFile(filepath.Join(cfg.DataDir, c.ID+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return errors.New("instance worker already running")
	}
	store := vpninterface.NewStore(cfg.DataDir)
	state, e := store.Read(c)
	if e != nil {
		return e
	}
	if e = exec.Command("ip", "link", "show", c.Interface).Run(); e == nil {
		return errors.New("interface already exists")
	}
	t, e := tun.CreateTUN(c.Interface, c.MTU)
	if e != nil {
		return e
	}
	d := device.NewDevice(t, conn.NewStdNetBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer d.Close()
	w := vpninterface.Worker{Config: c, Device: d}
	if e = w.Apply(state); e != nil {
		return e
	}
	for _, args := range [][]string{{"address", "add", c.Address, "dev", c.Interface}, {"link", "set", c.Interface, "up"}} {
		if exec.Command("ip", args...).Run() != nil {
			return errors.New("cannot configure tunnel interface")
		}
	}
	if e = d.Up(); e != nil {
		return e
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		state, e = store.Read(c)
		if e != nil {
			return e
		}
		if e = w.Apply(state); e != nil {
			return e
		}
		status, e := w.Snapshot(state)
		if e != nil {
			return e
		}
		if e = vpninterface.WriteJSON(vpninterface.StatusPath(cfg.DataDir, c), status); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
