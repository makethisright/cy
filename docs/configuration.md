# Configuration and Lifecycle

`cyac` stores its configuration as INI files under `/var/lib/cyac/conf/<tenant>`. Each file is named `<name>.<kind>` and defines one object. To keep them elsewhere, such as `/etc/cyac`, set `CYAC_CONF` for the CLI and the daemon, and for `cyac-generator` with `ManagerEnvironment=CYAC_CONF=/etc/cyac` in a drop-in under `/etc/systemd/system.conf.d/`. The generator passes it to the units it writes. On NixOS, set `services.cyac.confDir`.

## Object Kinds

| Kind | Section | Description |
| :--- | :--- | :--- |
| `cybox` | `[Box]` | A VM or container with a persistent disk on one network. |
| `cynetwork` | `[Network]` | An IPv4 `/24` bridge in `10.42.0.0/16` with up to one gateway and any number of services. |
| `cygateway` | `[Gateway]` | A network namespace that routes traffic out via the host (`direct`) or WireGuard (`wireguard`). |
| `cyservice` | `[Service]` | A confined container reachable on attached networks that exits through its own gateway. |

### Example

```ini
# /var/lib/cyac/conf/default/out.cygateway
[Gateway]
Kind=direct

# /var/lib/cyac/conf/default/dev.cynetwork
[Network]
Attach=gateway:out

# /var/lib/cyac/conf/default/web.cybox
[Box]
Image=ghcr.io/boldsoftware/exeuntu
CPU=2
Memory=4G
Network=dev
DiskSize=25G
Autostart=yes
```

## Tenants and Naming

Each subdirectory of `/var/lib/cyac/conf` is a tenant. `cyac` ignores files placed directly in `/var/lib/cyac/conf`. Without extra tenants, objects belong to `/var/lib/cyac/conf/default`.

- Tenant names and object names must match `^[a-z][a-z0-9-]{0,30}$`.
- Names must be unique per kind within a tenant. A `cybox` and a `cyservice` must not share a name in the same tenant.
- `Network=`, `Gateway=`, and `Attach=` reference objects in the same tenant.
- Host identifiers use `<name>.<tenant>`, or `<name>` in `default`.
- Systemd units (`cybox@web.acme`), namespaces, nftables tables, disks, leases, CLI arguments, and hostnames (`pi.web.acme.<root domain>`) use this identifier.
- Inside a box, the hostname is `<name>`.
- Address pools are shared across all tenants (**254** networks total).

### CLI Tenant Context

`cyac` resolves bare box names against an active tenant context:

1. `$CYAC_TENANT`, if set.
2. `$XDG_CONFIG_HOME/cyac/tenant` (default `~/.config/cyac/tenant`), set via `cyac context <tenant>`.
3. `default`.

With context `acme`, `cyac exec web` targets `web.acme`, and `web.default` targets the default tenant's `web`. Run `cyac context` to print the active tenant. `cyac ls` and `routes` list the context's boxes; `--tenant <tenant>` lists another tenant's and `-A` (`--all-tenants`) every tenant's, with a `TENANT` column in `ls`. Invalid or unreadable context files cause CLI commands to fail instead of falling back to `default`. Host unit commands ignore context.

## Configuration Keys

| Kind | Section | Keys |
| :--- | :--- | :--- |
| `cybox`, `cyservice` | `[Box]`, `[Service]` | `Image=` (required until a disk exists), `Root=` (`keep` or `replace`; defaults to image label `cyac.nullvoid.space/root`, else `replace`), `Exec=` (replaces image `ENTRYPOINT`+`CMD`), `Env=KEY=VALUE` (repeatable), `WorkingDirectory=`, `User=`, `CPU=` (**1**–**256**, default **1**), `Memory=` (default **1G**), `DiskSize=` (default **50G**), `Runtime=` (box: `cloud-hypervisor`, `runc`, or `runsc`, default **cloud-hypervisor**; service: `runsc` or `runc`, default **runsc**) |
| `cybox` | `[Box]` | `Network=` (required), `Autostart=` (`yes`/`true`/`1` or `no`/`false`/`0`, default **false**), `MemoryMin=` (lower bound for VM memory ballooning; default `min(Memory, max(256M, Memory/4))`, set equal to `Memory=` to disable active inflation), `Volume=/path` (repeatable; stored on the data disk with image `VOLUME` entries), `DataSize=` (default: box `DiskSize=`) |
| `cyservice` | `[Service]` | `Gateway=` (required), `Secret=NAME:/abs/path` (repeatable; mounted read-only at `/run/secrets/<NAME>`) |
| `cynetwork` | `[Network]` | `Attach=gateway:<name>` (at most **1**), `Attach=service:<name>` (repeatable) |
| `cygateway` | `[Gateway]` | `Kind=` (`direct` or `wireguard`, required), `DNS=` (IP address; defaults to **1.1.1.1** and **1.0.0.1**), `Uplink=<host interface>` (`direct`), `Config=<wg-quick abs path>` (required for `wireguard`) |

