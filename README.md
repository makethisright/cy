# cyacrt

`cyacrt` is a single-host VM and container runtime in Go, modeled after `exe.dev`. It runs persistent boxes from OCI images on declared IPv4 networks behind an authenticated HTTPS reverse proxy.

## Architecture

State is stored as INI files under `/var/lib/cyac/conf/<tenant>`, one file per object (`<name>.<kind>`):

- **`cybox`**: A VM (`cloud-hypervisor`, default) or container (`runc`, `runsc`) backed by a persistent ext4 ZFS zvol.
- **`cynetwork`**: An IPv4 `/24` bridge in `10.42.0.0/16`, with routes that send DNS names, or everything else, to services.
- **`cyservice`**: Where a route leads: systemd units in a network namespace, such as a WireGuard tunnel or a key-injecting proxy. `direct`, the exit through the host, is built in.

`cyac-generator` converts these files into systemd units on boot and on `systemctl daemon-reload`. `cyac daemon` serves the local API and syncs box metadata and credentials. `cyac proxy` terminates TLS and forwards exposed ports over file descriptors passed by the daemon.

## Quick Start

Write object files under `/var/lib/cyac/conf/default/`:

```ini
# dev.cynetwork
[Network]
Route=default service:direct

# web.cybox
[Box]
Image=ghcr.io/boldsoftware/exeuntu
CPU=2
Memory=4G
Network=dev
DiskSize=25G
Autostart=yes
```

Reload systemd and manage the box with `cyac`:

```sh
systemctl daemon-reload

cyac start web                        # seeds the ZFS disk on first start
cyac ls                               # the context's tenant (-A: every tenant)
cyac exec web                         # PTY shell (vsock in VMs, runc exec in containers)
cyac console web                      # serial console (Ctrl-] or Enter ~ . detaches)
cyac expose web app=8000              # https://app.web.<domain> + image defaults
cyac expose --public web site=8788    # public port without token auth
cyac token create web --note laptop   # prints secret and browser login URL
cyac unexpose web site
cyac stop web
```

Run `cyac help <command>` for full CLI options, or `cyac completion bash|zsh|fish|powershell` for shell completions.

## Documentation

- [Configuration and Lifecycle](docs/configuration.md) — object kinds, tenants, key reference, systemd units, leases, states, resizing, and removal.
- [Boxes, Disks, and Runtimes](docs/boxes-and-runtimes.md) — ZFS zvol seeding, reseeding, volumes, execution modes, runtimes, `cyac-init`, shell/console, `box.json`, and credentials.
- [Networking, DNS, and Services](docs/networking-and-services.md) — bridge isolation, routes, egress audit, services, WireGuard, `cyac-inject`, and DNS.
- [Daemon, Proxy, and Authentication](docs/proxy-and-auth.md) — daemon and proxy flags, socket permissions, port exposure, tokens, browser login, ACME, and local CA.
- [Installation, NixOS, and Project Status](docs/installation.md) — host and guest kernel requirements, Nix flake, NixOS module, releases, and current testing status.

## Code Layout

The pipeline from config file to running box uses one package per stage; the first three are pure and tested against golden files:

| Package / Binary | Responsibility |
| :--- | :--- |
| `internal/conf` | Parses and validates INI config files. |
| `internal/units`, `cmd/cyac-generator` | Generates systemd units from config files. |
| `internal/render` | Renders `ip`, `nft`, `sysctl`, and `wg` plans. |
| `internal/run` | Runs plans, manages disks, and supervises boxes. |
| `internal/driver`, `internal/runtime/*` | Runtime interface (`cloudhypervisor`, `runc`/`runsc`). |
| `internal/box`, `internal/lease` | Image unpacking, ZFS zvols, reseeding, volumes, and address leases. |
| `internal/dns`, `internal/mapping`, `internal/egress` | Per-tenant `cyac dns` resolver (`cydns@`) and its helpers (`cymap@`, `cyegress@`). |
| `internal/proxy`, `internal/token`, `internal/localca` | HTTPS reverse proxy, SQLite token store, and local CA. |
| `internal/server`, `internal/api`, `internal/client`, `internal/credential` | Daemon Unix socket API, client, and credentials. |
| `internal/agent`, `cmd/cyac-init` | Static VM PID 1, initramfs builder, and vsock exec/proxy agent. |
| `cmd/cyac`, `cmd/cyac-inject`, `cmd/cyac-wg` | Main CLI/daemon/proxy binary, and what a service's units can run: a header-injecting proxy and WireGuard setup. |
| `flake.nix`, `nix/` | Nix packages (`cyac`, `guest-kernel`) and NixOS module. |

## Versions

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) in [VERSION](VERSION). See [Installation, NixOS, and Project Status](docs/installation.md) for release steps and what has been tested.
