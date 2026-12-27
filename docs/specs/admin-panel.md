# Admin Panel

Status: **implemented**. See [Admin Panel](../admin-panel.md) for usage.

A page on the root domain shows a tenant's endpoints, boxes, networks, services, and routes as a graph. It shows broken objects and missing routes, and lets an admin change routes, manage boxes, prefab services, secrets and credentials, and start, stop, or restart boxes and services.

## Goals

- You see at a glance what reaches what, by which name, and through which service.
- Missing routes are visible. For example, an `inject` service without a route to its upstream returns `502` for every request.
- Changing a route on the graph does the same as `cradle attach` and `cradle detach`.
- An admin makes a prefab service in one form, and types its secret into it. They need no shell on the host, and can't reach any other file there.
- The panel is a plugin. The core doesn't import it, and it works without other plugins except the proxy plugin for authentication.

Not in v1: making, changing or removing networks, and services with `Unit=` or `Exit=`, logs, live traffic, and a layout that you arrange and save.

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
| Network or service to service | A `Route=`. All routes between the same two nodes share one edge with a list of names. `default` uses a thicker line. |

- Selecting a node or an edge highlights everything that it reaches and that reaches it, and opens a side panel with its settings and actions.
- The `direct` service is always included so routes can be drawn to it.
- The layout is automatic and deterministic. You can pan, zoom, and search. Dragged nodes reset their position on reload.
- The page fetches the graph every **5 seconds** while visible.
- State is never shown by color alone. A list with the same content is there for keyboards, screen readers and phones.

### Problems

A problem is shown on its node or edge, and in a list at the top.

| Problem | Comes from |
| :--- | :--- |
| An object can't be used. | `State.Problems` |
| A box failed or doesn't respond. | `api.State`, `api.Box` |
| A unit of a service with an incoming route isn't running. | systemd, through the core |
| A port is exposed at an endpoint that the daemon doesn't have. | `api.Box`, which has no URL for it |
| A prefab service has no route to a host it connects to. | `conf`, see below |

Missing routes are also reported in the CLI. Each service type lists the hosts its process connects to:

```go
type Process struct {
	// ...
	Hosts []string // hosts it connects to: DNS names or IP addresses
}
```

`conf` compares these hosts with the service's routes and reports any uncovered hosts. `cradle service ls` and commands that change the service or its routes print the same warning with the fix command:

```text
nanogpt has no route to api.nano-gpt.com yet. To add one: cradle attach service:nanogpt direct
```

This is a warning rather than an error because the service must exist before it can have a route. Services with `Unit=` get no warning because `cradle` doesn't inspect what they connect to.

## Actions

| Action | Same as |
| :--- | :--- |
| Drag from a network or service to a service, and enter names | `cradle attach` |
| Remove a name from an edge | `cradle detach` |
| Start, stop or restart a box | `cradle start`, `stop`, `restart` |
| Restart a service | `cradle service restart` |
| Make, change or remove a box | `cradle new`, `set`, `rm` |
| Make, change or remove a service with `Type=` | `cradle service new`, `set`, `rm` |
| Set or remove a secret | `cradle secret set`, `rm` |
| Set or remove a credential of a box, or of all boxes | `cradle credential set`, `rm` |

- Before a route changes, the panel shows which boxes this affects. A route applies to every box of its network.
- Replacing or removing a `default` route needs a second confirmation, because it moves or stops all other traffic.
- Each route change includes the previous target service (or empty if none) that the browser had loaded. If the current route no longer matches, the daemon saves nothing and the panel reloads the graph. `State.Version` isn't used because it resets when the daemon restarts.
- `ErrNotApplied` is shown as saved, but not fully applied on the host.
- Starting and stopping use `--no-block` because stopping can take **35 seconds** and the proxy times out after **30 seconds**. The graph shows the resulting state.
- The daemon logs each action with the acting identity, without secret values.

### Making a service

The form is generated from `ServiceType.Settings`, like the CLI flags, so new types need no panel code. For `inject`, the form has:

