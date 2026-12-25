# Configuration and Lifecycle

`cyac daemon` keeps its configuration in a SQLite database, `/var/lib/cyac/state.db`. The `cyac` CLI changes it through the daemon's API. The daemon checks a change, saves it, and updates the systemd units before the command returns. [The state spec](specs/state.md) has the design.

## Object Kinds

| Kind | Commands | Description |
| :--- | :--- | :--- |
| `cybox` | `cyac new`, `set`, `show`, `rm`, `ls` | A VM with a persistent disk on one network. |
| `cynetwork` | `cyac network new`, `set`, `show`, `rm`, `ls` | An IPv4 `/24` bridge in `10.42.0.0/16`, and the routes that say what its boxes reach. |
| `cyservice` | `cyac service new`, `set`, `show`, `rm`, `ls` | Where a route leads: systemd units in a network namespace, or the exit through the host. |

### Example

```sh
cyac network new dev
cyac attach dev direct
cyac new web --network dev --image ghcr.io/boldsoftware/exeuntu \
  --cpu 2 --memory 4G --disk 25G --autostart
cyac start web
```

`cyac show web` prints the settings, one `Key=Value` per line:

```ini
Image=ghcr.io/boldsoftware/exeuntu
CPU=2
Memory=4G
DiskSize=25G
Network=dev
Autostart=yes
```

## Changing Objects

- `set` changes the settings whose flags are given. An empty value removes a setting. A repeatable flag replaces the whole list.
- A change that is invalid, or that makes another object invalid, is refused and saves nothing. For example, a network that has a box can't be removed.
- `attach` and `detach` change the routes of a network or a service. Running boxes and open connections continue, except when an exit is added to or removed from the tenant's router. See [Routes](networking-and-services.md#routes).
- A running box gets its new settings when it restarts. The command lists the boxes that need `cyac restart`.

## Tenants and Naming

A tenant has its own boxes, networks and services. `default` always exists. `cyac tenant new|ls|rm` manages the others.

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

`cyac help new`, `cyac help network new` and `cyac help service new` list the flag for each key.

