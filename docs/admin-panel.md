# Admin Panel

A page that shows a tenant's endpoints, boxes, networks and services as a graph, with the routes between them, and what is wrong with them. It changes nothing: use `cradle` for that.

It is at `https://<root domain>/__cradle/panel`, on the endpoint of the daemon's [`--pages`](proxy-and-auth.md#daemon-and-cli). The NixOS module sets that to the endpoint of `proxy.domain`.

```sh
cradle token create --tenant default --allow admin --note laptop
```

Open the printed login link once in each browser that uses the panel. The token opens no hosts and approves no [access requests](networking-and-services.md#access-requests). Don't store it in a box.

- Traffic goes from left to right. A dashed red line is a host that a service needs, but has no route to, or a port that isn't served. A thick line is a `default` route, and an orange one has a public port.
- Select a node or a line to see its settings, and all that it reaches and that reaches it.
- **List** has the same content as text. Phones start with it.
- The page asks for the graph every **5 seconds** while it is visible. A node that you drag goes back on a reload.

These are problems:

- an object that can't be used;
- a box that failed or doesn't respond;
- a unit that doesn't run, of a service that something has a route to;
- a service with `Type=` without a route to a host that it needs;
- a port that is exposed at an endpoint that the daemon doesn't have.

The page shows the names of `Env=` variables, but not their values.

[The admin panel spec](specs/admin-panel.md) has the design, and what is still to come.
