# Admin Panel

A page that shows a tenant's endpoints, boxes, networks and services as a graph, with the routes between them, and what is wrong with them. You can change routes there, make prefab services with their secrets, and start, stop and restart things. For the rest, use `cradle`.

It is at `https://<root domain>/__cradle/panel`, on the endpoint of the daemon's [`--pages`](proxy-and-auth.md#daemon-and-cli). The NixOS module sets that to the endpoint of `proxy.domain`.

```sh
cradle token create --tenant default --allow admin --note laptop
```

Open the printed login link once in each browser that uses the panel. The token opens no hosts and approves no [access requests](networking-and-services.md#access-requests). Don't store it in a box.

- Traffic goes from left to right. A dashed red line is a host that a service needs, but has no route to, or a port that isn't served. A thick line is a `default` route, and an orange one has a public port.
- Select a node or a line to see its settings, and all that it reaches and that reaches it.
- **List** has the same content as text. Phones start with it.
- The page asks for the graph every **5 seconds** while it is visible. A node that you drag goes back on a reload.

## Actions

| To | Do this |
| :--- | :--- |
| Add a route, or move one to another service | Drag from the square of a network or service to a service. Or select it, and then **Add route**. |
| Remove a route | Select its line, network or service, and then **Remove** next to the name. |
| Start, stop or restart a box | Select it. |
| Restart a service with `Type=` or `Unit=` | Select it. |
| Make a service with `Type=` | **New service**. |
| Change or remove a service with `Type=` | Select it. |
| Add, replace or remove a secret | **Secrets**. |

- These do the same as the commands of `cradle`. The daemon logs each with the token or person that did it, and never the value of a secret.
- Before a route changes, the page shows which boxes that affects. Changing or removing a `default` route needs a second confirmation.
- The page also says if a change breaks open connections, or if boxes have to restart to follow it. Those are the [same cases](networking-and-services.md#routes) as for `cradle attach`.
- If a route has changed since you opened the dialog, nothing is saved, and you see the new graph.
- A start, stop or restart goes on after the page has answered. The graph shows how it went.
- The page can't expose ports.

### Services

**New service** asks for the settings of a [prefab](networking-and-services.md#inject), a new secret or one of the tenant's, the exit that the service reaches its upstream through, and the networks that can use it. The daemon saves all of that at once, so the service works without another step.

- If the daemon refuses the service, it saves nothing, and deletes the new secret again.
- For a file, the page only accepts a secret, not a path on the host. A service that uses a path, `Unit=` or `Exit=` is only shown.
- A service can be removed once no route leads to it. Its secrets stay.

### Secrets

These are the same [secrets](networking-and-services.md#secrets) as those of `cradle secret`.

- The page shows when a secret was set and which services use it, but never its value.
- It takes one line. For a value with more, use `cradle secret set`.
- Replacing one restarts the running services that use it.
- Whoever has the `admin` grant can send any secret of the tenant to an upstream of their own. If they shouldn't have a secret, put it into another tenant.

## Problems

These are problems:

- an object that can't be used;
- a box that failed or doesn't respond;
- a unit that doesn't run, of a service that something has a route to;
- a service with `Type=` without a route to a host that it needs;
- a port that is exposed at an endpoint that the daemon doesn't have.

The page shows the names of `Env=` variables, but not their values.

[The admin panel spec](specs/admin-panel.md) has the design.
