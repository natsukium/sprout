package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// The container kind boots the guest NixOS with systemd as PID 1 in Linux
// namespaces instead of a VM, for hosts without KVM. `sprout container-run` is
// its runner: one process that owns the guest, its NIC bridge, its control
// socket and its /var image, so its exit means all of them are gone.

// The runner finds the daemon's own binary here, so a bundle never pins a
// sprout build whose runner protocol could differ from the daemon's.
const sproutExeEnv = "SPROUT_EXE"

// Spoken on the runner's control socket, one request per connection.
type containerControl struct{}

func (containerControl) requestStop(sock string, hard bool) error {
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
		return fmt.Errorf("container control: %s", line)
	}
	return nil
}

func (containerControl) sharesHostPageCache() {}

const containerSpecVersion = 1

// What Nix fixes at build time; everything per instance arrives as runner
// arguments, which the daemon's placeholder substitution reaches.
type containerSpec struct {
	Version  int    `json:"version"`
	Toplevel string `json:"toplevel"`
	Hostname string `json:"hostname"`
	MAC      string `json:"mac"`
	Var      struct {
		Image   string   `json:"image"`
		SizeMiB int64    `json:"sizeMiB"`
		Mkfs    []string `json:"mkfs"`
	} `json:"var"`
}

func loadContainerSpec(path string) (*containerSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var spec containerSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("container spec %s: %w", path, err)
	}
	if spec.Version != containerSpecVersion {
		return nil, fmt.Errorf("container spec %s has version %d; this sprout reads version %d, so rebuild the bundle with a matching sprout", path, spec.Version, containerSpecVersion)
	}
	if spec.Toplevel == "" || spec.MAC == "" || spec.Var.Image == "" {
		return nil, fmt.Errorf("container spec %s lacks toplevel, mac or var.image", path)
	}
	return &spec, nil
}

// A bind mount from a host path to a guest path.
type containerBind struct {
	source, target string
	readOnly       bool
}

type bindFlag struct {
	binds    *[]containerBind
	readOnly bool
}

func (f bindFlag) String() string { return "" }
func (f bindFlag) Type() string   { return "DST:SRC" }

// The guest path comes first: the bundle fixes it and rejects a colon in it
// at evaluation, while the host path is substituted at boot and may hold
// any character.
func (f bindFlag) Set(v string) error {
	dst, src, ok := strings.Cut(v, ":")
	if !ok || !strings.HasPrefix(src, "/") || !strings.HasPrefix(dst, "/") {
		return fmt.Errorf("want an absolute DST:SRC pair, got %q", v)
	}
	*f.binds = append(*f.binds, containerBind{source: src, target: dst, readOnly: f.readOnly})
	return nil
}

type containerRunOpts struct {
	specPath, netSock, controlSock string
	binds                          []containerBind
}

func newContainerRunCmd() *cobra.Command {
	var o containerRunOpts
	cmd := &cobra.Command{
		Use:    "container-run",
		Short:  "Run a container-kind guest (internal; the bundle's runner)",
		Hidden: true,
		Args:   usageArgs(cobra.NoArgs),
		RunE: func(_ *cobra.Command, _ []string) error {
			return runContainer(o)
		},
	}
	cmd.Flags().StringVar(&o.specPath, "spec", "", "container spec written by the bundle")
	cmd.Flags().StringVar(&o.netSock, "net-socket", "", "daemon network socket to dial")
	cmd.Flags().StringVar(&o.controlSock, "control-socket", "", "control socket to serve")
	cmd.Flags().Var(bindFlag{binds: &o.binds}, "bind", "bind a host path into the guest")
	cmd.Flags().Var(bindFlag{binds: &o.binds, readOnly: true}, "bind-ro", "bind a host path into the guest read-only")
	for _, f := range []string{"spec", "net-socket", "control-socket"} {
		_ = cmd.MarkFlagRequired(f)
	}
	return cmd
}

type containerInitOpts struct {
	toplevel, hostname, mac, loopDev, root string
	binds                                  []containerBind
}

func newContainerInitCmd() *cobra.Command {
	var o containerInitOpts
	cmd := &cobra.Command{
		Use:    "container-init",
		Short:  "Set up a container-kind guest's namespaces and exec its init (internal)",
		Hidden: true,
		Args:   usageArgs(cobra.NoArgs),
		RunE: func(_ *cobra.Command, _ []string) error {
			return containerInit(o)
		},
	}
	cmd.Flags().StringVar(&o.toplevel, "toplevel", "", "guest system toplevel")
	cmd.Flags().StringVar(&o.hostname, "hostname", "", "guest hostname")
	cmd.Flags().StringVar(&o.mac, "mac", "", "guest NIC MAC address")
	cmd.Flags().StringVar(&o.loopDev, "var-device", "", "block device holding /var")
	cmd.Flags().StringVar(&o.root, "root", "", "directory to build the guest root on")
	cmd.Flags().Var(bindFlag{binds: &o.binds}, "bind", "bind a host path into the guest")
	cmd.Flags().Var(bindFlag{binds: &o.binds, readOnly: true}, "bind-ro", "bind a host path into the guest read-only")
	return cmd
}
