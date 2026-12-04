# Installing

## Host requirements

Linux with systemd, root, and these tools on PATH: `ip` (iproute2), `nft`,
`mount`, `zfs`, `mkfs.ext4`, `e2fsck`, `resize2fs`, GNU `tar`, `sysctl`
(procps), and `wg` for WireGuard gateways. A ZFS pool: `$CYAC_ZFS` names
the dataset disks go under (e.g. `rpool/cyac`). You also need `runc` for
the runc runtime (on a cgroup v2 host), or `cloud-hypervisor`, KVM and a
guest kernel at `$CYAC_DIR/vmlinux` for the Cloud Hypervisor runtime, and
optionally `runsc` for services. The guest kernel needs ext4, virtio-pci
with virtio-blk/net, `CONFIG_IP_PNP`, initramfs support
(`CONFIG_BLK_DEV_INITRD`), vsock (`CONFIG_VIRTIO_VSOCKETS`), and on x86_64
a PVH entry point (`CONFIG_PVH`) and ACPI; the guest kernels the flake
builds have them all, plus TUN, policy routing and nftables, so tailscale
works in a box. `cyac` finds `cyac-init` next to its own binary, or at
`$CYAC_INIT`, and the generator finds `cyac` next to itself. If another
firewall drops forwarded traffic or input on the bridges (Docker, for
example, or the NixOS firewall), allow `cyn*` to reach port 53 on the
host and let the gateways' traffic through.

## Nix

`nix build` produces `cyac` and `cyac-generator`, wrapped with every tool
they call (runc, cloud-hypervisor, iproute2, nftables, util-linux,
e2fsprogs, GNU tar, procps, wireguard-tools) but `zfs`, which has to match
the host's kernel module and comes from the host, and a static `cyac-init`
in `libexec/cyac`. `nix develop` gives you Go plus the same tools.

On NixOS, the module adds the CLI, `CYAC_DIR` and `CYAC_ZFS` (from the
required `dataset` option), enables ZFS, loads the `tun` and `bridge`
modules, enables IP forwarding, creates the state dir and
`/var/lib/cyac/conf`, installs `cyac-generator` as a systemd generator,
runs `cyac daemon` as `cyac.service` and `cyac proxy` as `cyac-proxy.service`
(user `cyac-proxy`, `CAP_NET_BIND_SERVICE` only, state in
`/var/lib/cyac-proxy`) and links the guest kernel, if there is one. Boxes run
under `cloud-hypervisor`, which needs `/dev/kvm` and a guest kernel, unless
their `Runtime=` says otherwise; `defaultRuntime = "runc"` moves a whole
machine of trusted boxes to runc. `buildGuestKernel` builds the guest kernel
from the host kernel's source:

```nix
{
  inputs.cy.url = "github:makethisright/cy";

  outputs = { nixpkgs, cy, ... }: {
    nixosConfigurations.host = nixpkgs.lib.nixosSystem {
      modules = [
        cy.nixosModules.default
        {
          services.cyac = {
            enable = true;
            buildGuestKernel = true;   # for Cloud Hypervisor; leave off without KVM
            # guestKernel = ./vmlinux;   # or bring your own
            # defaultRuntime = "runc";   # no KVM, and every box trusted
            dataset = "rpool/cyac";   # box and service disks become zvols under it
            proxy = {
              domain = "boxes.example.com";   # with a wildcard DNS record pointing here
              openFirewall = true;
            };
          };
          security.acme = {
            acceptTerms = true;
            defaults.email = "you@example.com";
          };
          # Offline instead: services.cyac.proxy.localCA.enable = true;
          # (optionally with certFile, and keyFile as a runtime path that
          # never enters the nix store). Other NixOS clients trust the CA
          # with security.pki.certificateFiles.
        }
      ];
    };
  };
}
```

If you set `networking.nftables.flushRuleset = true`, every firewall reload
also drops the tables cyac's gateway, network and box units load, until
those units restart. The module warns about this.
