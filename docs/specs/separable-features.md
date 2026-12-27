# Core and Plugins

Status: **implemented**.

The daemon is a core and plugins. The core manages state and running boxes, and has no policy: it doesn't know requests, approvals, tokens or MCP. A plugin uses the core. The core never imports a plugin, and plugins never import each other.

Everything in the daemon is privileged. A plugin can use all of the core, and there are no rights between the two. The core's interfaces take and return plain data where possible, so that a plugin can later be split into a service and a small part in the daemon.

The proxy and authorization are one module. It has a plugin in the daemon, which keeps the endpoints and grants, and a process of its own, which faces the internet and runs without privileges. A socket already separates the two.

## Dependency chain

Each layer imports only the ones below it:

```text
cmd/cradle     the fx chain, the only place that knows every part
plugins        proxy   mcp   credential   secret   metrics   panel   export
core           server   firewall ──► objects ◄── boxes
database       state   sqlite
interfaces     core (the ones below)
engine         units   run   render   dns   driver   conf
```

`cmd/cradle-proxy` imports only the proxy module, and nothing of the core. A test checks with `go list -deps` that no core package imports a plugin. It covers `internal/core/...` and `internal/server`.

## Core

| Facility | Does |
| :--- | :--- |
| **Objects** | Saves tenants, networks, services and boxes with their leases, and updates the units. |
| **Firewall** | Has the rules that say who reaches what, in both directions. |
| **Boxes** | Reaches running boxes: state, connections, commands, files, memory. |

```go
package core

type Objects interface {
	Load() (*State, error)
	// Apply saves a change in one transaction, and updates the units.
	Apply(c Change) (*State, error)
	// Check says why Apply would refuse c, and changes nothing.
	Check(c Change) error
	// View calls fn with the state while nothing can change it.
	View(fn func(*State) error) error
	// Observe calls o for every change, also those of the firewall.
	Observe(o Observer)
}

// State is all that the core has saved: tenants, objects and rules.
type State struct {
	Version int64 // counts every change of any of them
	Rules   []Rule
	// ...
}

type Change struct {
	Version                   int64 // of the State it is based on; 0: any
	AddTenants, RemoveTenants []string
	Put                       []conf.Object
	Remove                    []conf.Key
	Purge                     bool // also destroy the removed boxes' disks, and what plugins have for them
	AddRules, RemoveRules     []Rule
}

// ErrChanged is returned if the state is no longer that of Version. Nothing
// is saved.
// ErrNotApplied is returned if the change is saved, but the host doesn't
// follow all of it. The next change tries again.
var ErrChanged, ErrNotApplied error

// Event is a Change with the states before and after it.
type Event struct {
	Change
	Before, After *State
}

// Observer has a function for each step of a change. Each can be nil.
type Observer struct {
	// Check can refuse a change, such as removing a tenant that has tokens.
	Check func(*Event) error
	// Remove deletes what a plugin has for what the change removes. It runs
	// after every Check, and before the change is saved. If it fails, nothing
	// is saved, and the change can be repeated.
	Remove func(*Event) error
	// Changed runs after the change is saved, and before Apply returns.
	Changed func(*Event) error
}

type Firewall interface {
	// Rules also returns the version of the State they are from.
	Rules(tenant string) (rules []Rule, version int64, err error)
	// Set adds and removes rules at once. Setting the same again changes none.
	Set(version int64, add, remove []Rule) error
}

// Rule lets From reach To by Name.
type Rule struct {
	From   Ref    // network:dev, service:mullvad, endpoint:public
	Name   string // a DNS name, a port's name, or "default"
	To     Ref    // service:direct, box:web:8080
	Public bool   // from an endpoint: needs no authorization
}

type Boxes interface {
	State(box string) api.State
	// List returns usable boxes for tenant (or all tenants if empty), including
	// fields added by Describe.
	List(tenant string) ([]api.Box, error)
	// Start, Stop, and Restart wait for systemd to finish when wait is true;
	// otherwise they return once systemd accepts the job.
	Start(box string, wait bool) error
	Stop(box string, wait bool) error
	Restart(box string, wait bool) error
	// Image has the defaults of the image that the box's disk was made from,
	// including prefix-stripped image labels (box.Defaults.Labels).
	Image(box string) *box.Record
	Dial(box string, port uint16) (net.Conn, error)
	// Listen takes the connections that the box makes to a vsock port.
	Listen(box string, port uint32) (net.Listener, error)
	// Observe calls fn whenever a box's runtime state phase changes, or is
	// recovered at daemon startup. Calls can overlap or arrive out of order, so
	// fn must not block, and State has the current state.
	Observe(fn func(box string, st api.State))
	// AddFiles has fn say which files each running box should have. SyncFiles
	// writes them now, rather than within 5 seconds.
	AddFiles(fn func(box string) ([]File, error))
	SyncFiles()
	// Describe registers a named extension on api.Box.Extensions. Returning
	// (nil, nil) omits the key.
	Describe(name string, fn func(st *State, b *conf.Box) (any, error))
	Metrics(box string) (api.Metrics, error)
	BalloonInfo(box string) (driver.BalloonInfo, error)
	ResizeBalloon(box string, bytes uint64) error
	// Export and Import read and write the disks of a box. An import is for a
	// box that is saved after it.
	Export(box string) (*run.Export, error)
	Import(box string) (*run.Import, error)
}

type Services interface {
	// RestartService restarts or starts a service's units. With onlyRunning,
	// stopped units aren't started. wait works like Boxes.Start.
	RestartService(service string, onlyRunning, wait bool) error
	// ServiceUnits returns the units for each usable service in tenant that has
	// units.
	ServiceUnits(tenant string) (map[string][]Unit, error)
}

// Unit is a systemd unit.
type Unit struct {
	Name  string
	State string // systemd's ActiveState, such as active or failed
}
```

