# Admin Panel

Status: **implemented**. [Admin Panel](../admin-panel.md) says how to use it.

A page on the root domain shows a tenant's endpoints, boxes, networks and services as a graph, with the routes between them. It shows what is broken and why, and an admin can change routes, make prefab services with their secrets, and restart things there.

## Goals

- You see at a glance what reaches what, by which name, and through which service.
- A route that is missing is visible. For example, an `inject` service without a route to its upstream answers every request with a `502`.
- Changing a route on the graph does the same as `cradle attach` and `cradle detach`.
- An admin makes a prefab service in one form, and types its secret into it. They need no shell on the host, and can't reach any other file there.
- The panel is a plugin. The core doesn't know it, and it works without the other plugins, except for the one that says who the visitor is.

Not in v1: making, changing or removing boxes, networks, and services with `Unit=` or `Exit=`, exposing ports, logs, a terminal, live traffic, and a layout that you arrange and save.

## The graph

One graph shows one tenant, because routes can't leave a tenant. Traffic goes from left to right:

```mermaid
flowchart LR
  pub([endpoint local]) -- "app :8000" --> web[box web<br/>running]
  web --- dev{{network dev}}
  ci[box ci<br/>stopped] --- dev
  dev -- "nanogpt.cyac.internal" --> nano[service nanogpt<br/>inject]
  dev -- "github.com" --> vpn[service mullvad<br/>exit wg0]
  dev -- default --> direct[service direct<br/>internet]
  vpn -- default --> direct
  nano -. "no route: api.nano-gpt.com" .-> missing((?))
```

| Node | Shows |
| :--- | :--- |
| Endpoint | Its name. The URLs are on its edges. |
| Box | Its state, what it is doing, its error, and if it doesn't respond. |
| Network | Whether it is sealed, and `Egress=`. |
| Service | Its type or units, its interface if it is an exit, and whether its units run. |

| Edge | Is |
| :--- | :--- |
| Endpoint to box | An exposed port. A public one looks different. |
| Box to network | `Network=`. |
| Network or service to service | A `Route=`. All routes between the same two are one edge, with the names in a list. `default` looks different. |

- Selecting a node or an edge highlights everything that it reaches and that reaches it, and opens a side panel with its settings and actions.
- The service `direct` is always there, so that a route can be drawn to it.
- The layout is automatic, and the same for the same objects. You can pan, zoom and search. A node that you drag goes back on a reload.
- The page asks for the graph every **5 seconds** while it is visible.
- State is never shown by color alone. A list with the same content is there for keyboards, screen readers and phones.

### Problems

A problem is shown on its node or edge, and in a list at the top.

| Problem | Comes from |
| :--- | :--- |
| An object can't be used. | `State.Problems` |
| A box failed or doesn't respond. | `api.State`, `api.Box` |
| A unit of a service that something is attached to doesn't run. | systemd, through the core |
| A port is exposed at an endpoint that the daemon doesn't have. | `api.Box`, which has no URL for it |
| A prefab has no route to a host that it needs. | `conf`, see below |

The last one isn't only for the panel. A type says which hosts its process connects to:

```go
type Process struct {
	// ...
	Hosts []string // that it connects to: DNS names, or IP addresses
}
```

`conf` compares them with the service's routes, and reports those that no route covers. `cradle service ls`, and each command that changes the service or a route to it, print the same warning, with the command that fixes it:

```text
nanogpt has no route to api.nano-gpt.com yet. To add one: cradle attach service:nanogpt direct
```

It is a warning and not an error, because the service has to exist before it can have a route. A service with `Unit=` gets none, because `cradle` doesn't know what it connects to.

## Actions

| Action | Same as |
| :--- | :--- |
| Drag from a network or service to a service, and enter names | `cradle attach` |
| Remove a name from an edge | `cradle detach` |
| Start, stop or restart a box | `cradle start`, `stop`, `restart` |
| Restart a service | `cradle service restart` |
| Make, change or remove a service with `Type=` | `cradle service new`, `set`, `rm` |
| Set or remove a secret | `cradle secret set`, `rm` |

