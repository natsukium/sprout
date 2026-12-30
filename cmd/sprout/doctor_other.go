//go:build !linux

package main

import "fmt"

func checkLinuxVirtualization() (string, error) {
	return "", fmt.Errorf("KVM exists only on Linux")
}

func containerOnlyHost() bool { return false }

var hostChecks []doctorCheck
