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
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	containerMTU     = 1500
	containerRootDir = "container-root"
	// Under the daemon's sigtermWait, so a runner told to stop by SIGTERM can
	// power the guest off, kill what is left and release /var before the
	// daemon escalates to SIGKILL.
	containerPoweroffWait = 8 * time.Second
	containerReleaseWait  = 5 * time.Second
	containerNICWait      = 60 * time.Second
)

// systemd's SIGRTMIN+4 (poweroff), counted from glibc's SIGRTMIN of 34, which
// is the libc NixOS builds systemd against; the kernel's own SIGRTMIN is 32.
const sigGuestPoweroff = syscall.Signal(34 + 4)

func runContainer(o containerRunOpts) error {
	if os.Geteuid() != 0 {
		return errors.New("the container backend needs root: it loop-mounts /var and creates namespaces, so run sprout as root (rootless containers are not implemented yet)")
	}
	spec, err := loadContainerSpec(o.specPath)
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	img := filepath.Join(dir, spec.Var.Image)
	if err := ensureVarImage(img, spec); err != nil {
		return err
	}
	loop, err := attachLoop(img)
	if err != nil {
		return err
	}
	cg, err := newGuestCgroup()
	if err != nil {
		return errors.Join(err, loop.release(containerReleaseWait))
	}
	r := &containerRunner{opts: o, spec: spec, dir: dir, loop: loop, cgroup: cg}
	runErr := r.run()
	cg.remove()
	if err := loop.release(containerReleaseWait); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

func ensureVarImage(img string, spec *containerSpec) error {
	if _, err := os.Stat(img); err == nil || !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(img, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(spec.Var.SizeMiB << 20)
	f.Close()
	if err != nil {
		return err
	}
	if len(spec.Var.Mkfs) == 0 {
		return errors.New("container spec has no mkfs command for a new /var image")
	}
	mkfs := exec.Command(spec.Var.Mkfs[0], append(spec.Var.Mkfs[1:], img)...)
	mkfs.Stdout, mkfs.Stderr = os.Stderr, os.Stderr
	if err := mkfs.Run(); err != nil {
		return fmt.Errorf("format %s: %w", img, err)
	}
	return nil
}

type loopDevice struct {
	f    *os.File
	path string
}

// Kernel ext4 on a loop device keeps its journal, so a guest killed outright
// leaves an image the next mount replays rather than one fsck must repair.
func attachLoop(img string) (*loopDevice, error) {
	backing, err := os.OpenFile(img, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer backing.Close()
	ctl, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("the container backend needs loop devices: %w", err)
	}
	defer ctl.Close()
	// A free device can be taken by another process between the query and
	// the configure, which then fails with EBUSY.
	for range 16 {
		n, err := unix.IoctlRetInt(int(ctl.Fd()), unix.LOOP_CTL_GET_FREE)
		if err != nil {
			return nil, fmt.Errorf("find a free loop device: %w", err)
		}
		path := fmt.Sprintf("/dev/loop%d", n)
		// A container's static /dev may lack nodes for devices the kernel
		// adds on demand.
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := unix.Mknod(path, unix.S_IFBLK|0o660, int(unix.Mkdev(7, uint32(n)))); err != nil {
				return nil, fmt.Errorf("create %s: %w", path, err)
			}
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return nil, err
		}
		var cfg unix.LoopConfig
		cfg.Fd = uint32(backing.Fd())
		cfg.Info.Flags = unix.LO_FLAGS_AUTOCLEAR
		copy(cfg.Info.File_name[:], img)
		err = unix.IoctlLoopConfigure(int(f.Fd()), &cfg)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY) {
			// Kernels before 5.8 have no LOOP_CONFIGURE.
			if err = unix.IoctlSetInt(int(f.Fd()), unix.LOOP_SET_FD, int(backing.Fd())); err == nil {
				if err = unix.IoctlLoopSetStatus64(int(f.Fd()), &cfg.Info); err != nil {
					// Without AUTOCLEAR the device would hold var.img past
					// the close below.
					_ = unix.IoctlSetInt(int(f.Fd()), unix.LOOP_CLR_FD, 0)
				}
			}
		}
		if errors.Is(err, unix.EBUSY) {
			f.Close()
			continue
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("attach %s to %s: %w", img, path, err)
		}
		return &loopDevice{f: f, path: path}, nil
	}
	return nil, fmt.Errorf("attach %s: every free loop device was taken before it could be configured", img)
}

