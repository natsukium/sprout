//go:build linux

package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The nspawn runner execs this inside the container's fresh network
// namespace (unshare --net), before systemd-nspawn joins that namespace. It
// gives the container the same view a QEMU guest has: one Ethernet NIC whose
// frames travel to the daemon's network socket with QEMU's 4-byte length
// framing, so DHCP, DNS, SSH dialing and forwards run unchanged.
//
// Its parent is the runner, which execs systemd-nspawn in place, so the
// parent's pid is nspawn's for the helper's whole life: the control socket
// turns a stop request into a signal to it.
func runNspawnNet(netSock, controlSock, mac, iface, readyFile string) error {
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGTERM), 0, 0, 0); err != nil {
		return fmt.Errorf("set parent-death signal: %w", err)
	}
	runner := os.Getppid()

	hw, err := net.ParseMAC(mac)
	if err != nil {
		return fmt.Errorf("invalid MAC %q: %w", mac, err)
	}
	tap, err := openTap(iface)
	if err != nil {
		return err
	}
	defer tap.Close()
	if err := configureLink("lo", nil, 0); err != nil {
		return err
	}
	if err := configureLink(iface, hw, 1500); err != nil {
		return err
	}

	conn, err := net.Dial("unix", netSock)
	if err != nil {
		return fmt.Errorf("dial network socket: %w", err)
	}
	defer conn.Close()

	_ = os.Remove(controlSock)
	ctl, err := net.Listen("unix", controlSock)
	if err != nil {
		return fmt.Errorf("control socket listen: %w", err)
	}
	defer ctl.Close()
	go serveNspawnControl(ctl, runner)

	if readyFile != "" {
		if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
			return err
		}
	}

	errc := make(chan error, 2)
	go func() { errc <- tapToStream(tap, conn) }()
	go func() { errc <- streamToTap(conn, tap) }()
	return <-errc
}

func tapToStream(tap *os.File, conn net.Conn) error {
	buf := make([]byte, 4+65536)
	for {
		n, err := tap.Read(buf[4:])
		if err != nil {
			return fmt.Errorf("tap read: %w", err)
		}
		binary.BigEndian.PutUint32(buf[:4], uint32(n))
		if _, err := conn.Write(buf[:4+n]); err != nil {
			return fmt.Errorf("network socket write: %w", err)
		}
	}
}

func streamToTap(conn net.Conn, tap *os.File) error {
	r := bufio.NewReaderSize(conn, 1<<16)
	var hdr [4]byte
	buf := make([]byte, 65536)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("daemon closed the network socket")
			}
			return fmt.Errorf("network socket read: %w", err)
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if int(n) > len(buf) {
			return fmt.Errorf("frame of %d bytes exceeds %d", n, len(buf))
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return fmt.Errorf("network socket read: %w", err)
		}
		if _, err := tap.Write(buf[:n]); err != nil {
			return fmt.Errorf("tap write: %w", err)
		}
	}
}

type ifreqFlags struct {
	name  [unix.IFNAMSIZ]byte
	flags uint16
	_     [22]byte
}

func openTap(name string) (*os.File, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	var req ifreqFlags
	copy(req.name[:], name)
	req.flags = unix.IFF_TAP | unix.IFF_NO_PI
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TUNSETIFF, uintptr(unsafe.Pointer(&req))); errno != 0 {
		unix.Close(fd)
		return nil, fmt.Errorf("create tap %s: %w", name, errno)
	}
	return os.NewFile(uintptr(fd), "/dev/net/tun"), nil
}

// Sets the MAC (when given) and MTU (when non-zero), then brings the link up.
func configureLink(name string, hw net.HardwareAddr, mtu int) error {
	sock, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sock)
	if hw != nil {
		req, err := unix.NewIfreq(name)
		if err != nil {
			return err
		}
		var sa unix.RawSockaddr
		sa.Family = unix.ARPHRD_ETHER
		for i, b := range hw {
			sa.Data[i] = int8(b)
		}
		// Ifreq has no setter for a sockaddr: write it over the union.
		raw := (*[unsafe.Sizeof(unix.RawSockaddr{})]byte)(unsafe.Pointer(&sa))
		ifr := (*[unix.IFNAMSIZ + unsafe.Sizeof(unix.RawSockaddr{})]byte)(unsafe.Pointer(req))
		copy(ifr[unix.IFNAMSIZ:], raw[:])
		if err := unix.IoctlIfreq(sock, unix.SIOCSIFHWADDR, req); err != nil {
			return fmt.Errorf("set %s MAC: %w", name, err)
		}
	}
	if mtu > 0 {
		req, err := unix.NewIfreq(name)
		if err != nil {
			return err
		}
		req.SetUint32(uint32(mtu))
		if err := unix.IoctlIfreq(sock, unix.SIOCSIFMTU, req); err != nil {
			return fmt.Errorf("set %s MTU: %w", name, err)
		}
	}
	req, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(sock, unix.SIOCGIFFLAGS, req); err != nil {
		return fmt.Errorf("read %s flags: %w", name, err)
	}
	req.SetUint16(req.Uint16() | unix.IFF_UP)
	if err := unix.IoctlIfreq(sock, unix.SIOCSIFFLAGS, req); err != nil {
		return fmt.Errorf("bring %s up: %w", name, err)
	}
	return nil
}

// One request per connection: "stop" asks the container's systemd to power
// off (nspawn forwards SIGTERM as its --kill-signal), "hard" kills the
// container's PID 1, which takes its whole PID namespace with it.
func serveNspawnControl(ln net.Listener, runner int) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil {
				return
			}
			switch strings.TrimSpace(line) {
			case "stop":
				err = syscall.Kill(runner, syscall.SIGTERM)
			case "hard":
				err = killContainerLeader(runner)
			default:
				err = fmt.Errorf("unknown request %q", strings.TrimSpace(line))
			}
			if err != nil {
				fmt.Fprintf(c, "error %v\n", err)
				return
			}
			fmt.Fprintln(c, "ok")
		}()
	}
}

func killContainerLeader(nspawn int) error {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", nspawn, nspawn))
	if err != nil {
		return err
	}
	killed := false
	for _, f := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(f)
		// The helper itself is nspawn's child too.
		if err != nil || pid == os.Getpid() {
			continue
		}
		if syscall.Kill(pid, syscall.SIGKILL) == nil {
			killed = true
		}
	}
	if !killed {
		return syscall.Kill(nspawn, syscall.SIGKILL)
	}
	return nil
}
