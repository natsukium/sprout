//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// From linux/kvm.h: KVM_GET_API_VERSION is _IO(KVMIO, 0x00), and QEMU refuses
// any API version other than 12.
const (
	kvmGetAPIVersion = 0xAE00
	kvmAPIVersion    = 12
)

// Opening read-write proves the current user can hand the device to QEMU, and
// the ioctl proves the path is KVM rather than any openable file.
const kvmDevice = "/dev/kvm"

func checkLinuxVirtualization() (string, error) {
	detail, kvmErr := checkKVM(kvmDevice)
	if kvmErr == nil {
		return detail, nil
	}
	return withoutKVM(kvmErr, checkContainerHost())
}

func withoutKVM(kvmErr, containerErr error) (string, error) {
	if containerErr != nil {
		return "", fmt.Errorf("%w; the `container` backend boots guests without KVM, but cannot run here either: %v", kvmErr, containerErr)
	}
	return "no usable KVM, so only the `container` backend can boot guests here (root, loop devices, /dev/net/tun and cgroup v2 are available)", nil
}

func containerOnlyHost() bool {
	_, err := checkKVM(kvmDevice)
	return err != nil && checkContainerHost() == nil
}

func checkContainerHost() error {
	if os.Geteuid() != 0 {
		return errors.New("it needs sprout to run as root")
	}
	for _, dev := range []string{"/dev/loop-control", "/dev/net/tun"} {
		f, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("it needs %s: %w", dev, err)
		}
		f.Close()
	}
	cg, err := mountCgroup2()
	if err != nil {
		return fmt.Errorf("it needs a cgroup v2 hierarchy: %w", err)
	}
	return cg.Close()
}

func checkKVM(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%s not found — KVM is unavailable: enable virtualization in the BIOS, load the kvm and kvm_intel/kvm_amd modules (lsmod | grep kvm), and retry", path)
		}
		if os.IsPermission(err) {
			return "", fmt.Errorf("%s exists but is not usable by the current user (%v) — add the user to the kvm group (usermod -aG kvm, then log back in) or fix the device ACL (getfacl %s)", path, err, path)
		}
		return "", fmt.Errorf("%s is not usable (%v)", path, err)
	}
	defer f.Close()
	version, err := unix.IoctlRetInt(int(f.Fd()), kvmGetAPIVersion)
	if err != nil {
		return "", fmt.Errorf("%s did not answer KVM_GET_API_VERSION (%v) — KVM is not usable through it", path, err)
	}
	if version != kvmAPIVersion {
		return "", fmt.Errorf("%s reports KVM API version %d, but QEMU needs %d", path, version, kvmAPIVersion)
	}
	return fmt.Sprintf("%s is usable (KVM API %d)", path, version), nil
}

var hostChecks = []doctorCheck{{"rootless shares", checkRootlessShares}}

func checkRootlessShares() (string, error) {
	if containerOnlyHost() {
		return "not needed: the `container` backend binds shares without virtiofsd", nil
	}
	if virtiofsdPath == "" {
		return "", inconclusive("this sprout was built without a virtiofsd to probe with (build it with Nix); `sprout up` still checks the bundle's own virtiofsd at boot")
	}
	if err := probeVirtiofsd([]string{virtiofsdPath}); err != nil {
		return "", err
	}
	detail := "virtiofsd's namespace sandbox works (probed " + virtiofsdPath + ")"
	if v, ok := readSysctl("kernel.apparmor_restrict_unprivileged_userns"); ok && v == "1" {
		detail += "; AppArmor restricts user namespaces per executable here, so a bundle's own virtiofsd is checked again at boot"
	}
	return detail, nil
}