### Changes

Changes happen one at a time, under one lock:

1. The core checks the change, and calls each `Check`.
2. If `Purge` is set, it stops the box and destroys its disks.
3. It calls each `Remove`. What a plugin deletes is therefore gone before the name is free again, also if the daemon stops here.
4. It saves the change in one transaction.
5. It updates the host, and calls each `Changed`.

An observer can use the plugin's own tables, but must not call `Apply`, `Set` or `View`, which wait for the lock. No transaction is open while an observer runs.

`Apply` and `Set` return `ErrChanged` if the state changed since `Version`. A plugin can therefore check something first and then change it. If its check still holds, it tries again, because the other change can be unrelated.

To save something of its own that depends on the state, such as a grant for a box, a plugin does both in `View`. The box can't be removed between the check and the save.

### Firewall

The firewall only manages state. `cradle attach` and `cradle expose` change the same kind of rule:

| Command | From | Name | To |
| :--- | :--- | :--- | :--- |
| `cradle attach dev direct github.com` | `network:dev` | `github.com` | `service:direct` |
| `cradle attach service:mullvad direct` | `service:mullvad` | `default` | `service:direct` |
| `cradle expose web app=8080 --endpoint public` | `endpoint:public` | `app` | `box:web:8080` |

It refuses only rules that can't work, such as one to a service that doesn't exist. It doesn't record who asked for a rule, or why. An endpoint is only a name to it.

The rules from a network or a service are its `Route=` settings, so `Set` and `Apply` change the same data. `Set` is `Apply` with only rules. An import uses `Apply` to save a box and its rules at once. The rules from endpoints are in a table of the core. A network or a service has one rule for a name. An endpoint has one for each name of each box. `Set` refuses a second one, unless `remove` has the first.

If a box is removed, `Apply` removes the rules to it in the same transaction. A later box of that name isn't exposed.

## Plugins

```go
package core

type Plugin interface {
	// Routes adds to the API, and to the pages on an endpoint's root domain.
	Routes(api, pages *http.ServeMux)
	// Run works until ctx ends. It returns nil at once if it has nothing to do.
	Run(ctx context.Context) error
}
```

A plugin is a constructor that takes the core's interfaces, and returns a `Plugin` to the fx group `plugins`. A plugin that observes changes, or adds files or descriptions, says so to the core in its constructor.

```go
fx.New(
	fx.Supply(options),
	fx.Provide(newLogger, openDB, newRunner),
	fx.Provide(objects.New, firewall.New, boxes.New, server.New),

	fx.Provide(proxyplugin.New),
	fx.Provide(func(p *proxyplugin.Plugin) (mcp.Approvers, panel.Admins) { return p, p }),
	fx.Provide(mcp.New),
	fx.Provide(credential.New),
	fx.Provide(func(p *credential.Plugin) panel.Credentials { return p }),
	fx.Provide(secret.New),
	fx.Provide(func(p *secret.Plugin) panel.Secrets { return p }),
	fx.Provide(metrics.New),
	fx.Provide(panel.New),
	fx.Provide(export.New),

	fx.Invoke(func(*server.Server) {}),
)
```

