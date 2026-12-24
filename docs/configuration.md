# Configuration and Lifecycle

`cyac` stores its configuration as INI files under `/var/lib/cyac/conf/<tenant>`. Each file is named `<name>.<kind>` and defines one object. To keep them elsewhere, such as `/etc/cyac`, set `CYAC_CONF` for the CLI and the daemon, and for `cyac-generator` with `ManagerEnvironment=CYAC_CONF=/etc/cyac` in a drop-in under `/etc/systemd/system.conf.d/`. The generator passes it to the units it writes. On NixOS, set `services.cyac.confDir`.

## Object Kinds

| Kind | Section | Description |
| :--- | :--- | :--- |
| `cybox` | `[Box]` | A VM or container with a persistent disk on one network. |
| `cynetwork` | `[Network]` | An IPv4 `/24` bridge in `10.42.0.0/16`, and the routes that say what its boxes reach. |
| `cyservice` | `[Service]` | Where a route leads: systemd units in a network namespace, or the exit through the host. |

### Example

```ini
# /var/lib/cyac/conf/default/dev.cynetwork
[Network]
Route=default service:direct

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
- Names must be unique per kind within a tenant.
- `Network=` and `Route=` reference objects in the same tenant.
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
| `cybox` | `[Box]` | `Image=` (required until a disk exists), `Root=` (`keep` or `replace`; defaults to image label `cyac.nullvoid.space/root`, else `replace`), `Exec=` (replaces image `ENTRYPOINT`+`CMD`), `Env=KEY=VALUE` (repeatable), `WorkingDirectory=`, `User=`, `CPU=` (**1**–**256**, default **1**), `Memory=` (default **1G**), `DiskSize=` (default **50G**), `Runtime=` (`cloud-hypervisor`, `runc`, or `runsc`, default **cloud-hypervisor**), `Network=` (required), `Autostart=` (`yes`/`true`/`1` or `no`/`false`/`0`, default **false**), `MemoryMin=` (lower bound for VM memory ballooning; default `min(Memory, max(256M, Memory/4))`, set equal to `Memory=` to disable active inflation), `Volume=/path` (repeatable; stored on the data disk with image `VOLUME` entries), `DataSize=` (default: box `DiskSize=`) |
| `cynetwork` | `[Network]` | `Route=<name>\|default service:<service>` (repeatable), `Egress=` (`audit` or `enforce`, default **audit**, needs a `Route=`; see [Egress Audit](networking-and-services.md#egress-audit)) |
| `cyservice` | `[Service]` | `Unit=<unit>.service` (repeatable, required unless `direct`), `Exit=<interface>` (forwards packets instead of accepting connections), `DNS=` (an exit's IPv4 resolver; defaults to **1.1.1.1** and **1.0.0.1**), `Route=` (as in `cynetwork`), `Kind=direct`, `Uplink=<host interface>` (`direct` only) |

- `Image=` accepts a registry reference or an absolute path to an uncompressed `docker save` tarball.
- `Memory=`, `MemoryMin=`, `DiskSize=`, and `DataSize=` accept `G` (GiB), `M` (MiB), or bare MiB integers.
- `CYAC_RUNTIME` overrides the default runtime.
- [Networking, DNS, and Services](networking-and-services.md) explains routes and services.

## Systemd Units and Plans

`cyac-generator` runs at boot and on `systemctl daemon-reload`. It generates:

| Unit | For | Does |
| :--- | :--- | :--- |
| `cybox@<box>` | each box | Runs the box. |
| `cynetwork@<network>` | each network | Creates the bridge. |
| `cyrouter@<tenant>` | each tenant with a route or a service with `Unit=` | Creates the router. |
| `cydns@<tenant>`, `cymap@<tenant>`, `cyegress@<tenant>` | the same tenants | Run the resolver and its helpers. |
| `cyns@<service>` | each service with `Unit=` | Creates the service's network namespace. |
| `cyattach@<service>` | each service with `Unit=` | Adds the routes to the service while its units run. |
| `<unit>.d/50-cyac.conf` | each `Unit=` | Puts the unit in the service's namespace. |

- `multi-user.target` pulls in `cyac.target`, which starts every box with `Autostart=yes`.
- A box starts its network, a network its tenant's router and the services its routes lead to, and a service those of its own routes. Boxes don't wait for services.
- Stopping `cyac.target` stops all of these.
- Restarting a network or router leaves boxes and services running. When it starts again, it reattaches their ports and links.
- After changing a `Route=`, run `systemctl daemon-reload` and `systemctl restart cyrouter@<tenant>`. After adding the first route to a network or removing the last, also restart its boxes. Before you remove a tenant's last route and service, run `systemctl stop cyrouter@<tenant>`: after `daemon-reload`, the unit no longer exists.
- Networks and routers stay active (`Type=oneshot`, `RemainAfterExit=yes`) until stopped explicitly or via `cyac.target`.
- An invalid file or broken reference still generates a unit of its kind, such as `cyservice@<name>`, that runs `cyac-generator -check <kind> <name>` and fails with the error. `cyac.target` starts these units, so `systemctl --failed` lists them, and `systemctl status <unit>` shows the error.

`cybox@`, `cynetwork@`, `cyrouter@`, `cyns@` and `cyattach@` invoke `cyac run start|stop <kind> <name>`. On start, `cyac` renders up and down commands (`ip`, `nft`, and `sysctl`). It writes the down commands to `/run/cyac-run` before running any command. Stopping runs the recorded down commands even if the config file changed. Boxes run in the foreground (`Type=simple`) with cleanup in `ExecStopPost=`.

## Leases

Config files contain no IP addresses. On start, `cyac` assigns each object sticky numeric leases under `/var/lib/cyac/leases/<pool>/<number>`.

- Pool caps: **254** networks, **128** `direct` services, **128** other services, and **252** boxes (`.3`–`.254`) per network.
- Objects retain their leased numbers across restarts and reboots.
- A running object holds its leases even if its config file changes or is removed. A tenant's networks and services hold theirs until its router stops.
- Once an object is absent from the conf directory and stopped, its leases return to the pool.
- New objects receive an unused number first, or the least recently freed number.

## Box States

`cyac run start` supervises each box and reports state transitions to the daemon. It also serves current state on a socket in `/run/cyac-run` for daemon restarts. `cyac run stop` reports `stopping: cleaning up` and `stopped`. Only root processes (`uid == 0`) may report states.

- **Primary states**: `stopped`, `starting`, `running`, `stopping`.
- **Detail states**: `seeding`, `reseeding`, `resizing`, `filling volumes`, `booting`, `shutting down`, `cleaning up`.
- A failed box keeps its error until its next start or a daemon restart.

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
