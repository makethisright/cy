# cy

The cyac runtime: a small single-host take on exe.dev. Boxes behave like
small VMs, built from any OCI image, on networks you declare, behind an
HTTPS proxy that is closed by default. The code should stay small enough to
review by hand.

## How it works

- **Conf files.** One ini file per object in `/var/lib/cyac/conf`
  (`cybox`, `cynetwork`, `cygateway`, `cyservice`). A systemd generator turns
  them into units, and each unit runs `cyac run start|stop`.
- **Disks.** A box's disk is a ZFS clone of its image, which is unpacked
  once per image. Everything written to the disk survives stops and reboots.
  Changing `Image=` reseeds the root disk; volumes stay on a separate data
  disk.
- **Runtimes.** Boxes boot under Cloud Hypervisor with a small initramfs
  PID 1 (`cyac-init`). runc and gVisor (`runsc`) are used only when a file
  sets `Runtime=`. A box never falls back to another runtime.
- **Networks.** A box can reach only what its network attaches: at most one
  gateway (direct or WireGuard) and any number of services. Boxes resolve each
  other as `<name>.cyac.internal`.
- **Services.** A cyservice is a confined container that boxes call. It
  reads secret files that boxes can not read.
- **Proxy.** `cyac expose` publishes named ports at
  `<port>.<box>.<root domain>`, with certificates from on-demand ACME or a
  local CA. Every request must carry a token scoped to a port, a box or a
  tenant.

```ini
# out.cygateway
[Gateway]
Kind=direct

# dev.cynetwork
[Network]
Attach=gateway:out

# web.cybox
[Box]
Image=ghcr.io/boldsoftware/exeuntu
CPU=2
Memory=4G
Network=dev
DiskSize=25G
Autostart=yes
```

## Usage

There is no command that writes the files yet; write them by hand.

```sh
cyac daemon --domain boxes.example.com --proxy-group cyac-proxy   # or let the NixOS module run both
cyac proxy --domain boxes.example.com --acme-email you@example.com  # as an unprivileged cyac-proxy user

$EDITOR /var/lib/cyac/conf/web.cybox   # and its network and gateway, as above
systemctl daemon-reload

cyac start web                       # seeds the disk on its first start
cyac ls
cyac shell web                       # a shell
cyac console web                     # the console; Ctrl-] or Enter ~ . detaches
cyac expose web app=8000             # https://app.web.… and the image's defaults
cyac token create web --note laptop  # a token for every port of web; prints its login link
cyac token ls web
cyac unexpose web
cyac stop web
```

To resize a box, raise `DiskSize=` (or `Memory=`, `CPU=`), run
`systemctl daemon-reload` and restart it. To remove one, stop it, delete its
file and `zfs destroy $CYAC_ZFS/boxes/<name>`.

## Installing

On NixOS, import the flake's module:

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
            dataset = "rpool/cyac";    # box and service disks become zvols under it
            proxy = {
              domain = "boxes.example.com";   # with a wildcard DNS record pointing here
              openFirewall = true;
            };
          };
          security.acme = {
            acceptTerms = true;
            defaults.email = "you@example.com";
          };
        }
      ];
    };
  };
}
```

Other hosts need Linux with systemd, a ZFS pool, and KVM for VMs.
[docs/install.md](docs/install.md) lists the full host requirements and
module options.

## Docs

- [Objects and conf files](docs/objects.md): the four kinds, every key,
  units, leases.
- [Disks, images and runtimes](docs/disks.md): seeding, reseeding, volumes,
  resizing, run modes, runtimes.
- [Networking and DNS](docs/networking.md): bridges, gateways, service
  namespaces, resolvers.
- [Proxy, tokens and box info](docs/proxy.md): expose, tokens, browser
  login, local CA, `/run/cyac/box.json`.
- [Services](docs/services.md): secret files boxes can not read, and
  `cyac-inject`.
- [Internals](docs/internals.md): daemon and CLI, states, cyac-init, shell,
  console, stops, code layout.
- [Installing](docs/install.md): host requirements, Nix package and module.
- [Development](docs/development.md): checks, versions and releases, what
  has been tested.

## Not built yet

- CLI commands that write the conf files (`cyac new` and friends), and
  removing a box's disk.
- Authentication on the API socket (it is root-only, or one group's).
- Terminal resizes after `cyac shell` starts, and passing its exit status
  back.
- An SSH front door.
- Confining Cloud Hypervisor with its `--landlock` rules.
- Auto-starting a box on request.
- Boxes on more than one network, and egress allowlists.
- Per-box secrets: a service sees which box calls it only by source IP, and
  every box on an attaching network gets the same key.
