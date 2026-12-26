# Daemon, Proxy, and Authentication

## Daemon and CLI

`cradle daemon` serves the HTTP-over-Unix-socket API (`internal/api`), keeps the [state](configuration.md) and writes the systemd units, manages grants, tokens and credentials, tracks supervisor states, and serves each endpoint's ports to its proxy. Every **5 seconds**, it syncs `/run/cyac/box.json` and credentials into running boxes, and starts the [MCP server](networking-and-services.md#access-requests) of boxes that have none. It locks `/var/lib/cradle`. A restart of the daemon leaves kernel state and running units untouched, so boxes stay running.

- **Daemon flags**:
  - `--endpoint <name>=https://<domain>[:<port>]`: serve exposed ports there (repeatable; the first is the default). Without one, boxes run, but no port can be exposed.
  - `--link-group <endpoint>=<group>`: the group that can use the endpoint's socket, `/run/cradle/links/<endpoint>.sock` (root only without it).
  - `--pages <endpoint>`: the endpoint with the [page for approving access requests](networking-and-services.md#access-requests) and the [admin panel](admin-panel.md). Without `--pages`, neither page is served.
  - `--group`: the API socket's group.
- **CLI commands** talk to `$CRADLE_SOCKET` (default `/run/cradle/cradle.sock`).
- `cradle start` and `cradle stop` call `systemctl start|stop cradle-box@<name>`. `cradle kill` ends the VM first, and then calls `systemctl stop`.
- `cradle exec` and `cradle console` upgrade the HTTP connection to a raw terminal stream.
- Unit logs appear in `journalctl -u cradle-box@<name>`; daemon API logs appear in `journalctl -u cradle`.
- `cradle completion bash|zsh|fish|powershell` queries the daemon socket for live completions.

### Socket Permissions

The API socket is created with mode **0600** (root only). Passing `--group <g>` sets ownership to `root:<g>` with mode **0660** (the NixOS module creates group `cradle`). The API has no per-request authentication except `PUT /v1/state/{kind}/{name}`, which checks `SO_PEERCRED` (`uid == 0`, else **403**). Group members have daemon access equivalent to root.

Each endpoint has a socket of its own, `/run/cradle/links/<endpoint>.sock`, with only the ports, grants and token hashes of that endpoint. The NixOS module creates a group for each, `cradle-link-<endpoint>`, which only the unit of its proxy or relay is in.

## Reverse Proxy (`cradle-proxy`)

`cradle-proxy serve` runs an `httputil.ReverseProxy` on ports **80** and **443** (`--http-port` and `--https-port`) as an unprivileged user off all box networks. It serves sites. A site is a root domain and where its ports come from:

```sh
cradle-proxy serve --site boxes.example.com=unix:/run/cradle/links/local.sock
```

- **Proxy flags**: `--site` (required, repeatable), `--http-port`, `--https-port`, `--acme-email`, `--local-ca`, `--ca-cert`, `--ca-key`, `--state` (default `$STATE_DIRECTORY` or `/var/lib/cradle-proxy`), and `--tunnel`, `--key` and `--peer` to serve the [boxes of other hosts](remote-proxy.md).
- The domain and HTTPS port must be the same as in the daemon's `--endpoint`, which the links that `cradle` prints come from.
- It asks the source of each site every **5 seconds** for the exposed ports, the grants, and the SHA-256 hashes of active tokens. It stops using a source that hasn't answered for **15 seconds**.
- For each new backend connection (pooled up to **16** idle connections per host, **90s** idle timeout), the daemon opens the target socket inside the box over vsock and passes the file descriptor over `SCM_RIGHTS`.
- It keeps certificates, and the key of its session cookies (`session.key`), in the `--state` directory. Without that key, everybody has to log in again.
- Exposed ports are stored in `/var/lib/cradle/state.db` (root-readable only).

### Exposing Ports

```sh
cradle expose web app=8000              # https://app.web.<domain> + image default labels
cradle expose --public web site=8788    # public port; app stays private
cradle unexpose web site                # remove one port
cradle unexpose web                     # remove all ports
```

- Each exposed port is served at `<name>.<box>.<root domain>`, covered by one `*.<root domain>` wildcard DNS record. Bare `<box>.<root domain>` returns **404**.
- Images may declare default ports with `cyac.nullvoid.space/expose.<name>=<port>` labels, read at seed time. CLI ports override matching labels.
- `--public` opens the specified ports to anyone. The proxy still strips its own credentials there. Running `expose` again without `--public` makes a port private.
- `/__cradle/` belongs to the proxy on every host, public ones included: nothing under it reaches a box. A private host answers its login handoff there and **404** for the rest.
- The root domain serves a splash page at `/`, login at `/__cradle/login`, [access requests](networking-and-services.md#access-requests) at `/__cradle/requests` and the [admin panel](admin-panel.md) at `/__cradle/panel` if it is the endpoint of `--pages`, `/ca.crt` on port **80** in local-CA mode, and **404** elsewhere.

### Timeouts, Security Headers, and Error Pages

- Server limits: `ReadHeaderTimeout` **10s**, `ReadTimeout` **30s**, `WriteTimeout` **30s**, `IdleTimeout` **2m**, `MaxHeaderBytes` **64 KiB**.
- Backend dial limits: **5s** vsock connect plus **10s** guest TCP dial; **30s** for the daemon's answer. `ResponseHeaderTimeout` is unset (unlimited for long polls).
- Requests that a grant lets through clear read and write deadlines to support uploads, streams, and WebSockets. Public hosts remain subject to the **30s** read and write timeouts.
- Unavailable boxes return **502 Bad Gateway** with an HTML page (auto-retrying every **10s** on `GET`) for browsers and plain text for scripts. Pages are self-contained, with inlined styles and fonts and no scripts, except for the admin panel, which has a stylesheet and a script on the same host (`internal/pages/web` and `internal/panel/web`, see [Nix and NixOS](installation.md#nix-and-nixos)).
- The proxy strips `X-Cradle-*`, `X-Exedev-Authorization`, its own cookies, and every `Authorization` header with a token that starts with `cradle_`, also a wrong or expired one.
- The proxy sets `Origin-Agent-Cluster: ?1` and `Vary: Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest`, and strips `Domain` from box `Set-Cookie` headers.
- Cross-origin requests authenticated by session or HTTP Basic return **403**.

## Grants and Tokens

A private port is open to an identity with a grant for it. An identity comes from a login method of the proxy. The only method so far is the token, which also works in request headers.

```sh
cradle token create web --note laptop                  # for a box, default 90d expiry
cradle token create web app --expires 12h              # for one port (also supports 30d, never)
cradle token create --tenant default                   # for every box of a tenant
cradle token create --allow approve                    # approves access requests, opens no hosts
cradle token create --allow admin                      # opens the admin panel, and no hosts
cradle token ls [web [app]]
cradle token expire <id> [<in>]
cradle token rm <id>

cradle grant add token:3 db                            # token 3 also opens box db
cradle grant ls [web [app]]
cradle grant rm <id>
```

- `cradle token create` makes a token with one grant for each `--endpoint`. Without `--endpoint`, it uses the daemon's first endpoint, or the `--pages` endpoint for `--allow approve` and `--allow admin`. `cradle grant add` gives it more. These end with the token at the latest.
- A grant with `--allow admin` is for a tenant's [admin panel](admin-panel.md). It opens no hosts and approves no requests by itself, but the panel has a shell in each box and can make ports public.
- `cradle grant add <method>:<who>` takes any identity, for login methods that are added to the proxy.
- A grant for a port needs the port to be exposed at that endpoint. `unexpose` deletes it, and so does an `expose` that moves the port to another endpoint. Exposing the port again doesn't bring the grant back. Grants for a box stay until `cradle rm --purge`, and a tenant with grants can't be removed.
- A token is deleted with its last grant.
- Grants and tokens are stored in SQLite at `/var/lib/cradle/tokens.db` (root, mode **0600**). The proxy receives only the grants of its endpoint, and SHA-256 hashes of tokens.

### Requests

The proxy looks for a token in `X-Cradle-Authorization` or `X-Exedev-Authorization` (`Bearer <token>` or bare `<token>`), then in `Authorization` (Bearer, or the HTTP Basic password), and then for a session cookie. The first one that it finds decides: a wrong token is refused, also if the browser has a session. An `Authorization` header without a `cradle_` token is not the proxy's, and is forwarded to the box. An app in a box can therefore not use HTTP Basic with a username or password that starts with `cradle_`.

| The request has | A browser that opens a page | Any other client |
| :--- | :--- | :--- |
| No credential | is sent to the login page | **401** |
| A wrong or expired token | **401** | **401** |
| A session without a grant | is sent to the login page | **403** |
| A token without a grant | **403** | **403** |

### Browser Login Flow

1. A browser follows the login link of a token, or is sent to the login page at `https://<root>/__cradle/login`.
2. The root domain remembers up to **8** identities in an encrypted session cookie. It redirects to the target host with a **1-minute** one-time ticket.
3. The target host exchanges the ticket for a session cookie of its own, which works on no other host. It lasts **30 days**, or until the token expires.
4. Removing a grant or a token takes effect within seconds, regardless of existing cookies. Connections that are already open stay open.

## TLS Certificates and Local CA

### Let's Encrypt (Default)

On-demand ACME certificates are issued on the first TLS handshake for an exposed host or the root domain. Handshakes for unknown names or without SNI return `unrecognized_name`. Port **80** serves only ACME challenges and HTTPS redirects. Let's Encrypt only connects to ports **80** and **443**, so on other ports use a local CA.

### Local CA (Offline Hosts)

Pass `--local-ca`, or pass both `--ca-cert` and `--ca-key`, to issue on-demand certificates from a local ECDSA CA instead of Let's Encrypt:

- With `--local-ca`, the first start creates a **10-year** CA in `<state>/ca` (directory mode **0700**, `ca.crt` mode **0644**, `ca.key` mode **0600**), name-constrained to the root domains of all sites.
- Leaf certificates stay in memory for **30 days** and renew **7 days** before expiry.
- Fetch `http://<root domain>/ca.crt` (or copy `<state>/ca/ca.crt`) and compare its fingerprint with `sha256=` in the proxy's startup log. `sha256sum` of the PEM file gives a different value, so use `openssl x509 -in ca.crt -outform der | sha256sum`.
- If a site is added or its root domain changes, delete `<state>/ca` to regenerate the CA. The proxy refuses to start with a CA that doesn't cover every site.
