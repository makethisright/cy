# Configuration and Lifecycle

`cradle daemon` keeps its configuration in a SQLite database, `/var/lib/cradle/state.db`. The `cradle` CLI changes it through the daemon's API. The daemon checks a change, saves it, and updates the systemd units before the command returns. [The state spec](specs/state.md) has the design.

## Object Kinds

| Kind | Commands | Description |
| :--- | :--- | :--- |
| `box` | `cradle new`, `set`, `show`, `rm`, `ls` | A VM with a persistent disk on one network. |
| `network` | `cradle network new`, `set`, `show`, `rm`, `ls` | An IPv4 `/24` bridge in `10.44.0.0/16`, and the routes that say what its boxes reach. |
| `service` | `cradle service new`, `set`, `show`, `rm`, `ls`, `restart` | Where a route leads: a prefab or systemd units in a network namespace, or the exit through the host. |

### Example

```sh
cradle network new dev
cradle attach dev direct
cradle new web --network dev --cpu 2 --memory 4G --disk 25G --autostart
cradle start web
```

`cradle show web` prints the settings, one `Key=Value` per line:

```ini
Network=dev
CPU=2
Memory=4G
DiskSize=25G
Autostart=yes
Image=ghcr.io/makethisright/cybuntu:latest
```

## Changing Objects

- `set` changes the settings whose flags are given. An empty value removes a setting. A repeatable flag replaces the whole list.
- A change that is invalid, or that makes another object invalid, is refused and saves nothing. For example, a network that has a box can't be removed.
- `attach` and `detach` change the routes of a network or a service. Running boxes and open connections continue, except when an exit is added to or removed from the tenant's router, or a network loses its last route. See [Routes](networking-and-services.md#routes).
- A running box gets its new settings when it restarts. The command lists the boxes that need `cradle restart`.

## Tenants and Naming

A tenant has its own boxes, networks and services. `default` always exists. `cradle tenant new|ls|rm` manages the others.

- Tenant names and object names must match `^[a-z][a-z0-9-]{0,30}$`.
- Names must be unique per kind within a tenant.
- `Network=` and `Route=` reference objects in the same tenant.
- Host identifiers use `<name>.<tenant>`, or `<name>` in `default`.
- Systemd units (`cradle-box@web.acme`), namespaces, nftables tables, disks, leases, CLI arguments, and hostnames (`pi.web.acme.<root domain>`) use this identifier.
- Inside a box, the hostname is `<name>`.
- Address pools are shared across all tenants (**254** networks total).

### CLI Tenant Context

`cradle` resolves bare box names against an active tenant context:

1. `$CRADLE_TENANT`, if set.
2. `$XDG_CONFIG_HOME/cradle/tenant` (default `~/.config/cradle/tenant`), set via `cradle context <tenant>`.
3. `default`.

With context `acme`, `cradle exec web` targets `web.acme`, and `web.default` targets the default tenant's `web`. Run `cradle context` to print the active tenant. `cradle ls` and `routes` list the context's boxes; `--tenant <tenant>` lists another tenant's and `-A` (`--all-tenants`) every tenant's, with a `TENANT` column in `ls`. Invalid or unreadable context files cause CLI commands to fail instead of falling back to `default`. Host unit commands ignore context.

## Configuration Keys

`cradle help new`, `cradle help network new` and `cradle help service new` list the flag for each key.