| Kind | Keys |
| :--- | :--- |
| `cybox` | `Image=` (required until a disk exists), `Root=` (`keep` or `replace`; defaults to image label `cyac.nullvoid.space/root`, else `replace`), `Exec=` (replaces image `ENTRYPOINT`+`CMD`), `Env=KEY=VALUE` (repeatable), `WorkingDirectory=`, `User=`, `CPU=` (**1**–**256**, default **1**), `Memory=` (default **1G**), `DiskSize=` (default **50G**), `Network=` (required), `Autostart=` (`yes`/`true`/`1` or `no`/`false`/`0`, default **false**), `MemoryMin=` (lower bound for VM memory ballooning; default `min(Memory, max(256M, Memory/4))`, set equal to `Memory=` to disable active inflation), `Volume=/path` (repeatable; stored on the data disk with image `VOLUME` entries), `DataSize=` (default: box `DiskSize=`) |
| `cynetwork` | `Route=<name>\|default service:<service>` (repeatable), `Egress=` (`audit` or `enforce`, default **audit**, needs a `Route=`; see [Egress Audit](networking-and-services.md#egress-audit)) |
| `cyservice` | `Unit=<unit>.service` (repeatable, required unless `direct`), `Exit=<interface>` (forwards packets instead of accepting connections), `DNS=` (an exit's IPv4 resolver; defaults to **1.1.1.1** and **1.0.0.1**), `Route=` (as in `cynetwork`), `Kind=direct`, `Uplink=<host interface>` (`direct` only) |

- `Image=` accepts a registry reference or an absolute path to an uncompressed `docker save` tarball.
- `Memory=`, `MemoryMin=`, `DiskSize=`, and `DataSize=` accept `G` (GiB), `M` (MiB), or bare MiB integers.
- [Networking, DNS, and Services](networking-and-services.md) explains routes and services.

## Systemd Units and Plans

The daemon writes these units to `/run/systemd/system` when it starts and after each change:

| Unit | For | Does |
| :--- | :--- | :--- |
| `cybox@<box>` | each box | Runs the box. |
| `cynetwork@<network>` | each network | Creates the bridge. |
| `cyrouter@<tenant>` | each tenant with a route or a service with `Unit=` | Creates the router. |
| `cydns@<tenant>`, `cymap@<tenant>`, `cyegress@<tenant>` | the same tenants | Run the resolver and its helpers. |
| `cyns@<service>` | each service with `Unit=` | Creates the service's network namespace. |
| `cyattach@<service>` | each service with `Unit=` | Adds the routes to the service while its units run. |
| `<unit>.d/50-cyac.conf` | each `Unit=` | Puts the unit in the service's namespace. |

- After a boot, the daemon starts `cyac.target`, which starts every box with `Autostart=yes`.
- A box starts its network, a network its tenant's router and the services its routes lead to, and a service those of its own routes. Boxes don't wait for services.
- Stopping `cyac.target` stops all of these.
- Restarting a network or router leaves boxes and services running. When it starts again, it reattaches their ports and links.
- Removing an object stops its units.
- Networks and routers stay active (`Type=oneshot`, `RemainAfterExit=yes`) until stopped explicitly or via `cyac.target`.
- An imported object can be invalid. It still has a unit of its kind, such as `cyservice@<name>`, that fails with the error. `cyac.target` starts these units, so `systemctl --failed` lists them. `cyac ls`, `cyac network ls` and `cyac service ls` also print the error.

`cybox@`, `cynetwork@`, `cyrouter@`, `cyns@` and `cyattach@` invoke `cyac run start|stop <kind> <name>`. On start, `cyac` asks the daemon for the configuration, and renders up and down commands (`ip`, `nft`, and `sysctl`). It writes the down commands to `/run/cyac-run` before running any command. Stopping runs the recorded down commands even if the configuration changed or the daemon doesn't run. Boxes run in the foreground (`Type=simple`) with cleanup in `ExecStopPost=`.

## Leases

Settings contain no IP addresses. The daemon assigns each object sticky numeric leases when it is created.

- Pool caps: **254** networks, **128** `direct` services, **128** other services, and **252** boxes (`.3`–`.254`) per network.
- Objects retain their leased numbers across restarts and reboots.
- A running object holds its leases even if it changes or is removed. A tenant's networks and services hold theirs until its router stops.
- Once an object is removed and stopped, its leases return to the pool.
- New objects receive an unused number first, or the least recently freed number.

## Box States

`cyac run start` supervises each box and reports state transitions to the daemon. It also serves current state on a socket in `/run/cyac-run` for daemon restarts. `cyac run stop` reports `stopping: cleaning up` and `stopped`. Only root processes (`uid == 0`) may report states.

- **Primary states**: `stopped`, `starting`, `running`, `stopping`.
- **Detail states**: `seeding`, `reseeding`, `resizing`, `filling volumes`, `booting`, `shutting down`, `cleaning up`.
- A failed box keeps its error until its next start or a daemon restart.

## Resizing and Removing Boxes

For non-default tenants, pass `<name>.<tenant>` as `<name>`.

To resize a box:

1. Run `cyac set <name>` with `--disk`, `--data-disk`, `--memory` or `--cpu`.
2. Run `cyac restart <name>`.

To remove a box, run `cyac rm <name>`. This stops the box, stops serving its ports, and removes its settings. Its disks, credentials and tokens stay, and a new box of the same name gets them. `cyac rm --purge <name>` destroys them.

## Upgrading from Configuration Files

Before the database, objects were INI files under `/var/lib/cyac/conf/<tenant>`, which `cyac-generator` read.

- On its first start, the daemon imports the files, the leases and the exposed ports. Set `CYAC_CONF` for the daemon if the files are elsewhere. On NixOS, that is `services.cyac.confDir`.
- Running boxes, networks and services keep running, and keep their addresses.
- A file that the daemon can't parse stops the import. The daemon then exits with the reason. Correct the file and start the daemon again.
- The files are never read again after the import. You can delete `conf`, `leases` and `routes` in `/var/lib/cyac`.
- If you installed `cyac` without the NixOS module, delete `cyac-generator` from systemd's generator directory. Set `Type=notify` in `cyac.service`, and enable that service so that it starts at boot.
