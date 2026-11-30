package vpninterface

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
)

// Configs overlays explicitly managed definitions on startup definitions.
func (s *Store) Configs(startup []Config) ([]Config, error) {
	all := map[string]Config{}
	for _, c := range startup {
		all[c.ID] = c
	}
	raw, e := ReadBounded(filepath.Join(s.Dir, "catalog.json"))
	if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	if e == nil {
		var saved []Config
		if json.Unmarshal(raw, &saved) != nil {
			return nil, errors.New("invalid VPN catalog")
		}
		if e := ValidateAll(saved); e != nil {
			return nil, e
		}
		for _, c := range saved {
			all[c.ID] = c
		}
	}
	out := make([]Config, 0, len(all))
	for _, c := range all {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, ValidateAll(out)
}
func (s *Store) Register(c Config, startup []Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, e := s.Configs(startup)
	if e != nil {
		return e
	}
	found := false
	for _, old := range all {
		if old.ID == c.ID {
			if !reflect.DeepEqual(old, c) {
				return errors.New("instance already exists with different settings")
			}
			found = true
		}
	}
	if !found {
		all = append(all, c)
	}
	if e := ValidateAll(all); e != nil {
		return e
	}
	if e := os.MkdirAll(s.Dir, 0700); e != nil {
		return e
	}
	return WriteJSON(filepath.Join(s.Dir, "catalog.json"), all)
}
func (s *Store) Update(c Config, startup []Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, e := s.Configs(startup)
	if e != nil {
		return e
	}
	if _, e = s.Read(c); e != nil {
		return e
	}
	found := false
	for n, old := range all {
		if old.ID == c.ID {
			if old.Protocol != c.Protocol || old.Address != c.Address {
				return errors.New("protocol/address changes require a separate instance")
			}
			all[n] = c
			found = true
		}
	}
	if !found {
		return errors.New("unknown instance")
	}
	if e := ValidateAll(all); e != nil {
		return e
	}
	return WriteJSON(filepath.Join(s.Dir, "catalog.json"), all)
}