// The guest's mounts go away with its last mount namespace, which the
// kernel tears down after PID 1 has been reaped, so the runner's exit alone
// would not mean the image is at rest. An exclusive open of the device fails
// while any mount still holds it.
func (l *loopDevice) release(wait time.Duration) error {
	free := pollUntil(wait, 50*time.Millisecond, func() bool {
		fd, err := unix.Open(l.path, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
		if err != nil {
			return false
		}
		unix.Close(fd)
		return true
	})
	if !free {
		// Autoclear detaches it once the last mount goes.
		l.f.Close()
		return fmt.Errorf("%s still holds /var after the guest exited", l.path)
	}
	_ = unix.IoctlSetInt(int(l.f.Fd()), unix.LOOP_CLR_FD, 0)
	return l.f.Close()
}

type guestCgroup struct {
	mount *os.File
	path  string
	fd    int
}

// The guest's cgroup namespace is rooted at the cgroup it starts in, and its
// systemd manages everything under that root, so it needs one of its own. Not
// below the runner's: a cgroup that holds processes cannot hand controllers to
// its children, and without pids, Podman in the guest refuses to start.
func newGuestCgroup() (*guestCgroup, error) {
	mount, err := mountCgroup2()
	if err != nil {
		return nil, fmt.Errorf("the container backend needs a cgroup v2 hierarchy: %w", err)
	}
	root := fmt.Sprintf("/proc/self/fd/%d", mount.Fd())
	sweepGuestCgroups(root)
	enableControllers(root)
	path := filepath.Join(root, guestCgroupPrefix+strconv.Itoa(os.Getpid()))
	if err := os.Mkdir(path, 0o755); err != nil {
		mount.Close()
		return nil, fmt.Errorf("create a cgroup for the guest: %w", err)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(path)
		mount.Close()
		return nil, fmt.Errorf("open the guest's cgroup: %w", err)
	}
	return &guestCgroup{mount: mount, path: path, fd: fd}, nil
}

// Best effort, one write each, since the kernel refuses a whole write for one
// controller: a v1 host keeps them out of v2, and when sprout itself runs in a
// container this root is a cgroup with processes in it. The guest boots
// without them.
func enableControllers(cgroup string) {
	for _, c := range []string{"cpu", "io", "memory", "pids"} {
		_ = os.WriteFile(filepath.Join(cgroup, "cgroup.subtree_control"), []byte("+"+c), 0)
	}
}

// Not /sys/fs/cgroup: a cgroup v1 or hybrid host has no v2 hierarchy there,
// and there is only one in the kernel, so every mount of it shows the same
// tree. Detached, so it never appears in the host's mount table.
func mountCgroup2() (*os.File, error) {
	fs, err := unix.Fsopen("cgroup2", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fs)
	if err := unix.FsconfigCreate(fs); err != nil {
		return nil, err
	}
	fd, err := unix.Fsmount(fs, unix.FSMOUNT_CLOEXEC, unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV|unix.MOUNT_ATTR_NOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "cgroup2"), nil
}

const guestCgroupPrefix = "sprout-guest-"

// A runner killed outright leaves its guest's cgroup behind. An empty one
// whose runner is alive belongs to a guest about to start.
func sweepGuestCgroups(parent string) {
	paths, _ := filepath.Glob(filepath.Join(parent, guestCgroupPrefix+"*"))
	for _, path := range paths {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(path), guestCgroupPrefix))
		if err != nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			continue
		}
		events, err := os.ReadFile(filepath.Join(path, "cgroup.events"))
		if err != nil || !strings.Contains(string(events), "populated 0") {
			continue
		}
		removeCgroupTree(path)
	}
}

// Bottom-up: the guest's systemd leaves its slices and scopes behind, and a
// cgroup directory goes only once it is empty.
func removeCgroupTree(path string) {
	var dirs []string
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = unix.Rmdir(dirs[i])
	}
}

