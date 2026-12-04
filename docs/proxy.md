# Proxy, tokens and box info

`cyac proxy` is an `httputil.ReverseProxy` on :80 and :443. It
runs as its own unprivileged user and is on no box's network: it gets
the exposed hosts and the hashes of live tokens from the daemon, over a second
unix socket (`/run/cyac/proxy.sock`, for the proxy's group only), and requests
a connection to a host from the daemon there. The daemon opens it from
inside the box, through cyac-init's agent on vsock in a VM or from the
box's netns under runc, and passes the socket over (`SCM_RIGHTS`), so it
never carries the traffic and the proxy can't reach anything but exposed
ports. A box under runsc can't be reached this way: gVisor takes eth0's
address over, so there is nothing to connect to from the host side. `cyac expose <box> [<name>=<port>...]` exposes named ports of a box, each
at `<name>.<box>.<root domain>`; the bare `<box>.<root domain>` serves
nothing. On top of those it exposes the image's default ports, from labels
`cyac.nullvoid.space/expose.<name>=<port>`, read when the disk is seeded; a port given on the command line wins over a label of the
same name. The root domain is the required `--domain` of both the daemon
and the proxy, and one
wildcard record, `*.<root domain>`, covers every host. Running `expose`
again replaces the box's ports. The root domain itself answers
`/` with a splash page; a request for any other host or path gets a 404.

## Box info

A running box finds its own names and exposed hosts in
`/run/cyac/box.json`, so programs in it (or a coding agent) can configure
apps for the hosts they are served at:

```json
{"name":"dev","domain":"example.com","internal":"dev.cyac.internal",
 "ports":{"pi":{"port":8787,"host":"pi.dev.example.com","url":"https://pi.dev.example.com/"}}}
```

The daemon writes it with `sh` through the same path as `cyac shell`, once
a box runs, within a few seconds of `expose` or `unexpose`, and again
every minute (a VM that reboots in place starts with an empty `/run`), so
it follows changes without a restart. It holds no tokens. `ports` is empty
until the box is exposed.

## Tokens

Every request must carry a token that covers its host, in
`X-Cyac-Authorization: Bearer` (or exe.dev's `X-Exedev-Authorization`), as
`Authorization: Bearer` or a basic-auth password, or as a cookie. An
`Authorization` header that isn't a token for the host is left for the
app, so an app with its own auth keeps it. A token
covers one named port (`<name>.<box>`), every port of a box, or every box
of a tenant. There is one tenant, `default`, for now; tenants will
separate users later. `cyac token create <box> [<name>]` or `cyac
token create --tenant` makes one, which expires in 90 days unless
`--expires` says otherwise (`12h`, `30d`, `never`); `--note` says what
it's for. `cyac token ls [<box> [<name>]]` lists the tokens that open
those hosts, each with its secret, a login link and the hosts it opens
now; `cyac token expire <id> [<in>]` stops one working (it stays listed),
and `cyac token rm <id>` removes it. `unexpose` removes the box's port tokens with its route; its box and tenant tokens stay. The daemon keeps them in sqlite at
`$CYAC_DIR/tokens.db` (root's, 0600), in plain (a `format` column leaves
room to hash them later); the proxy only ever gets their SHA-256. Tokens
made before the token store are not carried over: make new ones with
`cyac token create`.

## Browser login

Browsers log in on the root domain, never on a box's host:
`https://<root>/__cyac/login?token=…` (the link `cyac token` prints), or
the page a browser without a token is redirected to, which prompts for one
(no basic-auth prompt). The root keeps the tokens it was given in its own
cookie, and sends the browser on to the host it came from with a
one-time ticket, which that host exchanges for a cookie of its own. So one
box or tenant token signs a browser into every host it covers, one
redirect per host, while every cookie stays on its own host
(`__Host-`): no box can read, set or shadow another's, and nothing under
the root that isn't cyac ever gets one. A host's cookie lasts 30 days, or
until its token expires if that is sooner; a token that is removed or
expired stops working within seconds, cookie or not. A box that doesn't
answer gets a "box unavailable" page that retries every 10 seconds. Scripts get plain text
for both. The pages load and run nothing (one inlined font, Inter Bold,
with its licence next to it in `internal/proxy/pages`). The proxy strips its own credentials and
any inbound `X-Cyac-*` headers before forwarding. Let's Encrypt
certificates are requested on demand, at the first TLS handshake for an
exposed host or the root domain and never for anything else; :80 only
answers ACME challenges and redirects to HTTPS. Clients get 10s to send headers and 2 minutes
idle; a box gets 5s to accept a connection and a minute to start
answering. Bodies have no deadline, so uploads, streams and websockets
work. Routes are kept in `$CYAC_DIR/routes`, readable by root only.

## Local CA

A host without internet access can't reach Let's Encrypt;
`cyac proxy --local-ca` issues the same on-demand certificates from a local
CA instead (`internal/localca`). On first start it makes an ECDSA CA in
the proxy's state dir, `/var/lib/cyac-proxy/ca` (`ca.crt`, and `ca.key` at 0600), valid for ten years and
name-constrained to the root domain, so trusting it does not extend to
any other domain. `--ca-cert` and `--ca-key` use your own CA instead. Leaves last 30
days, live only in memory and are reissued a week before they expire. To
trust the CA, fetch `http://<root domain>/ca.crt` (:80 serves it there and
still redirects everything else to HTTPS) and check its SHA-256 against
the one the proxy logs at start, or copy `/var/lib/cyac-proxy/ca/ca.crt`.
If the root domain changes, delete that `ca` directory to make a new CA.