- Before a route changes, the panel shows which boxes this affects. A route applies to every box of its network.
- Replacing or removing a `default` route needs a second confirmation, because it moves or stops all other traffic.
- A change of a route says which service the visitor saw the name lead to, or that it led nowhere. If that is no longer so, nothing is saved, and the panel shows the new graph. `State.Version` can't be used for this, because it starts again with the daemon.
- `ErrNotApplied` is shown as what it is: the change is saved, but the host doesn't follow all of it.
- Starting and stopping doesn't wait for systemd (`--no-block`), because a stop can take **35 seconds** and the proxy ends a response after **30**. The graph shows how it went.
- The daemon logs each action with who did it, and never the value of a secret.

### Making a service

The form is made from `ServiceType.Settings`, as the CLI's flags are, so a new type needs no code in the panel. For `inject`, it asks for:

- a name, and the type's settings. For a file, it offers the tenant's secrets, and a field for a new one;
- the exit that it reaches its upstream through. `direct` is selected;
- the networks that can use it.

The daemon saves the secret first, and then the service and all its routes as one change. The form can only add a secret with a new name, never replace one. If the change is refused, the daemon deletes the secret again. The service is therefore never without its route, which is what caused the `502`.

## Secrets

Each tenant has a directory for the secrets of its services:

```text
/var/lib/cradle/secrets/<tenant>/<name>    directories 0700, files 0600, root
```

A setting of a type that takes a file accepts `secret:<name>` instead of a path. It always means the secret of the service's own tenant:

```sh
cradle secret set nanogpt               # reads stdin
cradle secret ls
cradle secret rm nanogpt
cradle service new nanogpt --type inject --upstream https://... --value-file secret:nanogpt
```

- The panel only accepts `secret:<name>`. The CLI still accepts paths too, for example for sops-nix, because whoever can use it has the host anyway.
- A name has the form of an object's name, `^[a-z][a-z0-9-]{0,30}$`, so it can't contain a path. Only the daemon writes to the directory. It replaces a file in one step, so a service never reads half of one.
- A secret has up to **64 KiB**. A line break at its end is dropped.
- The panel and the CLI show a secret's name, when it was set, and which services use it. Neither shows the value again.
- Setting a secret again restarts the running services that use it.
- A secret that a service uses can't be removed. A service can't use one that doesn't exist. A tenant with secrets can't be removed.
- An export of a box doesn't contain any.

These aren't [credentials](../boxes-and-runtimes.md#credentials). Boxes get those: an image has only to ask for one by its name. A secret stays on the host, and only the process of a service gets a copy.

### What this doesn't protect from

An admin of a tenant can find out every secret of that tenant. They can make an `inject` service that uses the secret, with an upstream of their own, which then receives it. The same goes for secrets that were set with the CLI. Not showing the value only protects from someone who looks at the screen.

The tenant is therefore the boundary: secrets that an admin shouldn't have belong in another tenant.

## Who may use it

The panel is at `https://<root domain>/__cradle/panel`, on the endpoint of the daemon's `--pages`. The daemon refuses it to the proxies of all others.

It needs a new grant, for a whole tenant. There is only one, and none for only viewing:

```sh
cradle token create --tenant default --allow admin
```

- `admin` shows the tenant's graph and allows the actions above, including the use of all of its secrets. It opens no ports and approves no access requests, and `open` and `approve` don't open the panel.
- A visitor only sees tenants that they have the grant for. The daemon checks this for every request, also for each action.
- A `GET` changes nothing. The proxy refuses a `POST` that another origin started, as it does for the approval page.

### What the panel must not do

The API socket is equivalent to root. The panel must not be, because it can be reached from a browser. It therefore has handlers of its own, with only the actions above, and never forwards to the API.

Some settings would give a visitor the host. For example, `ValueFile=/etc/shadow` with an `Upstream=` of their own sends that file to them. Image paths and `Unit=` are similar.

- For services, it accepts only `Type=` and the settings of that type. For those that take a file, it accepts only `secret:<name>`. The daemon checks this, not only the form.
- It doesn't change or remove a service with `Unit=` or `Exit=`, or one whose file is a path. It shows them.
- It refuses to change rules from an endpoint, because those expose ports.
- It shows the names of `Env=` variables without their values, and `ValueFile=` as a path.

### New risks

