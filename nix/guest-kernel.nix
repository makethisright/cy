# An uncompressed guest vmlinux for Cloud Hypervisor, built from any kernel
# source (e.g. the host's, so guest and host match), from defconfig plus
# kvm_guest.config. Everything a box needs is built in: there are no modules
# on the box's disk.
{
  lib,
  stdenv,
  bc,
  bison,
  flex,
  perl,
  elfutils,
  openssl,
  python3,
  src,
  version,
}:

let
  # Cloud Hypervisor devices and boot (virtio-pci, ip=, serial console;
  # on x86_64 a PVH entry point and ACPI, which is how the guest powers the
  # VM off), cradle-init's initramfs and vsock, the root fs, and what systemd
  # wants.
  needed = [
    "PCI"
    "VIRTIO_PCI"
    "VIRTIO_BLK"
    "VIRTIO_NET"
    "VIRTIO_BALLOON"
    "SERIAL_8250"
    "SERIAL_8250_CONSOLE"
    "IP_PNP"
    "BLK_DEV_INITRD"
    "VSOCKETS"
    "VIRTIO_VSOCKETS"
    "UNIX98_PTYS"
    "EXT4_FS"
    "DEVTMPFS"
    "DEVTMPFS_MOUNT"
    "TMPFS_POSIX_ACL"
    "TMPFS_XATTR"
    "AUTOFS_FS"
    "FHANDLE"
    "CGROUPS"
    "MEMCG"
    "BPF_SYSCALL"
    "CGROUP_BPF"
    # Namespaces and seccomp for the Nix build sandbox, bubblewrap and
    # rootless containers inside a box. x86_64's defconfig leaves USER_NS off.
    "NAMESPACES"
    "USER_NS"
    "PID_NS"
    "NET_NS"
    "IPC_NS"
    "UTS_NS"
    "SECCOMP"
    "SECCOMP_FILTER"
    # Tailscale and other VPNs inside a box: a TUN device, policy routing
    # (ip rule), and nftables with the xtables matches iptables-nft uses, so
    # either of tailscale's firewall modes works. Legacy iptables tables
    # are left out; recent kernels hide them behind NETFILTER_XTABLES_LEGACY.
    "TUN"
    "IPV6"
    "IP_ADVANCED_ROUTER"
    "IP_MULTIPLE_TABLES"
    "IPV6_MULTIPLE_TABLES"
    "NETFILTER"
    "NETFILTER_ADVANCED"
    "NF_CONNTRACK"
    "NF_CONNTRACK_MARK"
    "NF_NAT"
    "NF_TABLES"
    "NF_TABLES_INET"
    "NF_TABLES_IPV4"
    "NF_TABLES_IPV6"
    "NFT_CT"
    "NFT_NAT"
    "NFT_MASQ"
    "NFT_COMPAT"
    "NETFILTER_XTABLES"
    "NETFILTER_XT_MARK"
    "NETFILTER_XT_CONNMARK"
    "NETFILTER_XT_NAT"
    "NETFILTER_XT_TARGET_MASQUERADE"
    "NETFILTER_XT_MATCH_COMMENT"
    "NETFILTER_XT_MATCH_CONNTRACK"
    "IP_NF_IPTABLES"
    "IP6_NF_IPTABLES"
    # Testing cradle's own networking inside a box: links between network
    # namespaces, bridge and WireGuard devices, nftables reject and log,
    # netem for delay and loss, and /proc/config.gz.
    "VETH"
    "BRIDGE"
    "NF_TABLES_BRIDGE"
    "WIREGUARD"
    "DUMMY"
    "NFT_REJECT"
    "NFT_LOG"
    "NET_SCHED"
    "NET_SCH_NETEM"
    "IKCONFIG"
    "IKCONFIG_PROC"
    # Docker inside a box, together with VETH and BRIDGE above.
    "OVERLAY_FS"
    "BRIDGE_NETFILTER"
    "NETFILTER_XT_MATCH_ADDRTYPE"
  ]
  ++ lib.optionals stdenv.hostPlatform.isx86_64 [
    "PVH"
    "ACPI"
  ];
in
stdenv.mkDerivation {
  pname = "cradle-guest-vmlinux";
  inherit src version;
  nativeBuildInputs = [
    bc
    bison
    flex
    perl
    elfutils
    openssl
    python3
  ];
  postPatch = "patchShebangs scripts";
  configurePhase = ''
    make defconfig kvm_guest.config
    scripts/config ${lib.concatMapStringsSep " " (o: "-e " + o) needed} -d DEBUG_INFO -e DEBUG_INFO_NONE
    make olddefconfig
    for o in ${toString needed}; do
      grep -qx "CONFIG_$o=y" .config || { echo "CONFIG_$o didn't stick (missing dependency?)"; exit 1; }
    done
  '';
  buildPhase =
    if stdenv.hostPlatform.isAarch64 then
      "make -j$NIX_BUILD_CORES Image"
    else
      "make -j$NIX_BUILD_CORES vmlinux";
  installPhase =
    if stdenv.hostPlatform.isAarch64 then
      "cp arch/arm64/boot/Image $out"
    else
      "cp vmlinux $out";
  dontFixup = true;
}
