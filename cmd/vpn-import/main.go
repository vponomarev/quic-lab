// vpn-import previews a legacy wg-easy/spcfox state import without exposing keys.
package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"quiclab/internal/vpninterface"
)

func run() error {
	source := flag.String("source", "", "legacy wg0.json path")
	config := flag.String("config", "", "explicit instance Config JSON path")
	dataDir := flag.String("data-dir", "", "destination state directory (required for apply)")
	apply := flag.Bool("apply", false, "create state after reviewing preview")
	expected := flag.String("expect-digest", "", "digest from reviewed preview (required for apply)")
	flag.Parse()
	if *source == "" || *config == "" || flag.NArg() != 0 {
		return errors.New("--source and --config are required; positional arguments are unsupported")
	}
	if *apply && (*dataDir == "" || *expected == "") {
		return errors.New("apply requires --data-dir and --expect-digest from reviewed preview")
	}
	raw, e := vpninterface.ReadBounded(*source)
	if e != nil {
		return errors.New("cannot read import source")
	}
	settings, e := vpninterface.ReadBounded(*config)
	if e != nil {
		return errors.New("cannot read import config")
	}
	var c vpninterface.Config
	decoder := json.NewDecoder(bytes.NewReader(settings))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid import config JSON")
	}
	result, e := vpninterface.PreviewImport(raw, c)
	if e != nil {
		return e
	}
	if *apply {
		if subtle.ConstantTimeCompare([]byte(*expected), []byte(result.Summary.Digest)) != 1 {
			return errors.New("preview digest mismatch; review source and config again")
		}
		if e = validateDestinationOwner(*dataDir); e != nil {
			return e
		}
		if e = vpninterface.NewStore(*dataDir).CreateState(result.Config, result.State); e != nil {
			return errors.New("cannot create imported state; destination may already exist")
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result.Summary)
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
