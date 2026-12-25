# Installation, NixOS, and Project Status

## Host Requirements

- Linux with systemd, root privileges, and a ZFS pool (`$CYAC_ZFS`, for example `rpool/cyac`).
- Tools on `PATH`: `ip` (`iproute2`), `nft`, `mount`, `zfs`, `mkfs.ext4`, `e2fsck`, `resize2fs`, GNU `tar`, `sysctl` (`procps`), and `wg` (for WireGuard gateways).
- Runtime dependencies:
  - **Cloud Hypervisor**: `/dev/kvm`, `cloud-hypervisor`, `/var/lib/cyac/vmlinux`, and `cyac-init`.
  - **runc**: `runc` on a cgroup v2 host.
  - **runsc**: `runsc` (default for services).
- `cyac` loads `cyac-init` from `$CYAC_INIT`, or from the directory containing `cyac`. `cyac-generator` loads `cyac` from its own directory.
- If another host firewall drops forwarded traffic, allow forwarding for direct gateway host interfaces (`cygw*`).

### Guest Kernel Requirements

The guest kernel requires ext4, `virtio-pci` with `virtio-blk` and `virtio-net`, `CONFIG_IP_PNP`, `CONFIG_BLK_DEV_INITRD`, `CONFIG_VIRTIO_VSOCKETS`, and on `x86_64`, `CONFIG_PVH` and ACPI. The flake's `guest-kernel` package includes these plus TUN, policy routing, and nftables for Tailscale inside boxes, veth, bridge, dummy, and WireGuard devices and netem for network testing, and overlayfs and bridge netfilter for Docker.

## Nix and NixOS

- `nix build` produces `cyac` (wrapped with all host tools except `zfs`, which must match the host kernel), `cyac-generator`, static `cyac-init` in `libexec/cyac`, and shell completions.
- `flake.nix` also provides `cyac-inject-image` (uncompressed tarball for `cyservice`) and `guest-kernel`.
- `nix develop` provides Go and the same toolset.
- The proxy's HTML pages are not in git. `nix build` renders them from `internal/proxy/web` with the components of [cy-design-system](https://github.com/makethisright/cy-design-system), pinned in `flake.nix`, in every theme it has: `cyberacme` (default), the neutral `cy`, and any added later. A new theme gets the neutral wording unless `internal/proxy/web/build.mjs` has its own for it. The binary embeds one theme: `services.cyac.proxy.theme = "cy"` on NixOS, or `cyac.override { theme = "cy"; }`. Before running `go build` or `go test` by hand, run `nix run .#pages` in the repository root; the flake's `vet`, `test`, `staticcheck`, and `deadcode` apps do it themselves.

### NixOS Module

The module configures the host for `cyac`:

- Sets `CYAC_CONF` (`services.cyac.confDir`, default `"/var/lib/cyac/conf"`) for the CLI, the daemon and, through systemd's `ManagerEnvironment=`, `cyac-generator`; sets `CYAC_ZFS`, ZFS, `tun`/`bridge` modules, and IP forwarding.
- Creates `confDir/default`, links `/var/lib/cyac/images/cyac-inject.tar`, and creates the `cyac` group.
- Installs `cyac-generator`, `cyac.service`, `cyac-proxy.service` (user `cyac-proxy`, `CAP_NET_BIND_SERVICE` only, state in `/var/lib/cyac-proxy`), and the guest kernel.
- Adds systemd drop-ins for `cybox@` and `cyservice@` to add host `zfs` to `PATH` and order after `zfs.target`.
- Exposes `services.cyac.package` to override the package.

```nix
{
  inputs.cyacrt.url = "github:makethisright/cy";

  outputs = { nixpkgs, cyacrt, ... }: {
    nixosConfigurations.host = nixpkgs.lib.nixosSystem {
      modules = [
        cyacrt.nixosModules.default
        {
          services.cyac = {
            enable = true;
            buildGuestKernel = true;   # omit without KVM
            # guestKernel = ./vmlinux; # or bring your own
            # defaultRuntime = "runc"; # no KVM; trusted boxes only
            dataset = "rpool/cyac";
            proxy = {
              domain = "boxes.example.com";
              openFirewall = true;
            };
          };
          security.acme = {
            acceptTerms = true;
            defaults.email = "you@example.com";
          };
          # Neutral login and error pages: services.cyac.proxy.theme = "cy";
          # Offline hosts: services.cyac.proxy.localCA.enable = true;
          # Optional (must be set together): certFile (Nix path) and
          # keyFile (runtime path string outside the Nix store).
        }
      ];
    };
  };
}
```

Warning: `networking.nftables.flushRuleset = true` clears cyac's gateway, network, and box nftables tables on every firewall reload until those units restart.

If `net.bridge.bridge-nf-call-iptables` is `1` (Docker and Kubernetes usually set it), traffic inside a cyac network also passes the host's own firewall rules. A firewall that drops forwarded traffic by default, as Docker's can, then blocks it. Allow traffic that stays on a cyac bridge, for example with `iptables -I DOCKER-USER -i cyn+ -o cyn+ -j ACCEPT`.

## Releases and Versioning

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) and are stored in [VERSION](../VERSION). Nix builds inject it via `-X main.version`; plain `go build` reports `dev`.

To release:

1. Run `scripts/release.sh proud|default|shame` (or pass an explicit version) to update `VERSION` and `CHANGELOG.md`.
2. Open a pull request titled `Release v<x.y.z>`.
3. Merge the pull request.
4. Tag the merge commit `v<x.y.z>`.

## Testing Status

CI (`.github/workflows/go.yml`) runs `gofmt`, `go vet`, `go test`, and `staticcheck` on every pull request and push to `main`. `go test` checks golden outputs for `internal/units` and `internal/render`, and validates rendered nftables scripts with `nft -c` when `nft` and user namespaces are available.

### Tested

- Pure stages (`conf`, `units`, `render`) and `nft -c` validation via `go test`.
- Seeding a box and bringing up its network on a NixOS host with KVM (prior to the ZFS zvol migration).
- Under `runc` (sandbox without KVM, prior to conf files): systemd boot, `command` and `pause` modes, image `USER`, proxy auth/header/cookie stripping, **404**/**502** responses, clean halt, and disk persistence.
- `cyac-init` initramfs under QEMU (TCG) with the flake kernel (busybox in all three modes and a NixOS disk).
- Exec agent protocol over a pipe.

### Not Tested Yet

- ZFS zvol disks on a real ZFS host.
- Services, WireGuard gateways, and `runsc` services on a real host.
- Exec over vsock and agent-driven stop under Cloud Hypervisor.
- Online disk growth under `runc` or in a VM.
- `exeuntu` `/etc/fstab` compatibility with a bare ext4 `/dev/vda`.
- Real ACME issuance and non-root `cyac` group socket access.

### Not Built Yet

- CLI commands to write conf files (`cyac new`, etc.) and destroy box disks.
- API socket authentication (beyond the `SO_PEERCRED` root check on state updates).
- Terminal resize forwarding and exit status propagation in `cyac exec`.
- SSH front door.
- Cloud Hypervisor `--landlock` confinement.
- Auto-starting stopped boxes on proxy request.
- Multi-network boxes and egress allowlists.
- Per-box secrets in services (services currently receive only the box source IP).