// The kernel can take a moment to drop the last process from a dying cgroup.
func (c *guestCgroup) remove() {
	unix.Close(c.fd)
	defer c.mount.Close()
	pollUntil(2*time.Second, 50*time.Millisecond, func() bool {
		removeCgroupTree(c.path)
		_, err := os.Stat(c.path)
		return os.IsNotExist(err)
	})
}

type containerRunner struct {
	opts   containerRunOpts
	spec   *containerSpec
	dir    string
	loop   *loopDevice
	cgroup *guestCgroup
}

type guestProc struct {
	pid  int
	done chan struct{}
	err  error
}

// PDEATHSIG fires when the thread that forked the child exits, so Start and
// Wait share one locked thread that outlives the guest (as in startManaged).
func startGuest(cmd *exec.Cmd) (*guestProc, error) {
	g := &guestProc{done: make(chan struct{})}
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		g.pid = cmd.Process.Pid
		started <- nil
		g.err = cmd.Wait()
		close(g.done)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	return g, nil
}

func (r *containerRunner) initArgs() []string {
	args := []string{
		"container-init",
		"--toplevel=" + r.spec.Toplevel,
		"--hostname=" + r.spec.Hostname,
		"--mac=" + r.spec.MAC,
		"--var-device=" + r.loop.path,
		"--root=" + filepath.Join(r.dir, containerRootDir),
	}
	for _, b := range r.opts.binds {
		flag := "--bind="
		if b.readOnly {
			flag = "--bind-ro="
		}
		args = append(args, flag+b.target+":"+b.source)
	}
	return args
}

func (r *containerRunner) run() error {
	master, slave, err := openConsolePTY()
	if err != nil {
		return err
	}
	defer master.Close()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	parentEnd := os.NewFile(uintptr(fds[0]), "nic-parent")
	childEnd := os.NewFile(uintptr(fds[1]), "nic-child")
	defer parentEnd.Close()

	// /proc/self/exe rather than SPROUT_EXE: the init stage must be this
	// very build, which parses the arguments built here.
	cmd := exec.Command("/proc/self/exe", r.initArgs()...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.ExtraFiles = []*os.File{childEnd}
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET |
			unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWCGROUP,
		// If the runner dies outright the guest's PID namespace goes with it.
		Pdeathsig: syscall.SIGKILL,
		Setsid:    true,

		UseCgroupFD: true,
		CgroupFD:    r.cgroup.fd,
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigs)

	// A daemon that dies takes the read end of stdout with it, and Go exits on
	// a SIGPIPE there before the guest can be powered off. Not Ignore, which
	// the guest's init would inherit.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	guest, err := startGuest(cmd)
	slave.Close()
	childEnd.Close()
	if err != nil {
		return fmt.Errorf("start the guest: %w", err)
	}
	consoleDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(os.Stdout, master)
		// With stdout gone, a full pty would block the guest's shutdown.
		_, _ = io.Copy(io.Discard, master)
		close(consoleDone)
	}()

	s := &guestSupervisor{guest: guest}
	type handoff struct {
		tap *os.File
		err error
	}
	nic := make(chan handoff, 1)
	go func() {
		tap, err := receiveFD(parentEnd, containerNICWait)
		nic <- handoff{tap, err}
	}()
	var tap *os.File
	select {
	case h := <-nic:
		if h.err != nil {
			s.kill()
			<-guest.done
			return fmt.Errorf("the guest's namespace setup failed before its NIC came up (see the console output above): %w", h.err)
		}
		tap = h.tap
	case <-sigs:
		s.kill()
		<-guest.done
		return errors.New("stopped before the guest's NIC came up")
	}
	defer tap.Close()
	conn, err := net.Dial("unix", r.opts.netSock)
	if err != nil {
		s.kill()
		<-guest.done
		return fmt.Errorf("dial network socket: %w", err)
	}
	defer conn.Close()

	_ = os.Remove(r.opts.controlSock)
	ln, err := net.Listen("unix", r.opts.controlSock)
	if err != nil {
		s.kill()
		<-guest.done
		return fmt.Errorf("control socket: %w", err)
	}
	defer ln.Close()
	reqs := make(chan bool)
	go serveContainerControl(ln, reqs, guest.done)

	bridgeErr := make(chan error, 2)
	go func() { bridgeErr <- tapToStream(tap, conn) }()
	go func() { bridgeErr <- streamToTap(conn, tap) }()

	var failure error
	var killAt <-chan time.Time
	poweroff := func() {
		s.poweroff()
		if killAt == nil {
			killAt = time.After(containerPoweroffWait)
		}
	}
	for {
		select {
		case <-guest.done:
			// The console drains once every holder of the pty's slave has
			// gone, which the PID namespace's teardown guarantees.
			select {
			case <-consoleDone:
			case <-time.After(time.Second):
			}
			if failure != nil {
				return failure
			}
			if !s.requested && guest.err != nil {
				return fmt.Errorf("guest init exited: %w", guest.err)
			}
			return nil
		case err := <-bridgeErr:
			// Without its NIC the guest is unreachable: no SSH, no forwards,
			// no readiness. Stop it rather than leave a running instance
			// nothing can use.
			if failure == nil {
				failure = fmt.Errorf("guest network bridge: %w", err)
				fmt.Fprintf(os.Stderr, "sprout container-run: %v; stopping the guest\n", failure)
				poweroff()
			}
		case hard := <-reqs:
			if hard {
				s.kill()
			} else {
				s.poweroff()
			}
		case <-sigs:
			poweroff()
		case <-killAt:
			s.kill()
		}
	}
}

