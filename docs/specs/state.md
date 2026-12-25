# State and Units in the Daemon

Status: **implemented**. [Configuration and Lifecycle](../configuration.md) explains how to use it.

`cyac daemon` owns the configuration, the leases, the exposed ports and the generated systemd units. It keeps them in a SQLite database, and the `cyac` CLI changes them through its API. This replaces the files in `/var/lib/cyac/conf`, the directories `leases` and `routes`, and `cyac-generator`.

## Goals

- One process writes the state and the `cy*` units.
- A change is checked before it is saved, and applied when the command returns.
- The CLI covers what needed an editor: create and remove boxes, set the image, CPU, memory and disk sizes, and attach and detach services.
- Boxes, networks and services keep running while the daemon restarts or upgrades.

Not in v1: applying a directory of files, per-tenant limits, a history of changes, moving `tokens.db` or the credential files into the database.

## State

`/var/lib/cyac/state.db` (root, mode **0600**) has these tables:

| Table | Contains |
| :--- | :--- |
| `tenants` | Every tenant. `default` always exists. |
| `objects` | Each box, network and service, by kind and full name. |
| `settings` | The keys and values of each object, in order. |
| `leases` | The number that each object has in each pool, and when a free number was freed. |
| `exposed_ports` | The ports that `cyac expose` serves. |

