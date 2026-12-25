# cyacrt

`cyacrt` is a single-host VM runtime in Go, modeled after `exe.dev`. It runs persistent boxes from OCI images on declared IPv4 networks behind an authenticated HTTPS reverse proxy.

## Architecture

`cyac daemon` keeps its state in `/var/lib/cyac/state.db`. There are three kinds of object:

- **`cybox`**: A Cloud Hypervisor VM backed by a persistent ext4 ZFS zvol.
- **`cynetwork`**: An IPv4 `/24` bridge in `10.42.0.0/16`, with routes that send DNS names, or everything else, to services.
- **`cyservice`**: Where a route leads: systemd units in a network namespace, such as a WireGuard tunnel or a key-injecting proxy. `direct`, the exit through the host, is built in.

The daemon writes a systemd unit for each object, serves the local API, and syncs box metadata and credentials. The `cyac` CLI changes objects through that API. `cyac proxy` terminates TLS and forwards exposed ports over file descriptors passed by the daemon.

## Quick Start

```sh
cyac network new dev
cyac attach dev direct                # its boxes reach the internet through the host
cyac new web --image ghcr.io/boldsoftware/exeuntu --cpu 2 --memory 4G --disk 25G --autostart

cyac start web                        # seeds the ZFS disk on first start
cyac set web --memory 8G              # applies when the box restarts
cyac restart web
cyac ls                               # the context's tenant (-A: every tenant)
cyac exec web                         # PTY shell (over vsock)
cyac console web                      # serial console (Ctrl-] or Enter ~ . detaches)
cyac expose web app=8000              # https://app.web.<domain> + image defaults
cyac expose --public web site=8788    # public port without token auth
cyac token create web --note laptop   # prints secret and browser login URL
cyac unexpose web site
cyac request ls                       # names that agents in boxes ask for
cyac stop web
cyac rm web                           # keeps the disks; --purge destroys them
```

Run `cyac help <command>` for full CLI options, or `cyac completion bash|zsh|fish|powershell` for shell completions.

## Documentation

- [Configuration and Lifecycle](docs/configuration.md) — object kinds, tenants, key reference, systemd units, leases, states, resizing, and removal.
- [Boxes, Disks, and VMs](docs/boxes-and-runtimes.md) — ZFS zvol seeding, reseeding, volumes, execution modes, `cyac-init`, shell/console, `box.json`, and credentials.
- [Networking, DNS, and Services](docs/networking-and-services.md) — bridge isolation, routes, access requests, egress audit, services, WireGuard, `cyac-inject`, and DNS.
- [Daemon, Proxy, and Authentication](docs/proxy-and-auth.md) — daemon and proxy flags, socket permissions, port exposure, tokens, browser login, ACME, and local CA.
- [Installation, NixOS, and Project Status](docs/installation.md) — host and guest kernel requirements, Nix flake, NixOS module, releases, and current testing status.

## Code Layout

The pipeline from settings to running box uses one package per stage. `conf`, `units` and `render` are pure and tested against golden files:

| Package / Binary | Responsibility |
| :--- | :--- |
| `internal/state` | Stores objects, leases, exposed ports and access requests in SQLite, and checks changes. |
| `internal/conf` | Parses and validates the settings of objects. |
| `internal/units` | Generates systemd units from them, and writes those that differ. |
| `internal/render` | Renders `ip`, `nft`, `sysctl`, and `wg` plans. |
| `internal/run` | Runs plans, manages disks, and supervises boxes. |
| `internal/driver`, `internal/runtime/cloudhypervisor` | Runtime interface, and Cloud Hypervisor behind it. |
| `internal/box`, `internal/lease` | Image unpacking, ZFS zvols, reseeding, volumes, and choosing address leases. |
| `internal/dns`, `internal/mapping`, `internal/egress` | Per-tenant `cyac dns` resolver (`cydns@`) and its helpers (`cymap@`, `cyegress@`). |
| `internal/proxy`, `internal/token`, `internal/localca` | HTTPS reverse proxy, SQLite token store, and local CA. |
| `internal/server`, `internal/api`, `internal/client`, `internal/credential` | Daemon Unix socket API, the boxes' MCP servers, client, and credentials. |
| `internal/decision` | Asks a decision model about an access request. |
| `internal/agent`, `cmd/cyac-init` | Static VM PID 1, initramfs builder, and vsock exec/proxy agent. |
| `cmd/cyac`, `cmd/cyac-inject`, `cmd/cyac-wg` | Main CLI/daemon/proxy binary, and what a service's units can run: a header-injecting proxy and WireGuard setup. |
| `flake.nix`, `nix/` | Nix packages (`cyac`, `guest-kernel`) and NixOS module. |

## Versions

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) in [VERSION](VERSION). See [Installation, NixOS, and Project Status](docs/installation.md) for release steps and what has been tested.