- `Image=` accepts a registry reference or an absolute path to an uncompressed `docker save` tarball.
- `Memory=`, `MemoryMin=`, `DiskSize=`, and `DataSize=` accept `G` (GiB), `M` (MiB), or bare MiB integers.
- `CYAC_RUNTIME` overrides the default runtime for boxes only.

## Systemd Units and Plans

`cyac-generator` runs at boot and on `systemctl daemon-reload`. It generates `cygateway@`, `cynetwork@`, `cydns@` (service only), `cyservice@`, `cybox@`, and `cyac.target`.

- `multi-user.target` pulls in `cyac.target`, which starts every box with `Autostart=yes`.
- All four object unit types set `PartOf=cyac.target`.
- `cybox@` sets `Wants=` and `After=` on its network and on every service attached to that network.
- `cyservice@` sets `Wants=` and `After=` on its gateway and on every network that attaches it.
- `cynetwork@` sets `Wants=` and `After=` on its gateway.
- `cygateway@` sets `Wants=cydns@<gateway>.service`; `cydns@` sets `PartOf=` and `After=` on its gateway.
- Restarting a network or gateway leaves its boxes and services running. When the unit starts again, it reattaches their ports and links.
- Networks and gateways stay active (`Type=oneshot`, `RemainAfterExit=yes`) until stopped explicitly or via `cyac.target`.
- Invalid files or broken references still generate a unit that runs `cyac-generator -check <kind> <name>` and fails with the error in `systemctl status`.

Object units invoke `cyac run start|stop <kind> <name>`. `cydns@` invokes `cyac dns <gateway>`. On start, `cyac` renders up and down commands (`ip`, `nft`, `sysctl`, and `wg setconf` for WireGuard). It writes the down commands to `/run/cyac-run` before running any command. Stopping runs the recorded down commands even if the config file changed. Boxes and services run in the foreground (`Type=simple`) with cleanup in `ExecStopPost=`. With `KillMode=mixed`, only `cyac` gets the `SIGTERM` when a box stops, and shuts the box down. A stop while `cyac` still prepares the box's disks cancels a download, an unpack or a copy to a volume, and the next start repeats it. A check or resize of a filesystem isn't cancelled, because that can damage it.

## Leases

Config files contain no IP addresses. On start, `cyac` assigns each object sticky numeric leases under `/var/lib/cyac/leases/<pool>/<number>`.

- Pool caps: **254** networks, **128** gateways, **128** services, and **252** members (`.3`–`.254`, shared by boxes and services) per network.
- Objects retain their leased numbers across restarts and reboots.
- A running object holds its leases even if its config file changes or is removed.
- Once an object is absent from the conf directory and stopped, its leases return to the pool.
- New objects receive an unused number first, or the least recently freed number.

## Workload States

`cyac run start` supervises each box and service and reports state transitions to the daemon. It also serves current state on a socket in `/run/cyac-run` for daemon restarts. `cyac run stop` reports `stopping: cleaning up` and `stopped`. Only root processes (`uid == 0`) may report states.

- **Primary states**: `stopped`, `starting`, `running`, `stopping`.
- **Detail states**: `seeding`, `reseeding`, `resizing`, `filling volumes`, `booting`, `shutting down`, `cleaning up`.
- A failed workload keeps its error until its next start or a daemon restart.

## Resizing and Removing Boxes

For non-default tenants, pass `<name>.<tenant>` as `<name>`.

To resize a box:

1. Increase `DiskSize=`, `DataSize=`, `Memory=`, or `CPU=` in the `.cybox` file.
2. Run `cyac stop <name>`.
3. Run `cyac start <name>`.

To remove a box:

1. Run `cyac unexpose <name>` if the box has exposed ports.
2. Run `cyac stop <name>`.
3. Delete the `.cybox` file.
4. Run `systemctl daemon-reload`.
5. Destroy the box's dataset, with its disks and files, with `zfs destroy -r $CYAC_ZFS/boxes/<name>`.
