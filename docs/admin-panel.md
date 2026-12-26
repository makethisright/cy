# Admin Panel

The admin panel shows a tenant's endpoints, boxes, networks, services, routes, and problems as a graph. You can manage boxes, their ports, routes, prefab services, secrets and credentials, start, stop, or restart boxes and services, and open a shell in a box. For other tasks, use `cradle`.

The panel is served at `https://<root domain>/__cradle/panel` on the daemon's [`--pages`](proxy-and-auth.md#daemon-and-cli) endpoint. The NixOS module sets `--pages` to the endpoint of `proxy.domain`.

```sh
cradle token create --tenant default --allow admin --note laptop
```

Open the printed login link once in each browser that uses the panel. The token approves no [access requests](networking-and-services.md#access-requests), but whoever has it gets a shell in every box of the tenant and can make their ports public. Don't store it in a box.

- Traffic flows from left to right. A dashed red line marks a missing route or an unserved port. A thick line is a `default` route, and an orange line is a public port.
- Select a node or line to see its settings and highlight everything upstream and downstream of it.
- A running box shows its load, memory and disk use, on the graph and in its details. The box measures them itself, every **10 seconds**. They turn orange at **70%** and red at **90%**. For the load, 100% is one process for each CPU.
- **List** shows the same information as text. Phones open in **List** view by default.
- **Ports** lists the exposed ports with their URLs, and the ports that images declare but that aren't exposed. The details of a box show its ports and the routes of its network.
- The page refreshes the graph every **5 seconds** while visible. Dragged nodes reset their position on reload.
- **Settings**, at the right of the status bar, picks the theme of the panel and dark or light mode. The browser keeps the choice. The host decides [which themes there are](installation.md).

## Actions

| To | Do this |
| :--- | :--- |
| Add a route, or move one to another service | Drag from the square on a network or service to a service, or select the node and click **Add route**. |
| Remove a route | Select the line, network, or service. Then click **Remove** (the bin) next to the name. |
| Make a box | Click **New**, then **Box**. |
| Change or remove a box | Select the box. |
| Start, stop or restart a box | Select the box. |
| Open a shell in a box | Select the box, then click **Shell**. |
| Expose or remove a port | Select the box, or open **Ports**. |
| Restart a service with `Type=` or `Unit=` | Select the service. |
| Make a service with `Type=` | Click **New**, then **Service**. |
| Change or remove a service with `Type=` | Select the service. |
| Add a secret or a credential | Click **New**. |
| Replace or remove a secret | Open **Secrets**. |
| Set, replace or remove a credential | Select the box, or open **Secrets**. |

Right-click a node, a line or the background of the graph for a menu with its actions. The page has these shortcuts:

| Key | Does |
| :--- | :--- |
| `/` | Moves to the search. |
| `f` | Fits the graph into the window. |
| `e`, `r`, `Delete` | Edits the selected node, adds a route from it, or removes it. |
| `t` | Opens a shell in the selected box. |
| ``Ctrl+` `` | Closes the shell. |
| `Shift+F10` | Opens the menu of the focused node. |
| `Esc` | Closes the menu, or clears the selection. |

- These actions match the corresponding `cradle` commands. The daemon logs each action with the acting token or user, without secret values.
- Before changing a route, the dialog shows which boxes are affected. Changing or removing a `default` route requires a second confirmation.
- The dialog also shows whether a change breaks open connections or requires boxes to restart, following the [same rules](networking-and-services.md#routes) as `cradle attach`.
- If a route has changed since you opened the dialog, nothing is saved, and you see the new graph.
- Start, stop, and restart actions run in the background after the request returns. The graph shows the resulting state.

### Boxes

**New box** (**New**, then **Box**) takes the [settings](configuration.md#configuration-keys) of `cradle new`. The network has to exist: make one with `cradle network new`.

- A running box gets changed settings when it restarts.
- If the root disk is from another image than `Image=`, the next start replaces it, unless `Root=` or the image's label is `keep`. See [Reseeding](boxes-and-runtimes.md#reseeding).
- The page never receives the values of `Env=` variables. A variable keeps its value unless you enter a new one.
- Without an image, a new box gets the same default as with `cradle new`.
- `Image=` has to be from a registry. Only `cradle` can use an image file on the host.
- Only a stopped box can be removed. Its disks, credentials and the grants for the whole box stay, unless you choose to destroy them, as with `cradle rm --purge`.
- Whoever has the `admin` grant can run any image, with as many CPUs and as much memory and disk as they enter. The box can use the tenant's [credentials](boxes-and-runtimes.md#credentials). The host downloads the image with root's registry logins, so they can make the host send requests to any address.

### Ports

The panel changes the same [ports](proxy-and-auth.md) as `cradle expose` and `cradle unexpose`.

- **Expose** next to a port that the image declares serves it at the daemon's first endpoint, for those with a grant.
- **+** in the details of a box exposes any other port. **Public** opens it to anyone, without a login.
- A port has the same number, and is public or not, at all of its endpoints. The dialog shows what changes if the box already has a port with that name.
- Removing a port deletes the grants for it at that endpoint. Exposing it again doesn't bring them back.

### Shell

**Shell** runs `bash -l` in a running box as the image's login user, like `cradle exec`. Closing it, switching the tenant or leaving the page ends it.

- The daemon logs who opened a shell in which box, but not what they type.
- An open shell stays open if its grant is removed or expires.

### Services

**New service** (**New**, then **Service**) takes the settings for a [prefab](networking-and-services.md#inject), a new or existing tenant secret, the exit for reaching its upstream, and the networks that can use it. The daemon saves the secret, service, and routes together so the service works right away.

- If the daemon rejects the service, it saves nothing and deletes the new secret.
- For file settings, the panel only accepts a secret, not a host path. Services using a host path, `Unit=`, or `Exit=` are read-only.
- A service can be removed once no route leads to it. Its secrets stay.

### Secrets

The panel manages the same [secrets](networking-and-services.md#secrets) as `cradle secret`.

- The page shows when a secret was set and which services use it, but never its value.
- The panel accepts single-line values. For multi-line values, use `cradle secret set`.
- Replacing a secret restarts the running services that use it.
- Whoever has the `admin` grant can send any secret of the tenant to an upstream of their own. If they shouldn't have a secret, put it into another tenant.

### Credentials

The panel manages the same [credentials](boxes-and-runtimes.md#credentials) as `cradle credential`, for one box or for all boxes of the tenant.

- The details of a box list the credentials that its image declares, and whether each one is set. A box shows them after its first start.
- **Override** sets a credential for one box, which it then gets instead of the one for all boxes.
- **Secrets** lists all credentials of the tenant, and which boxes use them. The page never shows their values.
- A value can have several lines. The page adds a line break at the end of such a value if there is none.
- The credentials of a box that can't be used, or that was removed without destroying its disks, are listed, but can't be changed.

## Problems

The panel reports these problems:

- an object that can't be used;
- a box that failed or doesn't respond;
- a stopped or failed unit for a service with an incoming route;
- a service with `Type=` missing a route to a host it connects to;
- a port exposed at an endpoint the daemon doesn't have.

The page shows the names of `Env=` variables, but not their values.

[The admin panel spec](specs/admin-panel.md) has the design.