- a name and the type's settings; file settings let you pick an existing tenant secret or add a new one;
- the exit that it reaches its upstream through. `direct` is selected;
- the networks that can use it.

The daemon saves the secret first, then applies the service and its routes in one change. The form only adds new secrets and never replaces existing ones. If the change fails, the daemon deletes the new secret. Because the service and its routes are saved together, it starts with its upstream route in place.

### Making a box

The form has a name, a network, and the settings of `cradle new`. It can also start the box. The network has to exist.

- A change contains only the settings that were edited, so it keeps what the CLI changed meanwhile. A running box gets its new settings when it restarts, and the page says so.
- The page never gets the value of an `Env=` variable. A change has only the variables that were edited or removed.
- If the root disk is from another image than `Image=`, the next start replaces it, unless `Root=` or the image's label is `keep`. The page shows this before it saves a new `Image=` or `Root=`.
- Only a stopped box can be removed, because a stop can take longer than the proxy waits. Its disks, credentials and grants stay, unless the visitor chooses to destroy them, as with `cradle rm --purge`. If this fails, the disks may be destroyed already, so the answer contains that, and the box can be removed again.

### Credentials of a box

The details of a box have what `cradle credential ls <box>` prints: each credential that the image declares, and whether it is set for the box, for all boxes, or not at all. **Secrets** lists all credentials of the tenant below its secrets.

- The page never gets a value. Setting a credential that exists already needs **Replace**, so that a new one can't overwrite another by mistake.
- A value can have several lines, such as an SSH key.

### Ports

**Ports** has the exposed ports with their URLs, as `cradle routes` prints them, and the ports that images declare but that aren't exposed. The details of a box have its ports, and the routes of its network.

- One click exposes a port of the image at the daemon's first endpoint. It isn't public.
- `cradle expose` and box exports have one number for each port name, and one setting for whether it is public. The panel keeps it that way: a change of a port is for all of its endpoints, and the daemon refuses it unless the request has `replace`.

### Shell

`GET /boxes/{name}/shell` is a WebSocket with a terminal in the box, which `core.Boxes.Command` starts as `cradle exec` does. The daemon checks the `admin` grant when it opens. Like other open connections, it stays open if the grant is removed.

## Secrets

Each tenant has a directory for the secrets of its services:

```text
/var/lib/cradle/secrets/<tenant>/<name>    directories 0700, files 0600, root
```

A file setting accepts `secret:<name>` instead of a path, always referring to the service's own tenant:

```sh
cradle secret set nanogpt               # reads stdin
cradle secret ls
cradle secret rm nanogpt
cradle service new nanogpt --type inject --upstream https://... --value-file secret:nanogpt
```

- The panel only accepts `secret:<name>`. The CLI also accepts host paths (for example, for sops-nix) because CLI users already have host access.
- Secret names match `^[a-z][a-z0-9-]{0,30}$`, so they can't contain path separators. Only the daemon writes to the directory, replacing files atomically so services never read partial writes.
- A secret can be up to **64 KiB**. A single trailing line break is stripped.
- The panel and the CLI show a secret's name, when it was set, and which services use it. Neither shows the value again.
- Setting a secret again restarts the running services that use it.
- A secret that a service uses can't be removed. A service can't use one that doesn't exist. A tenant with secrets can't be removed.
- Box exports don't include secrets.