- The page needs a script. The other pages have none, and approvals and the login are on the same origin. A script that someone injects could use the visitor's session on all of them. Only the panel's page gets `script-src 'self'; connect-src 'self'`, and `'self'` in `style-src` for its stylesheet. Inline scripts and styles are forbidden there, and so is showing the page in a frame. What boxes control, such as errors, is only ever shown as text.
- The daemon believes the proxy about who the visitor is. A proxy that is taken over can already approve requests. With the panel, it can also change routes, stop boxes, use the tenant's secrets, and read new ones as they are entered.

## Parts

| Part | Does |
| :--- | :--- |
| `internal/panel` | The plugin: makes the graph from `core.State`, and has the handlers. |
| `internal/secret` | Another plugin: the store, `cradle secret`, and the checks for services and tenants. |
| `internal/panel/web` | The page: React, which the design system already uses, with `@xyflow/react` for the graph and `@dagrejs/dagre` for the layout. |
| `nix/pages.nix` | Builds the page into one script and one stylesheet, which the daemon embeds. Nothing is loaded from other hosts. |

`core.Boxes` gets `List`, which has all that the other plugins say about a box: the URLs of its ports, and if it doesn't respond.

The panel defines what it needs from the two other plugins, as `mcp` does with `Approvers`. The chain in `cmd/cradle` connects them:

```go
package panel

type Admins interface {
	// Admin returns who sent r, by each tenant that they have the grant for.
	Admin(r *http.Request) (map[string]string, error)
}

type Secrets interface {
	List(tenant string) ([]api.Secret, error) // without the values
	// A name is a full one, such as nanogpt.acme.
	Add(name string, value []byte) error // fails if there is one of that name
	Replace(name string, value []byte) error // fails if there is none; doesn't wait for the restarts
	Remove(name string) error
}
```

Without `Secrets`, the panel makes no services.

| Path below `/__cradle/panel` | Does |
| :--- | :--- |
| `GET /` | The page. |
| `GET /graph?tenant=<t>` | The nodes, edges and problems. |
| `POST /routes` | Adds and removes routes with `Firewall.Set`. |
| `POST /services`, `POST /services/{name}`, `POST /services/{name}/remove` | Makes, changes or removes a prefab. |
| `POST /secrets`, `POST /secrets/{name}`, `POST /secrets/{name}/remove` | Adds, replaces or removes a secret. The value is in the body, never in a URL. |
| `POST /boxes/{name}/{action}`, `POST /services/{name}/restart` | The other actions. |

The core has to grow, because only `internal/server` can start and stop units now, and nothing reports the state of a service:

- `core.Boxes` gets `Start`, `Stop` and `Restart`, which can also return without waiting for systemd.
- A new `core.Services` restarts a service, and has the state of the units of a tenant's services. It asks systemd for all of them at once.
- `conf` accepts `secret:<name>` where a type takes a file, and turns it into the path in the tenant's directory. Whether the secret exists is checked by the plugin, as an observer.

`internal/server` then uses these as well.

## Order

Each step was one PR, and works on its own:

1. `Process.Hosts`, and the warning in the CLI. It helps without a panel.
2. Secrets, with `cradle secret` and `secret:<name>`. They help without a panel too.
3. The new functions of the core, and the `admin` grant.
4. The panel with the graph and the problems, without actions.
5. The actions for routes, boxes and restarts.
6. Making services and setting secrets in the panel.

## Acceptance tests

1. No core package imports the panel, and the daemon works without it.
2. The graph of a tenant has every object and every rule of it, and none of another tenant.
3. An `inject` service without a route to its upstream has a problem in the panel and a warning in the CLI. After `cradle attach service:<service> direct`, both are gone.
4. A visitor with only `open` or `approve` grants gets no page, no graph and no action. One with `admin` for a tenant gets `404` for objects of another.
5. A route that is drawn works in a running box without a restart, and `cradle network show` has it.
6. If a route changes between the graph and an action on it, nothing is saved, also if the daemon restarted in between.
7. A `POST` from a box's page is refused.
8. No response contains the value of an `Env=` variable, or the content of a file on the host.
9. A box whose error contains HTML shows it as text.
10. The page makes no request to another host.
11. A service made in the panel answers a box at once, with the header, and without another step.
12. The panel's API refuses a path for `ValueFile=`, also `secret:../x`, and refuses `Unit=`.
13. A service can't use a secret of another tenant.
14. No response, log line, unit file or command line contains the value of a secret.
15. After a secret is set again, the upstream gets the new value.
