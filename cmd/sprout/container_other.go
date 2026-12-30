//go:build !linux

package main

import "errors"

var errContainerLinuxOnly = errors.New("the container backend runs only on Linux")

func runContainer(containerRunOpts) error   { return errContainerLinuxOnly }
func containerInit(containerInitOpts) error { return errContainerLinuxOnly }