If one plugin needs something of another, it defines an interface for it, and the chain connects the two. `mcp.Approvers`, `panel.Admins`, `panel.Secrets`, `panel.Credentials` and `export.Part` are the only ones so far.

To remove a plugin, delete its package, its command file, and its lines in the chain and in `rootCmd`.

A plugin that stores something has a database or files of its own, which it creates itself. The core never reads them.

### Extension hookpoints

Prototyping an expansive feature should not require editing shared core types, image parsers, guest PID 1, or proxy auth enums. Five selective hookpoints keep plugins self-contained without turning the core into a generic framework:

1. **Box extensions (`api.Box.Extensions` + `Boxes.Describe`)**: Core fields (`Name`, `Image`, `Network`, `IP`, `State`) stay on `api.Box`. Plugin-owned per-box data goes in `Extensions map[string]json.RawMessage`, populated by `Boxes.Describe(name, fn)` which receives the already-loaded `*core.State` and `*conf.Box`. Consumers unmarshal `Extensions[name]` into their own concrete types.
2. **Core-owned image label namespace (`box.Defaults.Labels`)**: `internal/box` owns the OCI label prefix (`cyac.nullvoid.space/`, plus `exe.dev/login-user` compatibility for `login-user` alone as a core quirk). Core parses its own boot/disk labels (`login-user`, `root`) and exposes all other `cyac.nullvoid.space/<key>` labels on `box.Defaults.Labels` with the prefix already stripped, alongside `LabelGroup(group)` for `<group>.<name>` labels (such as `expose.*` and `credential.*`). Plugins never hardcode OCI prefixes or invent their own namespaces. A plugin checks the values of its labels itself, and reports the ones it ignores. Records saved before `Labels` existed are converted when they are read.
3. **Box lifecycle events (`Boxes.Observe`)**: Mirroring `Objects.Observe`, `Boxes.Observe(fn)` fires when a box's runtime state phase changes or is recovered on daemon startup, so plugins react to VM starts and stops immediately without polling sockets on disk. An event is only a signal: the plugin reads `Boxes.State`, and tries again by itself if its reaction fails.
4. **Generic guest vsock bridge (`cradle-init vsock <port>`)**: `cradle-init` is pushed fresh in the initramfs on every boot. It stays one static binary for now: splitting PID 1 from the agent adds a second binary, and nobody has measured whether it would save anything. Exposing `cradle-init vsock <port>` (with `cradle-init mcp` kept as an alias for port 53) lets any host-side vsock plugin talk to guests via `Boxes.Listen` without modifying `cmd/cradle-init` or `internal/agent`.
5. **Registered page roles (`RegisterPage` / `Allowed`) and generic `pages.Write`**: Page-serving plugins register their grant action and post-login home path with `proxy/plugin` (`RegisterPage(action, home)`) and check grants via `Allowed(r, action)` instead of hardcoding plugin actions (`approve`, `admin`) in `proxy/auth` or `Homes` in `cmd/cradle/daemon.go`. `internal/pages` provides generic `pages.Write` with `Page.Data any`, while each plugin embeds its own HTML template (such as `internal/mcp/html/requests.html`) so `cradle-proxy` does not embed daemon plugin templates.

### Service types

A service type is a prefab for services, such as `inject`. It isn't a `Plugin`, because it has nothing to do at runtime: it only turns settings into a process.

```go
package conf

type ServiceType struct {
	Name     string
	About    string
	Settings []TypeSetting // the keys that its services have
	Process  func(settings map[string]string) (Process, error)
}

type Process struct {
	Program string            // a binary that is installed next to cradle
	Args    []string
	Files   map[string]string // files on the host or secret:<name>, by the flag that gets a copy's path
	Hosts   []string          // that it connects to, to report missing routes
}
```

A type is a package below `internal/servicetype` that imports only `conf`. The rest is the core's, and the same for every type:

| The core | Does |
| :--- | :--- |
| `conf` | Checks that required settings exist, that files are absolute paths or secrets, and that there are no other settings. |
| `units` | Writes `cradle-service@<service>` with the sandbox, the capability to use port 80, and a credential for each file. The namespace, the resolver and the routes are the same as for a `Unit=`. |
| `objects` | Restarts the process if the settings change it. |
| `server` | Reports the hosts that no route of the service leads to. |
| `cmd/cradle` | Makes a flag of each setting, such as `--value-file` for `ValueFile`. |

To add a type, write its package, and add it to `serviceTypes` in `cmd/cradle`. If a type is removed, services that have it can't be used, and show that. Others aren't affected.

A type can't be an exit so far, because `Process` has no interface or `CAP_NET_ADMIN`.

### `mcp`

This plugin has everything about access requests: the MCP server, requests and their limits, decisions, the approval page, and `cradle request`. The core only sees `Firewall.Set`.

To approve a request, the plugin:

1. loads the state, and checks that the box is still in the same network, that the network isn't sealed, and that no name has a rule;
2. saves the request as `approving`, and the approvals of its rules, both with who approved it;
3. calls `Set` with the version from step 1;
4. saves the result:

| `Set` returned | The request is |
| :--- | :--- |
| nothing, or `ErrNotApplied` | `approved`. The visitor sees the error of the second. |
| `ErrChanged` | `approving`, and the plugin starts again at step 1. |
| another error | `pending` with the error, and without the approvals. |

If a check fails in step 1, the request is `pending` as well, without the approvals that an earlier try saved. After a start, and before each decision, the plugin continues with the requests that are `approving`. If all of a request's rules exist, it is `approved`. Otherwise, the plugin starts again at step 1.

It observes changes, and deletes the approvals of rules that are removed, and the requests of boxes that are removed. If a rule of an `approving` request is removed, that rule was saved, so the request is `approved` and the plugin doesn't add the rule again.

The plugin doesn't know how its page is served, or how visitors sign in:

```go
package mcp

type Approvers interface {
	// RegisterPage registers a page-grant action and its post-login home path.
	RegisterPage(action, home string)
	// Allowed returns who sent r, by each tenant that they have a live grant for action.
	Allowed(r *http.Request, action string) (map[string]string, error)
	// URL is where visitors find a path of the plugins' pages.
	URL(path string) string
}
```

Without `Approvers`, there is no page and no link to one, and `cradle request approve` still works.

Boxes connect to it over vsock, through `Boxes.Listen`. It opens and closes the listeners when `Boxes.Observe` or `Changed` says that something changed, and tries again after 5 seconds if that fails.

A model that decides on requests isn't part of this version. [The access requests spec](access-requests.md#a-decision-model-later) says where it fits.

A later split into a service cuts between the MCP server and the calls to `Firewall`, `Objects` and `Boxes`.

### The others

