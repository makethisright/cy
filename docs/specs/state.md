# State and Units in the Daemon

Status: **implemented**. [Configuration and Lifecycle](../configuration.md) explains how to use it.

`cradle daemon` owns the configuration, the leases, the exposed ports and the generated systemd units. It keeps them in a SQLite database, and the `cradle` CLI changes them through its API.

## Goals

- One process writes the state and the `cradle-*` units.
- A change is checked before it is saved, and applied when the command returns.
- The CLI covers what needed an editor: create and remove boxes, set the image, CPU, memory and disk sizes, and attach and detach services.
- Boxes, networks and services keep running while the daemon restarts or upgrades.

Not in v1: applying a directory of files, per-tenant limits, a history of changes, moving `tokens.db` or the credential files into the database.

## State

`/var/lib/cradle/state.db` (root, mode **0600**) has these tables:

| Table | Contains |
| :--- | :--- |
| `tenants` | Every tenant. `default` always exists. |
| `objects` | Each box, network and service, by kind and full name. |
| `settings` | The keys and values of each object, in order. |
| `leases` | The number that each object has in each pool, and when a free number was freed. |
| `exposed_ports` | The ports that `cradle expose` serves. |

[Access requests](access-requests.md#state), grants and tokens are in databases of their own, which their plugins open.

`settings` contains keys such as `Image` and `Route`. Package `conf` parses and checks them, so there is one definition of a valid object. A typed column for each key would be a second one.

Only the daemon opens the database. It has one connection, and each change is one transaction.

Records of running objects stay in `/run/cradle-run`. They describe kernel objects, which are gone after a reboot, and stopping an object must work while the daemon is down.

## Units

The daemon writes the units to `/run/systemd/system`:

- at start, before it reports that it is ready;
- after each change.

It compares the units on disk with the ones it needs. It stops the units that are no longer needed, and replaces those that differ. Then it runs `systemctl daemon-reload`, always at start, and after a change only if a file differed. A generated unit is recognized by its file name, so the daemon needs no record of what it wrote.

Once after each boot, the daemon starts `cradle.target`, which starts every box with `Autostart=yes`. The file `/run/cradle-run/target-started` records that it did. After any other restart it leaves the target alone, so a box that was stopped by hand stays stopped.

If the daemon can't write or load the units at start, it logs the error and still serves the API. The next change tries again.

The units that run `cradle run start` have `Wants=` and `After=cradle.service`. The command asks the daemon for the configuration and the leases (`GET /v1/units/{kind}/{name}`). If the daemon doesn't answer, it retries for **30 seconds**. `cradle run stop` doesn't need the daemon.

An object that can't be used has a unit that fails with the reason. `cradle ls`, `cradle network ls` and `cradle service ls` print the reason too.

## Changes

A change goes through these steps:

1. Apply it to the objects in a transaction.
2. Check every object. If the change is invalid, or makes another object invalid, refuse it and save nothing. An example is removing a network that has a box. Objects that were already invalid don't block other changes.
3. Save it.
4. Stop units that are gone, write the others, and reload systemd.
5. Write the resolvers' zones, and update the running routers and services.

If step 4 or 5 fails, the change stays saved. The command prints the error and the daemon logs it. The next change, or a restart of the daemon, writes the units again. The next change also updates the routers and services that this one failed to update. After a restart of the daemon, run `systemctl restart cradle-router@<tenant>` instead.

### Running routers

| Change | What the daemon does |
| :--- | :--- |
| Routes, including the first and the last route of a network, and services without `Exit=` | `systemctl reload cradle-router@<tenant>`. Connections stay open, except those of a network that lost its last route. |
| An exit is added or removed, or the `DNS=` or `Uplink=` of `direct` changes | `systemctl restart cradle-router@<tenant>`. Connections through the router break. |
| `Unit=` or `Exit=` of a service, or `Type=` instead of `Unit=` | Also `systemctl restart cradle-netns@<service>`, which restarts its units. |
| Another setting of a service with `Type=` | Only `systemctl restart cradle-service@<service>`. |
| The first route to a service | Also starts `cradle-attach@<service>`, which starts its units. |

`direct` is an exit of the router only while a route leads to it. Its first and last route therefore restart the router.

A reload replaces the router's rules in one nftables transaction. It keeps the map from virtual IPs to real addresses, because the resolver has those answers cached.

Detaching a name stops new connections to it. Connections that are already open stay open.

### Running boxes

A box reads its settings, and whether its network has routes and `Egress=enforce`, when it starts. The daemon doesn't restart boxes. The command lists the running boxes that need a restart for the change.

## CLI

Names follow the [tenant context](../configuration.md#cli-tenant-context).

```sh
cradle network new dev
cradle attach dev direct                          # Route=default service:direct
cradle new web --image ghcr.io/makethisright/cybuntu:latest --cpu 2 --memory 4G --disk 25G --autostart
cradle start web

cradle set web --image ghcr.io/me/web:2           # the image
cradle set web --memory 8G --disk 50G             # the quotas
cradle restart web

cradle service new nanogpt --unit nanogpt.service
cradle attach dev nanogpt                         # nanogpt.cyac.internal
cradle service new mullvad --unit mullvad.service --exit wg0 --dns 10.64.0.1
cradle attach dev mullvad github.com gitlab.com   # only these names
cradle attach service:mullvad direct              # the tunnel's own way out
cradle detach dev mullvad gitlab.com
cradle detach dev mullvad                         # all of its routes

cradle show web                                   # the settings, as Key=Value
cradle rm web                                     # keeps the disks
cradle rm web --purge                             # and destroys them
```

| Command | Does |
| :--- | :--- |
| `cradle new <box>` | Creates a box. Without `--network`, uses the tenant's only network. `--start` also starts it. |
| `cradle set <box>` | Changes the settings whose flags are given. An empty value removes the setting. A repeatable flag replaces the whole list. |
| `cradle show <box>` | Prints the settings. |
| `cradle rm <box>` | Stops the box, and removes its settings and exposed ports. `--purge` also removes its disks, credentials and grants. The settings go last, so a removal that fails can be repeated. |
| `cradle restart <box>` | Stops and starts a box. |
| `cradle network ls\|new\|set\|show\|rm` | The same for networks. `set --egress audit\|enforce`. |
| `cradle service ls\|new\|set\|show\|rm\|restart` | The same for services. `restart` restarts what the service runs. |
| `cradle attach <client> <service> [<name>...]` | Routes names to a service. `<client>` is a network, or `service:<name>`. Without names, an exit becomes the `default` route, and any other service gets `<service>.cyac.internal`. |
| `cradle detach <client> <service> [<name>...]` | Removes these routes, or all routes from the client to the service. |
| `cradle tenant ls\|new\|rm` | Tenants. A tenant that still has objects, grants or credentials can't be removed. |

`attach` replaces a route of the same name, because a client has one route per name. It must not replace the `default` route unless `--replace` is given: this would move all other traffic to another exit.

`Egress=enforce` needs a route. Before the last route of such a network can be detached, `Egress=` must be cleared with `cradle network set <network> --egress ''`.

## Security

- The API socket gives access to root, and members of the daemon's `--group`. A member can create boxes and run commands in them, which is equivalent to root.
- A `Unit=` can be any systemd service, and the unit's content is still a file that only root can write.
- A service with `Type=` can read any file on the host that its settings contain, and send it to its upstream. This gives a member of `--group` nothing new.
- An imported box can't add a service or a route. It can only refer to a network that exists.

## Acceptance tests

1. After a restart of the daemon, each box has the address it had, and running boxes are not restarted.
2. After a reboot, boxes with `Autostart=yes` run. After a restart of the daemon, a box that was stopped stays stopped.
3. Removing a network that has a box fails and changes nothing.
4. An open connection through an exit survives `cradle attach` and `cradle detach` of another name.
5. A name that was attached resolves and works from a running box without a restart.
6. Removing a service stops its units before they lose their namespace.
7. `systemctl stop cradle-box@<box>` cleans up while the daemon is down.