Secrets are separate from [credentials](../boxes-and-runtimes.md#credentials). Any box whose image declares a credential receives it; a secret stays on the host and is passed only to the service process.

### What this doesn't protect from

A tenant admin can read any secret in that tenant by creating an `inject` service pointed at an upstream they control. This also applies to secrets set with the CLI. Hiding values in the UI only prevents shoulder surfing.

The tenant is the security boundary: put secrets that an admin shouldn't access in another tenant.

## Who may use it

The panel is served at `https://<root domain>/__cradle/panel` on the daemon's `--pages` endpoint. Other endpoints don't serve it.

It requires a tenant-wide `admin` grant (there is no read-only grant):

```sh
cradle token create --tenant default --allow admin
```

- `admin` shows the tenant's graph and allows the actions above, including the use of all of its secrets. That includes a shell in each box, and making its ports public. It approves no access requests, and `open` and `approve` don't open the panel.
- A user only sees tenants they have the `admin` grant for. The daemon checks the grant on every request and action.
- `GET` requests are read-only, except for the shell's WebSocket. The proxy rejects cross-origin `POST` requests, as it does for the approval page, and cross-origin WebSockets.

### What the panel must not do

The API socket is equivalent to root. Because the panel is browser-accessible, it has its own handlers limited to the actions above and never forwards to the API.

Some settings would give a visitor the host. For example, `ValueFile=/etc/shadow` with an `Upstream=` of their own sends that file to them. Image paths and `Unit=` are similar.

- For services, the panel accepts only `Type=` and that type's settings, and only `secret:<name>` for file settings. The daemon enforces this on the server side.
- Services with `Unit=`, `Exit=`, or a host file path are read-only.
- For boxes, the panel accepts only settings that stay inside the box, and no path of the host for `Image=`. A box that has one keeps it until its image is changed.
- The panel exposes only ports of the tenant's boxes, and only at endpoints that the daemon has.
- It shows the names of `Env=` variables without their values, and `ValueFile=` as `secret:<name>` or a path, never the content.

### New risks

- An admin can run any image in a box of the tenant. Such an image can read the [credentials](../boxes-and-runtimes.md#credentials) of the tenant, and use as many CPUs and as much memory and disk as the admin gives it. There are no limits for a tenant.
- All tenants share the unpacked images, by image ID. `cradle` compares each layer with the digests in the image's config, so that an image can't have the ID of another one with different files.
- The host downloads the image, so an admin can make it send `GET` requests to any address that it reaches, also in its local network and on the host itself, with an image reference or with redirects from a registry of their own. The error has the status of the answer and the code of a registry's error, but no other content. That is only in the box's log on the host. If root on the host is logged in to a registry, the admin can use the private images there.
- Unlike the other pages on the same origin (login and approvals), the panel runs JavaScript. An injected script could use the user's session across all of them. Only the panel sets `script-src 'self'`, `connect-src 'self'`, and `style-src 'self'`. Inline scripts, inline styles, and framing are disallowed (the terminal's styles are set through `adoptedStyleSheets` and `element.style`), and box-controlled strings such as errors are rendered as plain text.
- The daemon trusts the proxy for the visitor's identity. A compromised proxy can already approve requests; with the panel, it can also run commands in boxes, expose ports, change routes, stop boxes, use the tenant's secrets, set credentials such as `ssh-authorized-keys`, and read new secrets and credentials as they are submitted.

## Parts

| Part | Does |
| :--- | :--- |
| `internal/panel` | The plugin: makes the graph from `core.State`, and has the handlers. |
| `internal/secret` | Another plugin: the store, `cradle secret`, and the checks for services and tenants. |
| `internal/panel/web` | The page: React, which the design system already uses, with `@xyflow/react` for the graph and `@dagrejs/dagre` for the layout, and `@xterm/xterm` for the terminal. |
| `nix/pages.nix` | Builds the page into one script and one stylesheet, which the daemon embeds. Nothing is loaded from other hosts. |

`core.Boxes` gets `List`, which includes plugin-added box details such as port URLs and whether the box is unresponsive.

The panel defines interfaces for the three other plugins it uses, like `mcp` does with `Approvers`. `cmd/cradle` wires them together:

```go
package panel

type Admins interface {
	// RegisterPage registers a page-grant action and its post-login home path.
	RegisterPage(action, home string)
	// Allowed returns who sent r, by each tenant that they have a live grant for action.
	Allowed(r *http.Request, action string) (map[string]string, error)
	// Endpoints returns the configured endpoint names in priority order.
	Endpoints() []string
}

type Secrets interface {
	List(tenant string) ([]api.Secret, error) // without the values
	// A name is a full one, such as nanogpt.acme.
	Add(name string, value []byte) error // fails if there is one of that name
	Replace(name string, value []byte) error // fails if there is none; doesn't wait for the restarts
	Remove(name string) error
}

// An empty box stands for every box of the tenant.
type Credentials interface {
	List(tenant string) ([]api.Credential, error)   // without the values
	Slots(box string) ([]api.CredentialSlot, error) // what the box's image declares; nil if it has no disk yet
	Set(tenant, box, name string, value []byte, replace bool) error
	Remove(tenant, box, name string) error
}
```

Without `Secrets`, the panel makes no services. Without `Credentials`, it shows none.

| Path below `/__cradle/panel` | Does |
| :--- | :--- |
| `GET /` | The page. |
| `GET /graph?tenant=<t>` | The nodes, edges and problems. |
| `POST /routes` | Adds and removes routes with `Firewall.Set`. |
| `POST /services`, `POST /services/{name}`, `POST /services/{name}/remove` | Makes, changes or removes a prefab. |
| `POST /boxes`, `POST /boxes/{name}`, `POST /boxes/{name}/remove` | Makes, changes or removes a box. |
| `POST /secrets`, `POST /secrets/{name}`, `POST /secrets/{name}/remove` | Adds, replaces or removes a secret. The value is in the body, never in a URL. |
| `POST /credentials`, `POST /credentials/remove` | Sets or removes a credential. Its tenant, box, name and value are in the body. |
| `POST /boxes/{name}/{action}`, `POST /services/{name}/restart` | The other actions. |

The core adds unit management and service status because only `internal/server` previously controlled units:

- `core.Boxes` gets `Start`, `Stop` and `Restart`, which can also return without waiting for systemd.
- `core.Services` restarts a service and queries systemd in one call for the unit states of a tenant's services.
- `conf` accepts `secret:<name>` for file settings and resolves it to the tenant's secret path. The `secret` plugin checks that referenced secrets exist.

`internal/server` then uses these as well.

## Order

Each step was one PR, and works on its own:

1. `Process.Hosts`, and the warning in the CLI. It helps without a panel.
2. Secrets, with `cradle secret` and `secret:<name>`. They help without a panel too.
3. The new functions of the core, and the `admin` grant.
4. The panel with the graph and the problems, without actions.
5. The actions for routes, boxes and restarts.
6. Making services and setting secrets in the panel.
7. Making, changing and removing boxes, and the list of routes.
8. The credentials of boxes.

## Acceptance tests

1. No core package imports the panel, and the daemon works without it.
2. A tenant's graph contains all of its objects and rules and none from other tenants.
3. An `inject` service without a route to its upstream has a problem in the panel and a warning in the CLI. After `cradle attach service:<service> direct`, both are gone.
4. A user with only `open` or `approve` grants is denied the panel page, graph, and actions. A user with `admin` for one tenant gets `404` for another tenant's objects.
5. A route that is drawn works in a running box without a restart, and `cradle network show` has it.
6. If a route changes between loading the graph and submitting a route edit, nothing is saved, even if the daemon restarted in between.
7. A `POST` from a box's page is rejected.
8. No response contains the value of an `Env=` variable, or the content of a file on the host.
9. A box whose error contains HTML shows it as text.
10. The page makes no request to another host.
11. A service created in the panel serves requests from a box with the injected header without extra steps.
12. The panel API rejects host paths for `ValueFile=`, `secret:../x`, and `Unit=`.
13. A service can't use a secret of another tenant.
14. No response, log line, unit file or command line contains the value of a secret.
15. After replacing a secret, the upstream receives the new value.
16. A box made in the panel starts, and `cradle show` prints its settings.
17. The panel API rejects a path for a box's `Image=`, and removing a box that isn't stopped.
18. Changing a box keeps the values of the `Env=` variables that weren't edited, and no response contains them.
19. A credential set in the panel is in a running box whose image declares it, without a restart. A user without the `admin` grant for its tenant gets `404`, and no response or log line contains its value.
20. A port has one number, and is public or not, at all of its endpoints, also after a change in the panel.
21. A user without the `admin` grant for a box's tenant can't open a shell in it, and neither can a page on another origin.