Version 2 adds the tables of [access requests](access-requests.md#state).

`settings` contains the same keys as the files did, such as `Image` and `Route`. Package `conf` still parses and checks them, so there is one definition of a valid object. A typed column for each key would be a second one.

Only the daemon opens the database. It has one connection, and each change is one transaction.

Records of running objects stay in `/run/cyac-run`. They describe kernel objects, which are gone after a reboot, and stopping an object must work while the daemon is down.

## Units

The daemon writes the units to `/run/systemd/system`:

- at start, before it reports that it is ready;
- after each change.

It compares the units on disk with the ones it needs. It stops the units that are no longer needed, and replaces those that differ. Then it runs `systemctl daemon-reload`, always at start, and after a change only if a file differed. A generated unit is recognized by its file name, so the daemon needs no record of what it wrote.

Once after each boot, the daemon starts `cyac.target`, which starts every box with `Autostart=yes`. The file `/run/cyac-run/target-started` records that it did. After any other restart it leaves the target alone, so a box that was stopped by hand stays stopped.

If the daemon can't write or load the units at start, it logs the error and still serves the API. The next change tries again.

The units that run `cyac run start` have `Wants=` and `After=cyac.service`. The command asks the daemon for the configuration and the leases (`GET /v1/units/{kind}/{name}`). If the daemon doesn't answer, it retries for **30 seconds**. `cyac run stop` doesn't need the daemon.

An object that can't be used has a unit that fails with the reason, as before. `cyac ls`, `cyac network ls` and `cyac service ls` print the reason too.

## Changes

A change goes through these steps:

1. Apply it to the objects in a transaction.
2. Check every object. If the change is invalid, or makes another object invalid, refuse it and save nothing. An example is removing a network that has a box. Objects that were already invalid don't block other changes.
3. Save it.
4. Stop units that are gone, write the others, and reload systemd.
5. Write the resolvers' zones, and update the running routers and services.

If step 4 or 5 fails, the change stays saved. The command prints the error and the daemon logs it. The next change, or a restart of the daemon, writes the units again.

### Running routers

| Change | What the daemon does |
| :--- | :--- |
| Routes, including the first and the last route of a network, and services without `Exit=` | `systemctl reload cyrouter@<tenant>`. Connections stay open. |
| An exit is added or removed, or the `DNS=` or `Uplink=` of `direct` changes | `systemctl restart cyrouter@<tenant>`. Connections through the router break. |
| `Unit=` or `Exit=` of a service | Also `systemctl restart cyns@<service>`, which restarts its units. |
| The first route to a service | Also starts `cyattach@<service>`, which starts its units. |

`direct` is an exit of the router only while a route leads to it. Its first and last route therefore restart the router.

A reload replaces the router's rules in one nftables transaction. It keeps the map from virtual IPs to real addresses, because the resolver has those answers cached.

Detaching a name stops new connections to it. Connections that are already open stay open.

### Running boxes

A box reads its settings, and whether its network has routes and `Egress=enforce`, when it starts. The daemon doesn't restart boxes. The command lists the running boxes that need a restart for the change.

## CLI

Names follow the [tenant context](../configuration.md#cli-tenant-context), as before.

```sh
cyac network new dev
cyac attach dev direct                          # Route=default service:direct
cyac new web --image ghcr.io/boldsoftware/exeuntu --cpu 2 --memory 4G --disk 25G --autostart
cyac start web

cyac set web --image ghcr.io/me/web:2           # the image
cyac set web --memory 8G --disk 50G             # the quotas
cyac restart web

cyac service new nanogpt --unit nanogpt.service
cyac attach dev nanogpt                         # nanogpt.cyac.internal
cyac service new mullvad --unit mullvad.service --exit wg0 --dns 10.64.0.1
cyac attach dev mullvad github.com gitlab.com   # only these names
cyac attach service:mullvad direct              # the tunnel's own way out
cyac detach dev mullvad gitlab.com
cyac detach dev mullvad                         # all of its routes

cyac show web                                   # the settings, as Key=Value
cyac rm web                                     # keeps the disks
cyac rm web --purge                             # and destroys them
```

| Command | Does |
| :--- | :--- |
| `cyac new <box>` | Creates a box. Without `--network`, uses the tenant's only network. `--start` also starts it. |
| `cyac set <box>` | Changes the settings whose flags are given. An empty value removes the setting. A repeatable flag replaces the whole list. |
| `cyac show <box>` | Prints the settings. |
| `cyac rm <box>` | Stops the box, and removes its settings and exposed ports. `--purge` also removes its disks, credentials and tokens. The settings go last, so a removal that fails can be repeated. |
| `cyac restart <box>` | Stops and starts a box. |
| `cyac network ls\|new\|set\|show\|rm` | The same for networks. `set --egress audit\|enforce`. |
| `cyac service ls\|new\|set\|show\|rm` | The same for services. |
| `cyac attach <client> <service> [<name>...]` | Routes names to a service. `<client>` is a network, or `service:<name>`. Without names, an exit becomes the `default` route, and any other service gets `<service>.cyac.internal`. |
| `cyac detach <client> <service> [<name>...]` | Removes these routes, or all routes from the client to the service. |
| `cyac tenant ls\|new\|rm` | Tenants. A tenant that still has objects, tokens or credentials can't be removed. |

`attach` replaces a route of the same name, because a client has one route per name. It must not replace the `default` route unless `--replace` is given: this would move all other traffic to another exit.

`Egress=enforce` needs a route. Before the last route of such a network can be detached, `Egress=` must be cleared with `cyac network set <network> --egress ''`.

## Upgrading

The first start creates the database and imports `$CYAC_CONF` (default `/var/lib/cyac/conf`), `/var/lib/cyac/leases` and `/var/lib/cyac/routes`. Objects keep their addresses. The old files are not changed, and not read again.

A file that is not valid INI, or whose name or kind is not valid, stops the import: the daemon exits with an error, and tries the whole import again on its next start. Skipping the file could remove a restriction, for example `Uplink=` in a `direct.cyservice`. A file with a wrong value or reference is imported and stays invalid, as before.

Running boxes keep running. Their units have the same names, and the daemon writes them before systemd needs them again.

## Security

- The API socket gives the same access as before: root, and members of the daemon's `--group`. A member can now also create objects. This was already equivalent to root, through `cyac import` and `cyac exec`.
- A `Unit=` can be any systemd service, and the unit's content is still a file that only root can write.
- An imported box can't add a service or a route. It can only refer to a network that exists.

## Acceptance tests

1. After an upgrade, each box has the address it had, and running boxes are not restarted.
2. After a reboot, boxes with `Autostart=yes` run. After a restart of the daemon, a box that was stopped stays stopped.
3. Removing a network that has a box fails and changes nothing.
4. An open connection through an exit survives `cyac attach` and `cyac detach` of another name.
5. A name that was attached resolves and works from a running box without a restart.
6. Removing a service stops its units before they lose their namespace.
7. `systemctl stop cybox@<box>` cleans up while the daemon is down.
