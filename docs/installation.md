# Installation, NixOS, and Project Status

## Host Requirements

- Linux with systemd, root privileges, and a ZFS pool (`$CRADLE_ZFS`, for example `rpool/cradle`).
- Tools on `PATH`: `ip` (`iproute2`), `nft`, `mount`, `zfs`, `mkfs.ext4`, `e2fsck`, `resize2fs`, GNU `tar`, `sysctl` (`procps`), and `wg` (for `cradle-wg`).
- CA certificates (for example `/etc/ssl/certs/ca-certificates.crt`), for pulling images and for `cradle-inject` with an `https` upstream.
- For boxes: `/dev/kvm`, `cloud-hypervisor`, `/var/lib/cradle/vmlinux`, and `cradle-init`.
- `cradle` loads `cradle-init` from `$CRADLE_INIT`, or from the directory containing `cradle`.
- `cradle daemon` runs as root, from a service that must be called `cradle.service`, with `Type=notify`. Enable the service, because it writes and starts the units of the boxes after a boot.
- If another host firewall drops forwarded traffic, allow forwarding for the `direct` services' host interfaces (`crgw*`).

### Guest Kernel Requirements

The guest kernel requires ext4, `virtio-pci` with `virtio-blk` and `virtio-net`, `CONFIG_IP_PNP`, `CONFIG_BLK_DEV_INITRD`, `CONFIG_VIRTIO_VSOCKETS`, and on `x86_64`, `CONFIG_PVH` and ACPI. The flake's `guest-kernel` package includes these plus TUN, policy routing, and nftables for Tailscale inside boxes, veth, bridge, dummy, and WireGuard devices and netem for network testing, and overlayfs and bridge netfilter for Docker.

## Nix and NixOS