| Plugin | Uses |
| :--- | :--- |
| `proxy` | `Firewall.Rules` for the exposed ports, `Boxes.Dial`, `Boxes.AddFiles` for the URLs in `box.json`, and `Boxes.Describe`. It observes changes to delete the grants of ports that are removed and of boxes that are purged, with the tokens that have no other grant, and to refuse the removal of a tenant that has tokens or grants. A port counts as removed if no rule has its endpoint, box and name after the change, so it keeps its grants if only its number changes. |
| `credential` | `Boxes.Image` and `Boxes.AddFiles`, and `Boxes.Observe` to warn about invalid labels when a box starts. It observes changes to delete the credentials of boxes that are purged, and to refuse the removal of a tenant that has some. |
| `secret` | Uses `Services.RestartService` when updating a secret. Observes changes to reject services referencing missing secrets and to block removing tenants that still have secrets. `conf` resolves `secret:<name>` to the file path. |
| `panel` | Uses `Objects.Load`, `Boxes.List`, and `Services.ServiceUnits` to build the graph; `Firewall.Set` for routes; `Objects.Apply` for boxes and prefab services; and `Boxes.Start`, `Stop`, `Restart`, and `Services.RestartService` for unit actions. `panel.Admins` registers the page, authenticates visitors and lists the endpoints, and `panel.Secrets` manages secrets (without it, the panel can't change services or secrets). `panel.Credentials` manages the credentials of boxes. `cmd/cradle` passes the service types. |
| `metrics` | `Objects.Load` for the boxes' memory settings, `Boxes.Metrics`, `Boxes.Describe`, and the balloon. |
| `export` | `Objects` for the box with its rules, `Boxes.Export` and `Boxes.Import`, and a list of `export.Part` for what other plugins have. The chain fills the list. So far, only `credential` is a part. |

The egress audit isn't a plugin. It runs in the router's processes, not in the daemon.

## Proxy and authorization

They are one module:

| Package | Runs in | Does |
| :--- | :--- | :--- |
| `internal/proxy` | `cradle-proxy` | Finds the box for a hostname, forwards requests, and keeps the boxes' cookies apart. |
| `internal/proxy/auth` | both | Has the types of methods and grants, and the sessions. |
| `internal/proxy/auth/token`, later `oidc` | `cradle-proxy` | One method each. The daemon makes tokens with the first. |
| `internal/proxy/link` | both | Connects the two processes. |
| `internal/proxy/plugin`, `internal/proxy/grants` | daemon | Keeps endpoints, tokens and grants, and serves the links. |

A request passes two steps. **Methods** say who sent it, and **grants** say what that identity may do. A method knows nothing about boxes, and a grant knows nothing about HTTP.

### Methods

The methods are an ordered slice, like middleware:

```go
package auth

type Method interface {
	// Authenticate returns nil if r has no credential of this method.
	// Otherwise the result is final, and no other method is asked.
	Authenticate(r *http.Request) *Result
	// Strip removes every credential of this method from a request to a box.
	Strip(h http.Header)
}

type Result struct {
	Identities []Identity
	Err        error // the credential is this method's, but is not valid
	// Ambient is set if browsers add the credential by themselves. The proxy
	// then refuses requests that another origin started.
	Ambient bool
}

type Identity struct {
	ID     string   // "token:<its hash>", "oidc:alice@example.com"
	Groups []string // "oidc-group:dev"
}

// LoginMethod is a Method that browsers can sign in with.
type LoginMethod interface {
	Method
	Name() string  // in URLs
	Label() string // on the login page
	// Field is the form field that the login page asks for, and posts to
	// ServeLogin. If it is empty, the page has a link to ServeLogin instead.
	Field() string
	// ServeLogin answers below /__cradle/login/<name>/ on the root domain, as
	// often as it needs to. It calls done once it knows who it is, and until
	// when. If it returns an error, it has answered nothing, and the visitor
	// sees the login page with the error.
	ServeLogin(w http.ResponseWriter, r *http.Request, done func(Identity, time.Time)) error
}
```

- The first method that returns a result decides, also if the result is an error.
- The proxy calls `Strip` of every method for every request that it forwards, also for public ports. A box therefore never gets a credential of the proxy, also if another method decided. It still gets all others, because a box can have a login of its own.
- The order is that of the arguments of `proxy.New(cache, sessions, methods...)`. Sessions come last, so a token in a header counts before a cookie.
- A request is allowed if a grant matches any of the identities.

What a client gets that isn't allowed:

| The request | A browser that opens a page | Any other client |
| :--- | :--- | :--- |
| No method returned a result | is sent to the login page | `401` |
| A result with an error | `401` | `401` |
| A session, but no grant matches | the login page | `403` |
| Another method's credential, but no grant matches | `403` | `403` |

The login page looks at the session on the root domain. If a grant matches one of its identities, the page signs the browser in to the box and goes on by itself. If none matches, it says so and offers the methods.

An ambient credential is refused if another origin started the request, except to open a page. A box's page is another origin than the root domain, and than any other box's page. On the root domain, a `POST` that has neither `Sec-Fetch-Site` nor `Origin` is refused as well.

Below `/__cradle/login/`, the proxy does this check for every request, also for those without a credential, and before it calls `ServeLogin`. The login page can't be shown in a frame.

### Sessions

Sessions are a method, and every `LoginMethod` uses them. After `done`, the proxy sets a session cookie on the root domain. It then sends the browser to the box's hostname with a one-time ticket, which becomes a cookie for that hostname only. For both cookies:

- A cookie contains identities, each with its end, instead of tokens. It has several if the browser signed in more than once.
- The proxy encrypts it with a key that it keeps in its state directory. The hostname is authenticated with it, so a cookie is only valid for the hostname that it was made for.
- A cookie that has ended or can't be decrypted counts as none. The browser is sent to the login page.

The proxy keeps where the browser wants to go in a cookie of its own while a `LoginMethod` works, so that no method has to pass it on.

### Grants

```go
type Grant struct {
	To       string // an identity's ID or one of its groups
	Action   string // "open", or one for the plugins' pages: "approve" or "admin"
	Endpoint string
	Tenant   string
	Box      string // "": all of the tenant's
	Port     string // "": all of the box's
	Expires  time.Time
}
```

A grant for a port needs the port to be exposed at its endpoint, and is deleted with it. A token is deleted with its last grant.

`cradle token create` makes a token and its grant at once. `--allow approve` replaces `--approve`. With another method, a grant is made on its own:

```sh
cradle grant add oidc:alice@example.com web app
cradle grant add oidc-group:dev --tenant default --allow approve
```

New tokens start with `cradle_`, so that the token method recognizes its own, also if they are wrong or expired. `token:3` in a command means the token with that number. The grant has the token's hash, which is never used again.

A session from a token can do only what the token's grants allow. Deleting a token deletes all of its grants, and expiring it expires them, so the sessions from it end as well.

### OIDC

OIDC isn't part of this work, but the interface must support it. It would be one package and one more argument of `proxy.New`:

| OIDC needs | It gets |
| :--- | :--- |
| To send the browser to the provider, and a fixed callback URL | `ServeLogin`, with `/__cradle/login/oidc/callback` on the root domain. |
| To keep `state`, `nonce` and the PKCE verifier between the two requests | A short-lived `__Host-` cookie of its own. The prefix needs `Path=/`, and stops a box from setting the cookie. |
| To go on to the box after that | Nothing. The proxy keeps where the browser wants to go. |
| A session after that | `done`, with the time when the session ends. |
| To map people and groups to boxes | `Identity.ID` and `Groups`, and grants for them. It uses an email address only if the provider says it is verified. |
| A client secret, and access to the provider | It runs in `cradle-proxy`, which has internet access and no privileges. |

It should use `github.com/coreos/go-oidc` to check ID tokens. Removing someone from a group takes effect when their session ends. Removing a grant takes effect with the next refresh of the state (see below). Connections that are already open stay open.

## Links

The proxy and the edge become one program, `cradle-proxy`. It gets everything about boxes from a source:

```go
package link

type Source interface {
	// State has the exposed ports, the grants, and the hashes of the tokens.
	State(ctx context.Context) (State, error)
	// Dial connects to a port that State had. It fails if the port's number
	// changed since, or if it was public and no longer is.
	Dial(ctx context.Context, p Port) (net.Conn, error)
	// Pages is a connection to the plugins' pages, for one HTTP request of who.
	Pages(ctx context.Context, who []auth.Identity) (net.Conn, error)
}

// Serve answers for src on every connection of ln.
func Serve(ln net.Listener, src Source) error

// NewClient is a Source that asks over connections from dial.
func NewClient(dial func(context.Context) (net.Conn, error)) Source
```

The proxy refreshes `State` every **5 seconds**, and stops using a source that hasn't answered for **15 seconds**. A change therefore takes effect within 5 seconds, or 15 if the source doesn't answer. If the proxy doesn't find a hostname, a token or a grant, it refreshes at once, but at most once a second. A new token therefore works immediately.

A page needs a method's result, like a box does, and the check for other origins. The daemon decides whether one of the identities may see it, and answers `403` if none may. The proxy then does the same as if no grant matches: a browser that opens a page gets the login page, which doesn't go on by itself.

A transport is a `net.Listener` on one side and a dial function on the other:

| Transport | Listener | Dial |
| :--- | :--- | :--- |
| Unix socket | The socket. | Connects to it. `Source.Dial` passes the box's connection as a file descriptor. |
| Tunnel | A yamux session over mutual TLS. | Opens a stream in the session. `Source.Dial` copies the data. |

Each link's socket has a group of its own, and each `cradle-proxy` process runs as a user in the group of only the links that it uses. A relay that was taken over can therefore not open the link that has `Pages`.

Either side of the tunnel can open the TCP connection, so the internal host still connects to the VPS. One protocol replaces the broker's and the tunnel's.

### Sites

A proxy serves sites. A site is a root domain and the source behind it:

```sh
# one host
cradle-proxy serve --site boxes.internal=unix:/run/cradle/links/local.sock

# internal host
cradle-proxy relay unix:/run/cradle/links/public.sock vps:7443 --peer sha256/...

# VPS
cradle-proxy serve --tunnel :7443 --peer home=sha256/... --site home.example.com=peer:home
```

Each source has a domain of its own, and a proxy refuses to start if one site's domain is below another's. Hostnames, grants, sessions and pages of two sources therefore never collide. This replaces merging sources, and the rule for which one wins.

### Endpoints

An endpoint is a site as the daemon sees it: a name and a URL. The daemon serves one link for each, with only that endpoint's rules:

```sh
cradle daemon --endpoint local=https://boxes.internal --endpoint public=https://home.example.com
```

No code compares an endpoint's name:

- The first `--endpoint` is the default of `cradle expose` and `cradle token create`. With `--allow approve` or `admin`, the default is the endpoint of `--pages`.
- `--pages <endpoint>` is where plugins serve their pages. The links of the others refuse `Pages`. Without `--pages`, there are none. The approval page is therefore not on the internet unless you say so. The NixOS module uses the endpoint of `proxy.domain`, if that is set.

This removes `MultiBackend`, `TunnelBackend`, `Connector`, `/v1/endpoints`, the attach and detach calls, and every `Edge` and `Peer` field.

### What changes

- The tunnel has a port of its own. It no longer shares **443** with the proxy.
- Two hosts can't share one root domain on a VPS. Each needs its own, such as `home.example.com`.
- The domain is set on both hosts, instead of being learned from the VPS.
- `cradle edge status` is removed. The proxy logs its sessions.
- The daemon believes the proxy about who approves a request. Before, it checked the approver's token itself. A proxy that was taken over could approve only after an approver visited it, because it saw their token. Now it can approve at any time. With OIDC, only the proxy sees the login. This applies only to the proxy of the `--pages` endpoint.
- A valid token in `Authorization` that has no grant for the box is refused, also if the browser has a session. Before, the session was used.
- The URLs of an endpoint are shown also while its relay isn't connected. If a port has several URLs, those outside `.internal` come first, and then the order of `--endpoint` decides.
- Existing tokens and browser sessions stop working once.

## Order

Each step is one PR, and each one works on its own:

1. Move the misplaced helpers. Behavior doesn't change.
2. Add package `core`, `Plugin` and the fx chain, with `Objects` and `Boxes`. Credentials and metrics become plugins.
3. Add the firewall. Exposed ports become rules.
4. Add links, sites and endpoints. `cradle-proxy` replaces `cradle proxy` and `cradle edge`. Cookies still contain tokens, and tokens still have their scopes. `Pages` gets the identities of the visitor's tokens, and the daemon looks up which of them can approve.
5. Add methods, sessions and grants to the proxy module. The daemon looks for an `approve` grant instead.
6. Move access requests into the `mcp` plugin.
7. Move export and import.

The database formats change without a migration.

## Acceptance tests

1. No core package imports a plugin, and no plugin imports another one.
2. `fx.ValidateApp` passes for the chain without any plugins, and without each single one.
3. Without plugins, boxes run and routes work. Without methods, the proxy serves public ports and refuses all others.
4. A request with a wrong token is denied, also if a later method would accept it. A request without a credential of any method is denied. A box still gets an `Authorization` header that no method recognizes. It never gets a token or a session of the proxy, also not on a public port, or beside the credential that decided.
5. A grant for `open` can't approve a request, and one for `approve` can't open a port. A browser that signed in with one of each can do both.
6. A fake `LoginMethod` that redirects to a second server and back signs a browser in to two hostnames, and the browser ends up where it wanted to go. It needs no change to the proxy.
7. A session cookie of one hostname doesn't work on another one, or on another site. One that has ended leads to the login page.
8. If the box changes networks between a request and its approval, or the network is sealed, the approval fails. An unrelated change at the same time doesn't stop it.
9. If the daemon is killed during an approval, the request is approved or pending after the next start, and its rules match. If the change is saved but not applied, the request is approved.
10. A port that is removed and exposed again doesn't accept its old grants. This holds also if deleting them fails at first, or if a grant is added at the same time. A box that is removed and made again has no exposed port, no pending request and, after a purge, no credential.
11. The same tests pass for a link over a Unix socket and over a tunnel.
12. The VPS reaches only the ports of its endpoint, and has no approval page.
13. Renaming the endpoint `local` changes nothing but the name.
