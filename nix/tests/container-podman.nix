# Podman runs containers inside a container-backend guest, which takes cgroup
# controllers delegated from the host.
{ pkgs, ... }:
{
  vm = {
    backend = "container";
    modules = [
      ../modules/nixos/podman.nix
      { environment.etc."busybox".source = pkgs.pkgsStatic.busybox; }
    ];
  };

  testScript = ''
    if [ "$(id -u)" != 0 ]; then
      echo "=== skipped: the container backend needs root"
      exit 0
    fi

    up podman
    guest podman 'tar -C /etc/busybox/ -c bin | podman import -q - busybox'

    # A cgroup v1 host has no controllers to delegate.
    flags="--cgroups=disabled"
    if grep -qsw pids /sys/fs/cgroup/cgroup.controllers; then
      flags="--memory=64m"
    fi
    [ "$(guest podman "podman run --rm $flags busybox /bin/busybox echo ran")" = ran ] || fail "podman run did not run"
    if [ "$flags" = --memory=64m ]; then
      limit=$(guest podman "podman run --rm $flags busybox /bin/busybox cat /sys/fs/cgroup/memory.max")
      [ "$limit" = 67108864 ] || fail "a memory limit was not applied: $limit"
    fi
  '';
}
