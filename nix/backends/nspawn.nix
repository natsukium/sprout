# A container instead of a VM, for Linux hosts without /dev/kvm (cloud
# sandboxes that expose no nested virtualization). The guest is the same NixOS
# definition booted by systemd-nspawn, with systemd as its PID 1.
#
# What stays the same as under QEMU: the guest gets one NIC on the daemon's
# embedded network (bridged by `sprout nspawn-net` with QEMU's stream framing),
# so its address, DNS, SSH, forwards and the router are unchanged; /var is the
# instance's own ext4 var.img, so snapshots and forks work as before; shares
# keep their guest paths.
#
# What differs: there is no separate kernel (no kernel modules, no vcpu/mem
# limits), shares are bind mounts rather than virtiofs, and the guest uses the
# host's /nix/store and, when one runs, its nix-daemon.
{
  guest,
  hostPkgs,
  placeholderFor,
  shares,
  ...
}:
let
  inherit (hostPkgs) lib;
  socketPlaceholder = placeholderFor "sock";
  network = "net.sock";
  control = "nspawn-ctl.sock";

  # The host store is bound at /nix/store directly; every other share keeps
  # its mount point.
  bindShares = lib.filter (s: s.tag != "ro-store") shares;
  bindArg = s: "--bind${lib.optionalString s.readOnly "-ro"}=${s.source}:${s.mountPoint}";

  # Runs as the runner's process after `unshare --mount`, so every mount it
  # makes disappears with the instance. Its pid becomes systemd-nspawn's,
  # which is what the daemon signals and nspawn-net's control socket targets.
  stage2 =
    toplevel:
    hostPkgs.writeShellScript "sprout-nspawn-stage2" ''
      set -euo pipefail
      export PATH=${
        lib.makeBinPath [
          hostPkgs.coreutils
          hostPkgs.util-linux
        ]
      }:$PATH
      net=$1 ctl=$2
      shift 2
      dir=$PWD

      # systemd >= 258 refuses a cgroup v1 (or hybrid) host; a private
      # cgroup2 view is enough for the container's systemd.
      if [ "$(stat -f -c %T /sys/fs/cgroup)" != cgroup2fs ]; then
        mount -t cgroup2 none /sys/fs/cgroup
      fi

      root=$dir/nspawn-root
      mkdir -p "$root/etc" "$root/usr" "$root/var" "$root/nix/store" "$dir/nspawn-var"
      # nspawn wants an OS tree; after the first boot the guest's own
      # os-release is a symlink into its store, dangling from the host's view.
      [ -e "$root/etc/os-release" ] || [ -L "$root/etc/os-release" ] || : >"$root/etc/os-release"
      mount -o loop "$dir/var.img" "$dir/nspawn-var"

      ns=$dir/netns
      : >"$ns"
      rm -f "$dir/nspawn-net.ready"
      unshare --net="$ns" "''${SPROUT_EXE:?the nspawn backend needs sprout to export SPROUT_EXE}" nspawn-net \
        --net-socket="$net" --control-socket="$ctl" --mac=${guest.mac} \
        --ready-file="$dir/nspawn-net.ready" &
      helper=$!
      for _ in $(seq 100); do
        [ -e "$dir/nspawn-net.ready" ] && break
        kill -0 "$helper" 2>/dev/null || { echo "sprout nspawn-net exited before the NIC came up" >&2; exit 1; }
        sleep 0.1
      done
      [ -e "$dir/nspawn-net.ready" ] || { echo "sprout nspawn-net did not bring the NIC up" >&2; exit 1; }

      extra=()
      if [ -S /nix/var/nix/daemon-socket/socket ]; then
        extra+=(--bind=/nix/var/nix/daemon-socket)
      fi

      # nspawn mounts /proc/sys read-only unless it made the network namespace
      # itself; the guest owns this one, and docker, k3s and dhcpcd write
      # their per-interface settings under /proc/sys/net.
      export SYSTEMD_NSPAWN_API_VFS_WRITABLE=network
      exec ${hostPkgs.systemd}/bin/systemd-nspawn \
        --quiet --register=no --keep-unit --capability=all \
        --console=read-only --kill-signal=SIGRTMIN+3 --resolv-conf=off \
        --machine=sprout --directory="$root" --network-namespace-path="$ns" \
        --setenv=SPROUT_NET_SOCKET="$net" \
        --bind-ro=/nix/store --bind="$dir/nspawn-var:/var" \
        "''${extra[@]}" "$@" \
        ${toplevel}/init
    '';
in
{
  # Kept whole for microvm.nix's option checks; the guest module is off below.
  inherit shares;

  module =
    { lib, ... }:
    {
      boot.isContainer = true;
      # microvm.nix's guest side (virtiofs mounts, the /var volume, store
      # overlay, kernel settings) assumes a VM; nspawn bind-mounts the same
      # paths before the guest starts. Its options stay readable for the
      # runner and the manifest.
      microvm.guest.enable = false;
      # What that guest side would have set and the QEMU guest relies on:
      # networkd for DHCP, without wait-online.
      networking.useNetworkd = lib.mkDefault true;
      systemd.network.wait-online.enable = lib.mkDefault false;
      # The NIC is the TAP device nspawn-net creates, which the stock
      # useDHCP match (Kind=!*) and dhcpcd's interface scan both skip.
      systemd.network.networks."10-sprout-eth0" = {
        matchConfig.Name = "eth0";
        networkConfig.DHCP = "ipv4";
        # resolved is off (nix/guest/base.nix); the gateway is named statically.
        dhcpV4Config.UseDNS = false;
      };
      # The guest resolves through the gateway as under QEMU, not the host's
      # resolv.conf a container would otherwise inherit.
      networking.useHostResolvConf = lib.mkForce false;
      # Evicts virtiofs inodes for Virtualization.framework; nothing to evict.
      systemd.sockets.sprout-virtiofs-reclaim.enable = false;
    };

  # Not microvm.nix's runner: bundle.nix links this instead.
  runnerFor =
    nixos:
    let
      inherit (nixos.config.system.build) toplevel;
      varVolume = lib.findFirst (v: v.image == "var.img") null nixos.config.microvm.volumes;
    in
    hostPkgs.writeShellScript "sprout-nspawn-runner" ''
      set -euo pipefail
      ${lib.optionalString (varVolume != null) ''
        if [ ! -e var.img ]; then
          ${hostPkgs.coreutils}/bin/truncate -s ${toString varVolume.size}M var.img
          ${hostPkgs.e2fsprogs}/bin/mkfs.ext4 -q ${
            lib.escapeShellArgs (
              lib.optionals (varVolume.label != null) [
                "-L"
                varVolume.label
              ]
              ++ lib.optionals (varVolume.mkfsExtraArgs != null) varVolume.mkfsExtraArgs
            )
          } var.img
        fi
      ''}
      exec ${hostPkgs.util-linux}/bin/unshare --mount --propagation private \
        ${stage2 toplevel} ${socketPlaceholder network} ${socketPlaceholder control} \
        ${lib.concatMapStringsSep " " bindArg bindShares}
    '';

  backend = {
    kind = "nspawn";
    network = {
      transport = "qemu-stream";
      socket = network;
    };
    control = {
      protocol = "nspawn-ctl";
      socket = control;
    };
    console.mode = "stdio";
    sidecars = [ ];
  };

  substitutions = [
    {
      placeholder = socketPlaceholder network;
      value = "socket:${network}";
    }
    {
      placeholder = socketPlaceholder control;
      value = "socket:${control}";
    }
  ];
}
