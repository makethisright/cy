# cyacrt

`cyacrt` is a single-host VM and container runtime in Go, modeled after `exe.dev`. It runs persistent boxes from OCI images on declared IPv4 networks behind an authenticated HTTPS reverse proxy.

## Architecture

State is stored as INI files under `/var/lib/cyac/conf/<tenant>`, one file per object (`<name>.<kind>`):

- **`cybox`**: A VM (`cloud-hypervisor`, default) or container (`runc`, `runsc`) backed by a persistent ext4 ZFS zvol.
- **`cynetwork`**: An IPv4 `/24` bridge in `10.42.0.0/16` with up to one gateway and any number of services.
- **`cygateway`**: A network namespace routing out through the host (`direct`) or WireGuard (`wireguard`), running `cydns@<gateway>`.
- **`cyservice`**: A confined container (`runsc` by default) reachable on attached networks that exits through its own gateway.

`cyac-generator` converts these files into systemd units on boot and on `systemctl daemon-reload`. `cyac daemon` serves the local API and syncs box metadata and credentials. `cyac proxy` terminates TLS and forwards exposed ports over file descriptors passed by the daemon.

## Quick Start

Write object files under `/var/lib/cyac/conf/default/`:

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

- [Component Communication Architecture](docs/architecture.md) — execution contexts, sockets and protocols, and per-component Mermaid diagrams for `user`, `cyac proxy`, `cyac edge serve`, `cyac edge connect`, `cyac daemon`, and `box`.
- [Configuration and Lifecycle](docs/configuration.md) — object kinds, tenants, key reference, systemd units, leases, states, resizing, and removal.
- [Boxes, Disks, and Runtimes](docs/boxes-and-runtimes.md) — ZFS zvol seeding, reseeding, volumes, execution modes, runtimes, `cyac-init`, shell/console, `box.json`, and credentials.
- [Networking, DNS, and Services](docs/networking-and-services.md) — bridge isolation, direct and WireGuard gateways, `cydns`, `cyservice`, and `cyac-inject`.
- [Daemon, Proxy, and Authentication](docs/proxy-and-auth.md) — daemon and proxy flags, socket permissions, port exposure, tokens, browser login, ACME, and local CA.
- [Remote Edge Proxy](docs/edge.md) — PQC mTLS 1.3 + `yamux` backhaul, selective `--edge` exposure, hostname allocation, and NixOS configuration.
- [Installation, NixOS, and Project Status](docs/installation.md) — host and guest kernel requirements, Nix flake, NixOS module, releases, and current testing status.

## Code Layout

The pipeline from config file to running box uses one package per stage; the first three are pure and tested against golden files:

| Package / Binary | Responsibility |
| :--- | :--- |
| `internal/conf` | Parses and validates INI config files. |
| `internal/units`, `cmd/cyac-generator` | Generates systemd units from config files. |
| `internal/render` | Renders `ip`, `nft`, `sysctl`, and `wg` plans. |
| `internal/run` | Runs plans, manages disks, and supervises workloads. |
| `internal/driver`, `internal/runtime/*` | Runtime interface (`cloudhypervisor`, `runc`/`runsc`). |
| `internal/box`, `internal/lease` | Image unpacking, ZFS zvols, reseeding, volumes, and address leases. |
| `internal/dns` | Per-gateway `cyac dns` resolver (`cydns@`). |
| `internal/proxy`, `internal/token`, `internal/localca` | HTTPS reverse proxy, SQLite token store, and local CA. |
| `internal/server`, `internal/api`, `internal/client`, `internal/credential` | Daemon Unix socket API, client, and credentials. |
| `internal/agent`, `cmd/cyac-init` | Static VM PID 1, initramfs builder, and vsock exec/proxy agent. |
| `cmd/cyac`, `cmd/cyac-inject` | Main CLI/daemon/proxy binary and header-injecting proxy service. |
| `flake.nix`, `nix/` | Nix packages (`cyac`, `cyac-inject-image`, `guest-kernel`) and NixOS module. |

## Versions

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) in [VERSION](VERSION). See [Installation, NixOS, and Project Status](docs/installation.md) for release steps and what has been tested.
