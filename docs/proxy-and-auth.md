# Daemon, Proxy, and Authentication

## Daemon and CLI

`cradle daemon` serves the HTTP-over-Unix-socket API (`internal/api`), keeps the [state](configuration.md) and writes the systemd units, manages tokens and credentials, tracks supervisor states, and serves each endpoint's ports to its proxy. Every **5 seconds**, it syncs `/run/cyac/box.json` and credentials into running boxes, and starts the [MCP server](networking-and-services.md#access-requests) of boxes that have none. It locks `/var/lib/cradle`. A restart of the daemon leaves kernel state and running units untouched, so boxes stay running.

- **Daemon flags**:
  - `--endpoint <name>=https://<domain>[:<port>]`: serve exposed ports there (repeatable; the first is the default). Without one, boxes run, but no port can be exposed.
  - `--link-group <endpoint>=<group>`: the group that can use the endpoint's socket, `/run/cradle/links/<endpoint>.sock` (root only without it).
  - `--pages <endpoint>`: the endpoint with the [page for approving access requests](networking-and-services.md#access-requests). Without it, there is no page.
  - `--group`: the API socket's group.
  - `--model-key-file`: Anthropic API key for [decision models](networking-and-services.md#approving-with-a-model).
- **CLI commands** talk to `$CRADLE_SOCKET` (default `/run/cradle/cradle.sock`).
- `cradle start` and `cradle stop` call `systemctl start|stop cradle-box@<name>`.
- `cradle exec` and `cradle console` upgrade the HTTP connection to a raw terminal stream.
- Unit logs appear in `journalctl -u cradle-box@<name>`; daemon API logs appear in `journalctl -u cradle`.
- `cradle completion bash|zsh|fish|powershell` queries the daemon socket for live completions.

### Socket Permissions

The API socket is created with mode **0600** (root only). Passing `--group <g>` sets ownership to `root:<g>` with mode **0660** (the NixOS module creates group `cradle`). The API has no per-request authentication except `PUT /v1/state/{kind}/{name}`, which checks `SO_PEERCRED` (`uid == 0`, else **403**). Group members have daemon access equivalent to root.

Each endpoint has a socket of its own, `/run/cradle/links/<endpoint>.sock`, with only the ports and token hashes of that endpoint. The NixOS module creates a group for each, `cradle-link-<endpoint>`, which only the unit of its proxy or relay is in.

## Reverse Proxy (`cradle-proxy`)

`cradle-proxy serve` runs an `httputil.ReverseProxy` on ports **80** and **443** (`--http-port` and `--https-port`) as an unprivileged user off all box networks. It serves sites. A site is a root domain and where its ports come from:

```sh
cradle-proxy serve --site boxes.example.com=unix:/run/cradle/links/local.sock
```

- **Proxy flags**: `--site` (required, repeatable), `--http-port`, `--https-port`, `--acme-email`, `--local-ca`, `--ca-cert`, `--ca-key`, `--state` (default `$STATE_DIRECTORY` or `/var/lib/cradle-proxy`), and `--tunnel`, `--key` and `--peer` to serve the [boxes of other hosts](remote-proxy.md).
- The domain and HTTPS port must be the same as in the daemon's `--endpoint`, which the links that `cradle` prints come from.
- It asks the source of each site every **5 seconds** for the exposed ports and the SHA-256 hashes of active tokens. It stops using a source that hasn't answered for **15 seconds**.
- For each new backend connection (pooled up to **16** idle connections per host, **90s** idle timeout), the daemon opens the target socket inside the box over vsock and passes the file descriptor over `SCM_RIGHTS`.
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
- `--public` disables token checks for the specified ports while still stripping proxy credentials. Running `expose` again without `--public` makes a port private.
- `/__cradle/` belongs to the proxy on every host, public ones included: nothing under it reaches a box. A private host answers its login handoff there and **404** for the rest.
- The root domain serves a splash page at `/`, login at `/__cradle/login`, [access requests](networking-and-services.md#access-requests) at `/__cradle/requests` if it is the endpoint of `--pages`, `/ca.crt` on port **80** in local-CA mode, and **404** elsewhere.

### Timeouts, Security Headers, and Error Pages

- Server limits: `ReadHeaderTimeout` **10s**, `ReadTimeout` **30s**, `WriteTimeout` **30s**, `IdleTimeout` **2m**, `MaxHeaderBytes` **64 KiB**.
- Backend dial limits: **5s** vsock connect plus **10s** guest TCP dial; **30s** for the daemon's answer. `ResponseHeaderTimeout` is unset (unlimited for long polls).
- Token-authenticated (private) requests clear read and write deadlines to support uploads, streams, and WebSockets. Public hosts remain subject to the **30s** read and write timeouts.
- Unavailable boxes return **502 Bad Gateway** with an HTML page (auto-retrying every **10s** on `GET`) for browsers and plain text for scripts. Pages are self-contained, with inlined styles and fonts and no scripts (`internal/pages/web`, see [Nix and NixOS](installation.md#nix-and-nixos)).
- The proxy strips `X-Cradle-*`, `X-Exedev-Authorization`, and any `Authorization` header holding a valid cradle token.
- The proxy sets `Origin-Agent-Cluster: ?1` and `Vary: Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest`, and strips `Domain` from box `Set-Cookie` headers.
- Cross-origin requests authenticated by cookie or HTTP Basic return **403**.

## Tokens

Non-public hosts require a token scoped to the port (`<name>.<box>`), the box, or the tenant.

```sh
cradle token create web --note laptop                  # box-scoped, default 90d expiry
cradle token create web app --expires 12h              # port-scoped (also supports 30d, never)
cradle token create --tenant default
cradle token create --approve                          # approves access requests, opens no hosts
cradle token ls [web [app]]
cradle token expire <id> [<in>]
cradle token rm <id>
```

- Tokens are stored in SQLite at `/var/lib/cradle/tokens.db` (root, mode **0600**); the proxy receives only SHA-256 hashes.
- `unexpose` deletes port-scoped tokens for removed ports; box and tenant tokens remain.
- Requests may authenticate via `X-Cradle-Authorization` (`Bearer <token>` or bare `<token>`), `X-Exedev-Authorization` (`Bearer <token>` or bare `<token>`), `Authorization: Bearer`, HTTP Basic password, or cookie. An `Authorization` header that is not a valid cradle token is forwarded to the box.

### Browser Login Flow

1. A browser visits `https://<root>/__cradle/login?token=…` or is redirected to the root login page.
2. The root domain stores up to **8** tokens in its own cookie and redirects to the target host with a **1-minute** one-time ticket.
3. The target host exchanges the ticket for an isolated `__Host-` cookie valid for **30 days** (or until token expiry).
4. Expired or deleted tokens stop working within seconds regardless of existing cookies.

## TLS Certificates and Local CA

### Let's Encrypt (Default)

On-demand ACME certificates are issued on the first TLS handshake for an exposed host or the root domain. Handshakes for unknown names or without SNI return `unrecognized_name`. Port **80** serves only ACME challenges and HTTPS redirects. Let's Encrypt only connects to ports **80** and **443**, so on other ports use a local CA.

### Local CA (Offline Hosts)

Pass `--local-ca`, or pass both `--ca-cert` and `--ca-key`, to issue on-demand certificates from a local ECDSA CA instead of Let's Encrypt:

- With `--local-ca`, the first start creates a **10-year** CA in `<state>/ca` (directory mode **0700**, `ca.crt` mode **0644**, `ca.key` mode **0600**), name-constrained to the root domains of all sites.
- Leaf certificates stay in memory for **30 days** and renew **7 days** before expiry.
- Fetch `http://<root domain>/ca.crt` (or copy `<state>/ca/ca.crt`) and verify its SHA-256 against the proxy startup log.
- If a site is added or its root domain changes, delete `<state>/ca` to regenerate the CA. The proxy refuses to start with a CA that doesn't cover every site.
