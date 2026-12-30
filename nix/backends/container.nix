# Namespaces instead of a VM, for Linux hosts without /dev/kvm. The guest is
# the same NixOS definition with systemd as PID 1, started by
# `sprout container-run`, which owns its NIC bridge, control socket and /var
# image for its whole life.
#
# Same as under QEMU: one NIC on the daemon's embedded network (QEMU's stream
# framing), /var as the instance's ext4 var.img, shares at their guest paths.
# Different: no separate kernel (no kernel modules, no vcpu/mem limits),
# shares are bind mounts, and the guest uses the host's /nix/store and, when
# one runs, its nix-daemon. The runner needs root.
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
  control = "container-ctl.sock";

  # The runner binds the host store at /nix/store itself.
  bindShares = lib.filter (s: s.tag != "ro-store") shares;
  # Mount points come from credential targets and cache paths in the user's
  # definition, and the runner script runs as root.
  bindArg =
    s:
    assert lib.assertMsg (
      !lib.hasInfix ":" s.mountPoint
    ) "the container backend cannot bind a share at ${s.mountPoint}: a guest path cannot contain ':'";
    lib.escapeShellArg "--bind${lib.optionalString s.readOnly "-ro"}=${s.mountPoint}:${s.source}";
in
{
  inherit shares;
  # The runner binds every share, read-only ones included, before the guest
  # starts.
  guestMountsShares = false;

  module =
    { config, lib, ... }:
    {
      assertions = [
        {
          assertion = config.microvm.writableStoreOverlay == null;
          message = "sprout: the container backend does not support writableStore: the guest uses the host's /nix/store and builds through the host's nix-daemon when one runs";
        }
      ];
      boot.isContainer = true;
      # microvm.nix's guest side (virtiofs mounts, the /var volume, the store
      # overlay, kernel settings) assumes a VM; the runner mounts the same
      # paths before the guest starts. Its options stay readable for the
      # runner and the manifest.
      microvm.guest.enable = false;
      # What that guest side sets and the QEMU guest relies on.
      networking.useNetworkd = lib.mkDefault true;
      systemd.network.wait-online.enable = lib.mkDefault false;
      # The NIC is a TAP device, which the stock useDHCP match (Kind=!*) and
      # dhcpcd's interface scan both skip.
      systemd.network.networks."10-sprout-eth0" = {
        matchConfig.Name = "eth0";
        networkConfig.DHCP = "ipv4";
        # The gateway is named statically (nix/guest/base.nix).
        dhcpV4Config.UseDNS = false;
      };
      networking.useHostResolvConf = lib.mkForce false;
      # Kernel interfaces a container cannot mount.
      systemd.suppressedSystemUnits = [
        "sys-kernel-debug.mount"
        "sys-kernel-tracing.mount"
        # Writes the machine ID to a root that is a tmpfs, and its sync(2)
        # flushes every filesystem of the host: a guest killed meanwhile
        # keeps /var mounted until the host's disks catch up.
        "systemd-machine-id-commit.service"
      ];
      # Evicts virtiofs inodes for Virtualization.framework; nothing to evict.
      systemd.sockets.sprout-virtiofs-reclaim.enable = false;
    };

  # Not microvm.nix's runner: bundle.nix links this instead.
  runnerFor =
    nixos:
    let
      varVolume = lib.findFirst (v: v.image == "var.img") null nixos.config.microvm.volumes;
      spec = hostPkgs.writeText "sprout-container-spec.json" (
        builtins.toJSON {
          version = 1;
          toplevel = nixos.config.system.build.toplevel;
          hostname = nixos.config.networking.hostName;
          inherit (guest) mac;
          var = {
            image = "var.img";
            sizeMiB = varVolume.size;
            mkfs = [
              "${hostPkgs.e2fsprogs}/bin/mkfs.ext4"
              "-q"
            ]
            ++ lib.optionals (varVolume.label != null) [
              "-L"
              varVolume.label
            ]
            ++ lib.optionals (varVolume.mkfsExtraArgs != null) varVolume.mkfsExtraArgs;
          };
        }
      );
    in
    hostPkgs.writeShellScript "sprout-container-runner" ''
      exec "''${SPROUT_EXE:?the container backend runs only under a sprout daemon, which sets SPROUT_EXE}" \
        container-run --spec=${spec} \
        --net-socket=${socketPlaceholder network} --control-socket=${socketPlaceholder control} \
        ${lib.concatMapStringsSep " " bindArg bindShares}
    '';

  backend = {
    kind = "container";
    network = {
      transport = "qemu-stream";
      socket = network;
    };
    control = {
      protocol = "container-ctl";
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