type guestSupervisor struct {
	guest     *guestProc
	requested bool
}

func (s *guestSupervisor) poweroff() {
	s.requested = true
	_ = syscall.Kill(s.guest.pid, sigGuestPoweroff)
}

// PID 1's death takes its whole namespace down.
func (s *guestSupervisor) kill() {
	s.requested = true
	_ = syscall.Kill(s.guest.pid, syscall.SIGKILL)
}

func serveContainerControl(ln net.Listener, reqs chan<- bool, done <-chan struct{}) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil {
				return
			}
			var hard bool
			switch req := strings.TrimSpace(line); req {
			case "stop":
			case "hard":
				hard = true
			default:
				fmt.Fprintf(c, "error unknown request %q\n", req)
				return
			}
			select {
			case reqs <- hard:
			case <-done:
			}
			fmt.Fprintln(c, "ok")
		}()
	}
}

func receiveFD(sock *os.File, timeout time.Duration) (*os.File, error) {
	fc, err := net.FileConn(sock)
	if err != nil {
		return nil, err
	}
	defer fc.Close()
	uc, ok := fc.(*net.UnixConn)
	if !ok {
		return nil, errors.New("not a unix socket")
	}
	_ = uc.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, _, _, err := uc.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, err
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return nil, errors.New("the guest closed its setup channel without sending its NIC")
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		return nil, errors.New("malformed NIC handoff")
	}
	return os.NewFile(uintptr(fds[0]), "tap"), nil
}

func sendFD(sock *os.File, f *os.File) error {
	return unix.Sendmsg(int(sock.Fd()), []byte{0}, unix.UnixRights(int(f.Fd())), nil, 0)
}