| Kind | Keys |
| :--- | :--- |
| `box` | `Image=` (set to `ghcr.io/makethisright/cybuntu:latest` if `cradle new` gives none, unless a removed box of that name left its disk), `Root=` (`keep` or `replace`; defaults to image label `cyac.nullvoid.space/root`, else `replace`), `Exec=` (replaces image `ENTRYPOINT`+`CMD`), `Env=KEY=VALUE` (repeatable), `WorkingDirectory=`, `User=`, `CPU=` (**1**–**256**, default **1**), `Memory=` (default **1G**), `DiskSize=` (default **50G**), `Network=` (required), `Autostart=` (`yes`/`true`/`1` or `no`/`false`/`0`, default **false**), `MemoryMin=` (lower bound for VM memory ballooning; default `min(Memory, max(256M, Memory/4))`, set equal to `Memory=` to disable active inflation), `Volume=/path` (repeatable; stored on the data disk with image `VOLUME` entries), `DataSize=` (default: box `DiskSize=`) |
| `network` | `Route=<name>\|default service:<service>` (repeatable), `Egress=` (`audit` or `enforce`, default **audit**, needs a `Route=`; see [Egress Audit](networking-and-services.md#egress-audit)) |
| `service` | `Type=` (a prefab: [`inject`](networking-and-services.md#inject), with `Upstream=`, `ValueFile=`, `Header=` and `Scheme=`), `Unit=<unit>.service` (repeatable, required without `Type=` unless `direct`), `Exit=<interface>` (forwards packets instead of accepting connections), `DNS=` (an exit's IPv4 resolver; defaults to **1.1.1.1** and **1.0.0.1**), `Route=` (as in `network`), `Kind=direct`, `Uplink=<host interface>` (`direct` only) |

- `Image=` accepts a registry reference or an absolute path to an uncompressed `docker save` tarball.
- `Memory=`, `MemoryMin=`, `DiskSize=`, and `DataSize=` accept `G` (GiB), `M` (MiB), or bare MiB integers. `Memory=` must be at least `128M`.
- [Networking, DNS, and Services](networking-and-services.md) explains routes and services.

## Systemd Units and Plans

The daemon writes these units to `/run/systemd/system` when it starts and after each change:

| Unit | For | Does |
| :--- | :--- | :--- |
| `cradle-box@<box>` | each box | Runs the box. |
| `cradle-network@<network>` | each network | Creates the bridge. |
| `cradle-router@<tenant>` | each tenant with a route or a service other than `direct` | Creates the router. |
| `cradle-dns@<tenant>`, `cradle-map@<tenant>`, `cradle-egress@<tenant>` | the same tenants | Run the resolver and its helpers. |
| `cradle-netns@<service>` | each service other than `direct` | Creates the service's network namespace. |
| `cradle-attach@<service>` | the same services | Adds the routes to the service while its units run. |
| `cradle-service@<service>` | each service with `Type=` | Runs the prefab. |
| `<unit>.d/50-cradle.conf` | each `Unit=` and `cradle-service@<service>` | Puts the unit in the service's namespace. |

- After a boot, the daemon starts `cradle.target`, which starts every box with `Autostart=yes`.
- A box starts its network, a network its tenant's router and the services its routes lead to, and a service those of its own routes. Boxes don't wait for services.
- Stopping `cradle.target` stops all of these.
- Restarting a network or router leaves boxes and services running. When it starts again, it reattaches their ports and links.
- Removing an object stops its units.
- Networks and routers stay active (`Type=oneshot`, `RemainAfterExit=yes`) until stopped explicitly or via `cradle.target`.
- A saved object can become invalid if a newer `cradle` checks more. It still has a unit of its kind, such as `cradle-service@<name>`, that fails with the error. `cradle.target` starts these units, so `systemctl --failed` lists them. `cradle ls`, `cradle network ls` and `cradle service ls` also print the error.

`cradle-box@`, `cradle-network@`, `cradle-router@`, `cradle-netns@` and `cradle-attach@` invoke `cradle run start|stop <kind> <name>`. On start, `cradle` asks the daemon for the configuration, and renders up and down commands (`ip`, `nft`, and `sysctl`). It writes the down commands to `/run/cradle-run` before running any command. Stopping runs the recorded down commands even if the configuration changed or the daemon doesn't run. Boxes run in the foreground (`Type=simple`) with cleanup in `ExecStopPost=`. With `KillMode=mixed`, only `cradle` gets the `SIGTERM` of a stop, and shuts the VM down. A stop while `cradle` still prepares the box's disks cancels a download, an unpack or a copy to a volume, and the next start repeats it. A check or resize of a filesystem isn't cancelled, because that can damage it.

## Leases

Settings contain no IP addresses. The daemon assigns each object sticky numeric leases when it is created.

- Pool caps: **254** networks, **128** `direct` services, **128** other services, and **252** boxes (`.3`–`.254`) per network.
- Objects retain their leased numbers across restarts and reboots.
- A running object holds its leases even if it changes or is removed. A tenant's networks and services hold theirs until its router stops.
- Once an object is removed and stopped, its leases return to the pool.
- New objects receive an unused number first, or the least recently freed number.

## Box States

`cradle run start` supervises each box and reports state transitions to the daemon. It also serves current state on a socket in `/run/cradle-run` for daemon restarts. `cradle run stop` reports `stopping: cleaning up` and `stopped`. Only root processes (`uid == 0`) may report states.

- **Primary states**: `stopped`, `starting`, `running`, `stopping`.
- **Detail states**: `seeding`, `reseeding`, `resizing`, `filling volumes`, `booting`, `shutting down`, `cleaning up`.
- A failed box keeps its error until its next start or a daemon restart.

## Resizing and Removing Boxes

For non-default tenants, pass `<name>.<tenant>` as `<name>`.

To resize a box:

1. Run `cradle set <name>` with `--disk`, `--data-disk`, `--memory` or `--cpu`.
2. Run `cradle restart <name>`.

To remove a box, run `cradle rm <name>`. This stops the box, stops serving its ports, and removes its settings. Its disks, credentials and the grants for all of it stay, and a new box of the same name gets them. `cradle rm --purge <name>` destroys them.
