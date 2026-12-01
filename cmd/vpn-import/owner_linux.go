//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Refuse creating 0600 identity files under a different service UID, including
// when the leaf directory is missing. In particular root must not silently
// create files which the panel's DynamicUser cannot read.
func validateDestinationOwner(dir string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("--data-dir must be absolute")
	}
	path := filepath.Clean(dir)
	for {
		info, e := os.Stat(path)
		if os.IsNotExist(e) {
			parent := filepath.Dir(path)
			if parent == path {
				return errors.New("cannot resolve destination owner")
			}
			path = parent
			continue
		}
		if e != nil {
			return errors.New("cannot inspect destination ownership")
		}
		if !info.IsDir() {
			return errors.New("destination or its parent is not a directory")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("cannot determine destination owner")
		}
		if int(stat.Uid) != os.Geteuid() {
			return fmt.Errorf("destination belongs to UID %d; run import as that service user, or use panel import; no state was written", stat.Uid)
		}
		return nil
	}
}