// The guest's /dev/console. Output post-processing stays off so the
// console log gets the guest's bytes, not CR-LF translations.
func openConsolePTY() (master, slave *os.File, err error) {
	m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open a console pty: %w", err)
	}
	master = os.NewFile(uintptr(m), "console-master")
	if err := unix.IoctlSetPointerInt(m, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, err
	}
	n, err := unix.IoctlGetUint32(m, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	s, err := unix.Open(fmt.Sprintf("/dev/pts/%d", n), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	if t, err := unix.IoctlGetTermios(s, unix.TCGETS); err == nil {
		t.Oflag &^= unix.OPOST
		_ = unix.IoctlSetTermios(s, unix.TCSETS, t)
	}
	return master, os.NewFile(uintptr(s), "console-slave"), nil
}

// QEMU's stream netdev framing: a 4-byte big-endian length per frame.
func tapToStream(tap io.Reader, conn io.Writer) error {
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

func streamToTap(conn io.Reader, tap io.Writer) error {
	r := bufio.NewReaderSize(conn, 1<<16)
	var hdr [4]byte
	buf := make([]byte, 65536)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("the daemon closed the network socket")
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

// Runs as the guest's PID 1, in the namespaces the runner cloned, before the
// guest's own init replaces it.
func containerInit(o containerInitOpts) error {
	sock := os.NewFile(3, "nic-child")
	if err := setupGuestRoot(o); err != nil {
		return fmt.Errorf("guest root: %w", err)
	}
	tap, err := createGuestNIC(o.mac)
	if err != nil {
		return err
	}
	if err := sendFD(sock, tap); err != nil {
		return fmt.Errorf("hand the NIC to the runner: %w", err)
	}
	tap.Close()
	sock.Close()
	if o.hostname != "" {
		if err := unix.Sethostname([]byte(o.hostname)); err != nil {
			return err
		}
	}
	if err := pivotInto(o.root); err != nil {
		return err
	}
	initPath := o.toplevel + "/init"
	return syscall.Exec(initPath, []string{initPath}, []string{"container=sprout", "TERM=linux"})
}

func setupGuestRoot(o containerInitOpts) error {
	// Nothing mounted below may propagate back to the host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	r := o.root
	if err := os.MkdirAll(r, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("rootfs", r, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=755"); err != nil {
		return fmt.Errorf("root tmpfs: %w", err)
	}
	for _, d := range []string{"nix/store", "proc", "sys", "dev", "run", "var", "etc", "tmp"} {
		if err := os.MkdirAll(filepath.Join(r, d), 0o755); err != nil {
			return err
		}
	}
	// Mounted here rather than left to systemd, which would mount it over the
	// binds that land below it (the data share at /run/sprout).
	if err := unix.Mount("run", filepath.Join(r, "run"), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=755"); err != nil {
		return fmt.Errorf("mount /run: %w", err)
	}
	if err := bindMount("/nix/store", filepath.Join(r, "nix/store"), true); err != nil {
		return err
	}
	if err := unix.Mount(o.loopDev, filepath.Join(r, "var"), "ext4", unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return fmt.Errorf("mount /var from %s: %w", o.loopDev, err)
	}
	// The host's daemon, when it runs one: the guest builds through it, as
	// root on the host, which in this root-only backend the guest is anyway.
	if st, err := os.Stat("/nix/var/nix/daemon-socket"); err == nil && st.IsDir() {
		if err := bindMount("/nix/var/nix/daemon-socket", filepath.Join(r, "nix/var/nix/daemon-socket"), false); err != nil {
			return err
		}
	}
	for _, b := range o.binds {
		if err := bindMount(b.source, filepath.Join(r, b.target), b.readOnly); err != nil {
			return err
		}
	}
	if err := unix.Mount("proc", filepath.Join(r, "proc"), "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	if err := unix.Mount("sysfs", filepath.Join(r, "sys"), "sysfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount /sys: %w", err)
	}
	// In the cgroup namespace the runner cloned, whose root is the guest's
	// own cgroup.
	if err := unix.Mount("cgroup2", filepath.Join(r, "sys/fs/cgroup"), "cgroup2", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount the guest's cgroup2 hierarchy: %w", err)
	}
	return setupGuestDev(filepath.Join(r, "dev"))
}

func setupGuestDev(dev string) error {
	if err := unix.Mount("dev", dev, "tmpfs", unix.MS_NOSUID, "mode=755"); err != nil {
		return fmt.Errorf("mount /dev: %w", err)
	}
	for _, n := range []string{"null", "zero", "full", "random", "urandom", "tty", "net/tun", "fuse"} {
		if _, err := os.Stat("/dev/" + n); err != nil {
			continue
		}
		if err := bindMount("/dev/"+n, filepath.Join(dev, n), false); err != nil {
			return err
		}
	}
	pts := filepath.Join(dev, "pts")
	if err := os.Mkdir(pts, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("devpts", pts, "devpts", unix.MS_NOSUID|unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=620"); err != nil {
		return fmt.Errorf("mount /dev/pts: %w", err)
	}
	shm := filepath.Join(dev, "shm")
	if err := os.Mkdir(shm, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("shm", shm, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("mount /dev/shm: %w", err)
	}
	links := map[string]string{
		"ptmx":   "pts/ptmx",
		"fd":     "/proc/self/fd",
		"stdin":  "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return err
		}
	}
	// Standard input is the runner's console pty; the magic link itself
	// cannot be a bind source.
	pty, err := os.Readlink("/proc/self/fd/0")
	if err != nil {
		return err
	}
	return bindMount(pty, filepath.Join(dev, "console"), false)
}

// Creates the mount point as a directory or an empty file to match the
// source, then binds; a read-only bind needs a second, remounting call.
func bindMount(src, dst string, readOnly bool) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if st.IsDir() {
		err = os.MkdirAll(dst, 0o755)
	} else {
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err == nil {
			var f *os.File
			if f, err = os.OpenFile(dst, os.O_CREATE|os.O_RDONLY, 0o644); err == nil {
				f.Close()
			}
		}
	}
	if err != nil {
		return err
	}
	if err := unix.Mount(src, dst, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind %s to %s: %w", src, dst, err)
	}
	if readOnly {
		if err := makeTreeReadOnly(dst); err != nil {
			return fmt.Errorf("make %s read-only: %w", dst, err)
		}
	}
	return nil
}

// A bind remount changes only the top mount, even with MS_REC, so a
// writable mount nested in a read-only share would stay writable.
func makeTreeReadOnly(dst string) error {
	err := unix.MountSetattr(unix.AT_FDCWD, dst, unix.AT_RECURSIVE, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY})
	if !errors.Is(err, unix.ENOSYS) {
		return err
	}
	// Kernels before 5.12: one remount per mount in the tree.
	mounts, err := mountPointsUnder(dst)
	if err != nil {
		return err
	}
	for _, mp := range mounts {
		if err := unix.Mount("", mp, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
			return err
		}
	}
	return nil
}

func mountPointsUnder(dir string) ([]string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	var mounts []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mp := unescapeMountinfo(fields[4])
		if mp == dir || strings.HasPrefix(mp, dir+"/") {
			mounts = append(mounts, mp)
		}
	}
	return mounts, nil
}

// mountinfo writes space, tab, newline and backslash as three-digit octal
// escapes.
func unescapeMountinfo(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func pivotInto(root string) error {
	if err := os.Chdir(root); err != nil {
		return err
	}
	if err := os.Mkdir(".old-root", 0o700); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", ".old-root"); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	if err := unix.Unmount("/.old-root", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detach the host root: %w", err)
	}
	return os.Remove("/.old-root")
}

// The guest's NIC: a TAP device in its network namespace whose fd the runner
// bridges to the daemon's network socket, so the guest sees the same
// Ethernet segment a QEMU guest does.
func createGuestNIC(mac string) (*os.File, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return nil, fmt.Errorf("invalid MAC %q: %w", mac, err)
	}
	if err := configureLink("lo", nil, 0); err != nil {
		return nil, err
	}
	tap, err := openTap("eth0")
	if err != nil {
		return nil, err
	}
	if err := configureLink("eth0", hw, containerMTU); err != nil {
		tap.Close()
		return nil, err
	}
	return tap, nil
}

type ifreqFlags struct {
	name  [unix.IFNAMSIZ]byte
	flags uint16
	_     [22]byte
}

func openTap(name string) (*os.File, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("the container backend needs /dev/net/tun: %w", err)
	}
	var req ifreqFlags
	copy(req.name[:], name)
	req.flags = unix.IFF_TAP | unix.IFF_NO_PI
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TUNSETIFF, uintptr(unsafe.Pointer(&req))); errno != 0 {
		unix.Close(fd)
		return nil, fmt.Errorf("create tap %s: %w", name, errno)
	}
	return os.NewFile(uintptr(fd), "tap"), nil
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

// Loop devices hold their backing file in the kernel, where no fd under
// /proc shows it.
func loopImageHolders(target string) []string {
	files, _ := filepath.Glob("/sys/block/loop*/loop/backing_file")
	var holders []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		backing := strings.TrimSuffix(strings.TrimSpace(string(data)), " (deleted)")
		if backing == target {
			holders = append(holders, "loop device /dev/"+filepath.Base(filepath.Dir(filepath.Dir(f))))
		}
	}
	return holders
}
