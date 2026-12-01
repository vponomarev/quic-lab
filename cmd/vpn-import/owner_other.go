//go:build !linux

package main

import "errors"

func validateDestinationOwner(string) error {
	return errors.New("applying VPN imports requires Linux; preview is read-only")
}
