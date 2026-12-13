package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// The nspawn backend boots the guest NixOS as a systemd-nspawn container
// instead of a VM, for hosts without KVM (nested-virtualization-less cloud
// sandboxes). The container joins the same embedded network as a QEMU guest
// through `sprout nspawn-net`, so everything past the NIC is shared code.

// Spoken by `sprout nspawn-net` on the backend's control socket.
type nspawnControl struct{}

func (nspawnControl) requestStop(sock string, hard bool) error {
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "stop"
	if hard {
		req = "hard"
	}
	if _, err := fmt.Fprintln(conn, req); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if line = strings.TrimSpace(line); line != "ok" {
		return fmt.Errorf("nspawn control: %s", line)
	}
	return nil
}

// The runner finds the running sprout through this variable, set by the
// daemon, so the bundle need not carry its own build of sprout.
const sproutExeEnv = "SPROUT_EXE"

func newNspawnNetCmd() *cobra.Command {
	var netSock, controlSock, mac, iface, readyFile string
	cmd := &cobra.Command{
		Use:    "nspawn-net",
		Short:  "Bridge an nspawn container's network namespace to the daemon (internal)",
		Hidden: true,
		Args:   usageArgs(cobra.NoArgs),
		RunE: func(_ *cobra.Command, _ []string) error {
			return runNspawnNet(netSock, controlSock, mac, iface, readyFile)
		},
	}
	cmd.Flags().StringVar(&netSock, "net-socket", "", "daemon network socket to dial")
	cmd.Flags().StringVar(&controlSock, "control-socket", "", "control socket to serve")
	cmd.Flags().StringVar(&mac, "mac", "02:00:00:00:00:02", "guest NIC MAC address")
	cmd.Flags().StringVar(&iface, "iface", "eth0", "guest NIC name")
	cmd.Flags().StringVar(&readyFile, "ready-file", "", "file to create once the NIC is up")
	_ = cmd.MarkFlagRequired("net-socket")
	_ = cmd.MarkFlagRequired("control-socket")
	return cmd
}