- `nix build` produces `cradle` (wrapped with all host tools except `zfs`, which must match the host kernel), `cradle-proxy`, `cradle-inject`, `cradle-wg`, static `cradle-init` in `libexec/cradle`, and shell completions.
- `flake.nix` also provides `guest-kernel`.
- `nix develop` provides Go and the same toolset.
- The HTML pages are not in git. `nix build` renders them from `internal/pages/web`, and bundles the admin panel from `internal/panel/web`, with the components of [cy-design-system](https://github.com/makethisright/cy-design-system), pinned in `flake.nix`, in every theme it has: `cy` (default), which has Cradle's own mark, `cyberacme`, and any others. A theme gets plain wording unless `internal/pages/web/build.mjs` has its own for it. The proxy's pages use one theme: `services.cradle.proxy.theme.default = "cyberacme"` on NixOS, or `cradle.override { theme = "cyberacme"; }`. The admin panel starts with it, and also embeds the themes of `theme.selectable` (`panelThemes` in the override), which are all of them unless you set it. Before running `go build` or `go test` by hand, run `nix run .#pages` in the repository root; the flake's `vet`, `test`, `staticcheck`, and `deadcode` apps do it themselves.

### NixOS Module

The module configures the host for `cradle`:

- Sets `CRADLE_ZFS`, ZFS, `tun`/`bridge` modules, and IP forwarding.
- Creates the `cradle` group, and a group `cradle-link-<endpoint>` for each endpoint's socket.
- Installs `cradle.service` and the guest kernel.
- With `proxy.domain` or `proxy.sites`, installs `cradle-proxy.service` (user `cradle-proxy`, `CAP_NET_BIND_SERVICE` only, state in `/var/lib/cradle-proxy`). `proxy.domain` is the endpoint `local`.
- For each of `relays`, installs `cradle-relay-<name>.service`, which connects the endpoint of that name to [a proxy on another host](remote-proxy.md).
- Adds a systemd drop-in for `cradle-box@` to add host `zfs` to `PATH` and order after `zfs.target`.
- Exposes `services.cradle.package` to override the package.

```nix
{
  inputs.cradle.url = "github:makethisright/cy";

  outputs = { nixpkgs, cradle, ... }: {
    nixosConfigurations.host = nixpkgs.lib.nixosSystem {
      modules = [
        cradle.nixosModules.default
        {
          services.cradle = {
            enable = true;
            buildGuestKernel = true;
            # guestKernel = ./vmlinux; # or bring your own
            dataset = "rpool/cradle";
            proxy = {
              domain = "boxes.example.com";
              openFirewall = true;
            };
          };
          security.acme = {
            acceptTerms = true;
            defaults.email = "you@example.com";
          };
          # Alternate page theme: services.cradle.proxy.theme.default = "cyberacme";
          # Offline hosts: services.cradle.proxy.localCA.enable = true;
          # Optional (must be set together): certFile (Nix path) and
          # keyFile (runtime path string outside the Nix store).
        }
      ];
    };
  };
}
```

Warning: `networking.nftables.flushRuleset = true` clears the host's nftables tables for `direct` services, networks, and boxes on every firewall reload until those units restart.

If `net.bridge.bridge-nf-call-iptables` is `1` (Docker and Kubernetes usually set it), traffic inside a cradle network also passes the host's own firewall rules. A firewall that drops forwarded traffic by default, as Docker's can, then blocks it. Allow traffic that stays on a cradle bridge, for example with `iptables -I DOCKER-USER -i crn+ -o crn+ -j ACCEPT`.

### Running Beside cyac

`cradle` was called `cyac`, and still is on `main`. Both can run on one NixOS host. Their units, users, directories, sockets, network interfaces, nftables tables and address ranges (`10.42.0.0/16` for `cyac`, `10.44.0.0/16` for `cradle`) differ. Give `cradle` its own ZFS dataset, domain and proxy ports:

```nix
# flake.nix
inputs.cyacrt.url = "github:makethisright/cy/main";
inputs.cradle.url = "github:makethisright/cy/experimental-next";
```

```nix
# a module of the host
{
  imports = [ cyacrt.nixosModules.default cradle.nixosModules.default ];
  services.cyac = { enable = true; dataset = "rpool/cyac"; /* ... */ };
  services.cradle = {
    enable = true;
    buildGuestKernel = true;
    dataset = "rpool/cradle";
    proxy = {
      domain = "cradle.example.com";
      httpPort = 8080;
      httpsPort = 8443;
      localCA.enable = true; # Let's Encrypt only connects to 80 and 443
    };
  };
}
```

- The module refuses to build if `cradle` has `cyac`'s dataset or ports.
- The systemd units that you write for services can't be shared. Each belongs to one network namespace, so write a second one for `cradle`.
- `cradle` doesn't read `cyac`'s state, and can't import its exports. [Copy a disk by hand](boxes-and-runtimes.md#copying-a-disk-by-hand) to move a box.
- Boxes see the same interface under both: the image labels `cyac.nullvoid.space/*`, the files in `/run/cyac`, and the domain `cyac.internal`. The same images therefore work with both.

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
- Seeding a box and bringing up its network on a NixOS host with KVM, before disks were ZFS zvols.
- With the removed `runc` runtime, prior to conf files: image `USER`, proxy auth/header/cookie stripping, and **404**/**502** responses.
- `cradle-init` initramfs under QEMU (TCG) with the flake kernel (busybox in all three modes and a NixOS disk).
- Exec agent protocol over a pipe.
- The daemon's units, live route changes and a reboot, in a systemd 259 container without VMs.
- On a NixOS host with KVM and ZFS, with an Alpine image in `command` mode: seeding a box, `cradle exec`, the `direct` service and DNS, exposed ports with tokens and browser login, access requests from a VM, exporting and importing a box, restarting the daemon under running boxes, `cradle rm --purge`, a local CA, access to the socket as a member of the `cradle` group, a box with a volume, a clean stop, and `cradle kill`.

### Not Tested Yet

- Reseeding a box and [copying a disk by hand](boxes-and-runtimes.md#copying-a-disk-by-hand) on a real ZFS host.
- `cradle` and `cyac` running on one host. The NixOS configuration of both together has been evaluated.
- Routes to services other than `direct` with VMs. They were tested under systemd with real WireGuard, but with network namespaces in place of the boxes.
- Boxes in `init` mode on ZFS, and stopping one while it boots.
- Stopping a box while a new image is formatted, a volume is filled or a data disk grows.
- [A proxy on another host](remote-proxy.md). `go test` runs the tunnel between two ends in one process.
- Online disk growth in a VM.
- `exeuntu` `/etc/fstab` compatibility with a bare ext4 `/dev/vda`.
- Real ACME issuance.

### Not Built Yet

- API socket authentication (beyond the `SO_PEERCRED` root check on state updates).
- Terminal resize forwarding and exit status propagation in `cradle exec`.
- SSH front door.
- Cloud Hypervisor `--landlock` confinement.
- Auto-starting stopped boxes on proxy request.
- Multi-network boxes.
- Per-box secrets in services (services currently receive only the box source IP).
