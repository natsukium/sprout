//go:build !linux

package main

import "errors"

func runNspawnNet(_, _, _, _, _ string) error {
	return errors.New("the nspawn backend runs only on Linux")
}
