# The container backend's runner owns the guest and its /var for its whole
# life, so whatever ends it — a stop, a hard stop, the runner or the daemon
# killed outright — leaves no guest process and no mounted var.img, and a
# snapshot taken right after a stop copies an image at rest.
{ ... }:
{
  vm = {
    backend = "container";
  };

  testScript = ''
    if [ "$(id -u)" != 0 ]; then
      echo "=== skipped: the container backend needs root"
      exit 0
    fi

    # The kernel holds a loop device's backing file where lsof cannot see it.
    loop_free() {
      ! grep -qsx "$1/var.img" /sys/block/loop*/loop/backing_file
    }
    # released DIR PID...: no process the instance ran is left and the
    # kernel has let go of var.img.
    released() {
      local dir=$1
      shift
      eventually 30 none_alive "$@" || fail "guest processes outlived the instance"
      if ! eventually 30 loop_free "$dir"; then
        losetup -a
        dmesg | tail -20
        fail "var.img still attached to a loop device"
      fi
    }
    not_running() {
      ! sprout status --instance "$1" --json | grep -q '"state": *"running"'
    }
    # has_cgroup RUNNER: the guest of the runner with that pid has a cgroup.
    has_cgroup() {
      [ -n "$(find /sys/fs/cgroup -type d -name "sprout-guest-$1")" ]
    }
    runner_of() {
      local p
      for p in $(vm_processes "$1"); do
        if ps -o args= -p "$p" | grep -q 'container-run --spec'; then
          echo "$p"
          return
        fi
      done
      fail "no container-run process under $1's daemon"
    }

    up c
    dir=$(instance_dir c)
    guest c 'test "$(systemd-detect-virt --container)" = container-other'
    guest c 'ip -4 -br addr show eth0 | grep -q 192.168.127.2'
    runner=$(runner_of c)
    has_cgroup "$runner" || fail "the guest does not run in a cgroup of its own"
    # A cgroup v1 host keeps its controllers out of the v2 hierarchy.
    if grep -qsw pids /sys/fs/cgroup/cgroup.controllers; then
      guest c 'grep -qw pids /sys/fs/cgroup/cgroup.controllers' || fail "the guest got no pids controller"
    fi

    # A write still in the guest's page cache when stop returns would make
    # the copy below need journal replay.
    guest c 'dd if=/dev/urandom of=/var/lib/blob bs=1M count=64 status=none; echo persist > /var/lib/marker'
    procs=$(vm_processes c)
    sprout stop --instance c
    ! has_cgroup "$runner" || fail "the guest's cgroup outlived it"
    sprout snapshot create --instance c right-after-stop </dev/null
    # shellcheck disable=SC2086
    released "$dir" $procs
    # shellcheck disable=SC2086
    assert_quiescent "$dir" $procs
    e2fsck -fn "$dir/snapshots/right-after-stop/var.img" || fail "a snapshot taken right after stop is not at rest"

    up c
    [ "$(guest c 'cat /var/lib/marker')" = persist ] || fail "/var lost a write across stop"
    procs=$(vm_processes c)
    sprout stop --hard --instance c
    # shellcheck disable=SC2086
    released "$dir" $procs
    # shellcheck disable=SC2086
    assert_quiescent "$dir" $procs

    # The runner killed outright: the guest's PID namespace dies with it.
    up c
    procs=$(vm_processes c)
    killed=$(runner_of c)
    kill -9 "$killed"
    eventually 30 not_running c || fail "the daemon did not notice its runner die"
    # shellcheck disable=SC2086
    released "$dir" $procs

    # The daemon killed outright: its runner gets PDEATHSIG and powers the
    # guest off on its own. The daemon's sockets stay for the next boot to
    # clear, as under QEMU.
    up c
    ! has_cgroup "$killed" || fail "a boot did not sweep the cgroup a killed runner left"
    procs=$(vm_processes c)
    runner=$(runner_of c)
    kill -9 "$(inspect c .pid)"
    # shellcheck disable=SC2086
    released "$dir" $procs
    ! has_cgroup "$runner" || fail "the runner died with its daemon instead of shutting the guest down"
    sprout snapshot create --instance c after-daemon-kill </dev/null
    e2fsck -fn "$dir/snapshots/after-daemon-kill/var.img" || fail "the guest did not shut down cleanly when its daemon died"
    up c
    [ "$(guest c 'cat /var/lib/marker')" = persist ] || fail "/var lost a write across a daemon kill"
  '';
}
