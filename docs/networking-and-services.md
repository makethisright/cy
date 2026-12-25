# Networking, DNS, and Services

[The routes spec](specs/routes.md) has the design and its reasons. This page is about using it.

## Networks and Isolation

Each `cynetwork` creates an IPv4-only bridge (`cyn<number>`) with a `/24` subnet in `10.42.0.0/16`:

- The tenant's router uses `.1`.
- Boxes use `.3` through `.254` (**252** addresses).
- Boxes receive no IPv6 addresses, including link-local.
- The host has no IP address on the bridge (`addrgenmode none`), drops all input and forward traffic on `cyn*`, and does not forward between bridges.
- `nftables` pins every bridge port to its assigned MAC and IPv4 address so a box cannot spoof another address.
- A network without `Route=` is sealed: its boxes reach only each other, and it has no resolver.

## Routes

A `Route=` in a network or a service sends one DNS name, or everything else, to a service. `cyac attach` adds routes, and `cyac detach` removes them:

```sh
cyac attach dev nanogpt               # Route=nanogpt.cyac.internal service:nanogpt
cyac attach dev mullvad github.com    # Route=github.com service:mullvad
cyac attach dev direct                # Route=default service:direct
cyac attach service:mullvad direct    # a route of a service

cyac detach dev mullvad github.com
cyac detach dev mullvad               # all of dev's routes to mullvad
```

A name has one route, so attaching it to another service moves it. To move the `default` route, add `--replace`.

Changes apply to running boxes. Open connections stay open, except when an exit is added to or removed from the tenant's router, or `direct` changes. This includes the first and last route to `direct`. The router then restarts, and connections through it break. After the first or last route of a network, its boxes also need `cyac restart`; the command lists them.

What no route allows is dropped. A network with only name routes has an allowlist: other names don't resolve, and other addresses are unreachable. If a service is down, traffic to it is dropped and never takes another route.

Each tenant has one router, a network namespace (`cyrt-<tenant>`) that `cyrouter@<tenant>` creates. It drops traffic to private, CGNAT, link-local (cloud metadata), Azure WireServer (`168.63.129.16`) and special-use ranges, and between networks.

A routed name resolves to a virtual IP in `198.18.0.0/15`. The router sends it to the service, or translates it to the name's real address and sends it out of the exit.

A name route is not enforced on a network that also has a `default`: a client that finds the name's real address without the router's resolver uses the `default` exit.

## Access Requests

An agent in a box can ask for more names. The daemon has an MCP server for each running box, which works without a network. `cyac-init` connects to it over vsock:

```json
{"mcpServers": {"cyac": {"command": "/run/cyac/init", "args": ["mcp"]}}}
```

| Tool | Does |
| :--- | :--- |
| `list_access` | Shows the network's routes, the tenant's services, and the box's last requests. |
| `request_access` | Asks for up to **20** DNS names, with a reason. |
| `check_request` | Shows a request, and can wait for its decision. |

Approving a request adds the same routes as `cyac attach`, for **every box of the network**. A request can't move a name that already has a route, and a box in a sealed network can't request anything.

A box that was started by an older `cyac` needs `cyac restart` before it has `init mcp`.

### Approving in a browser

```sh
cyac token create --approve --note laptop
```

1. Open the printed login link once in each browser that approves.
2. When an agent shows a link such as `https://<root domain>/__cyac/requests/7`, open it.
3. Choose **Approve** or **Deny**.

The page also lists the routes that the tenant's networks have, and can revoke those that came from a request. `https://<root domain>/__cyac/requests` lists all pending requests.

An approver token opens no hosts, and a token for hosts can't approve. Don't store an approver token in a box: software there could then approve its own requests.

### Approving with a model

A tenant can have a decision model, which gets each new request with your rules:

```sh
cyac request policy set --model claude-opus-5-5 --prompt-file rules.md
cyac request policy show
cyac request policy rm
```

The model approves, denies, or leaves the request to a person. It does the last also if it fails or takes more than **45 seconds**. The daemon needs an Anthropic API key in the file `--model-key-file`, and access to the API from the host. It sends the API the request, the names of the network and its boxes, the network's routes, and your rules.

Software in the box writes the names and the reason, and can try to persuade the model. Write rules that are true for a name, such as "approve `*.debian.org`", and not for a purpose, such as "approve what is needed for builds".

### On the host

```sh
cyac request ls
cyac request approve 7
cyac request deny 7
```

[The access requests spec](specs/access-requests.md) has the design and its limits.

## Egress Audit

`cyac` records, for each box on a network with routes, the names it looks up and the connections it opens to addresses that it did not look up. The records are lines of JSON in `/var/log/cyac-egress/<tenant>/<box>.jsonl`, which only root can read:

```json
{"time":"2026-12-24T10:00:00Z","name":"github.com.","type":"A","addresses":["140.82.121.4"]}
{"time":"2026-12-24T10:00:07Z","address":"203.0.113.7","protocol":"tcp","port":443}
```

The second kind has no `name`. This lists all of them for a box:

```sh
jq -c 'select(.address)' /var/log/cyac-egress/default/web.jsonl
```

To drop these connections instead of only recording them, run `cyac network set <network> --egress enforce`, and restart the network's boxes. Check the records first: programs that contain fixed addresses, or that use DNS over HTTPS, stop working.

In both modes, the router rejects ports 53 and 853 to anything but its own resolver and names that have a route.

[The egress audit spec](specs/egress-audit.md) has the design and its limits.

## Services

A `cyservice` is a network namespace (`cysvc-<name>`) for systemd units that you write. `cyac` adds a drop-in to each `Unit=` that puts it in that namespace, with the router as its only way out and the router's resolver in `/etc/resolv.conf`. Everything else about the process is up to the unit: its sandbox, its secrets (`LoadCredential=`), its restarts.

In the examples below, `cyac`'s binaries are in `/usr/bin`. On NixOS, use `${config.services.cyac.package}/bin`.

Don't enable these units. The routes that lead to a service start it, and without its `cyservice` a unit runs in the host's namespace.

There are two kinds:

- **An exit** has `Exit=<interface>` and forwards packets out of an interface that one of its units creates. It can be a `default`.
- **Any other service** accepts connections on the virtual IPs of the names routed to it. It sees the box's own address as the source.

The services' own `Route=` lines say where their traffic goes, so services can be chained.

### `direct`

`service:direct` is the exit through the host. It exists in every tenant. The host masquerades its traffic (`cygw*` interfaces in `10.42.254.0/24`) and drops the same private ranges as the router. To limit it to one host interface or change its resolver, create a service called `direct`:

```sh
cyac service new direct --uplink eth0 --dns 192.168.1.1
```

### WireGuard

`cyac-wg` creates a WireGuard interface from a `wg-quick` file. It adds no routes, because `cyac` does.

```sh
cyac service new mullvad --unit mullvad.service --exit wg0 --dns 10.64.0.1
cyac attach service:mullvad direct
```

```ini
# mullvad.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/cyac-wg up wg0 %d/conf
ExecStop=/usr/bin/cyac-wg down wg0
LoadCredential=conf:/etc/wg/mullvad.conf
DynamicUser=yes
AmbientCapabilities=CAP_NET_ADMIN
CapabilityBoundingSet=CAP_NET_ADMIN
```

- IPv4 `Address=` and `MTU=` entries are applied; IPv6 addresses are skipped.
- `DNS=` in the file is ignored. Set it with `cyac service set <service> --dns`.
- Hooks (`PreUp=`, etc.), `Table=`, and `SaveConfig=` are rejected.
- The encrypted packets follow the service's own routes. A public endpoint needs `Route=default service:direct`.
- Two interfaces must not use the same key.

### `cyac-inject`

`cyac-inject` is a reverse proxy that adds one header (default `Authorization`) from a file to each request. It strips `X-Forwarded-*` headers, replaces any box-supplied value for the target header, and streams responses (`FlushInterval: -1`). Defaults are `-listen :8080` and `ReadHeaderTimeout: 30s`.

```ini
# nanogpt.service
[Service]
ExecStart=/usr/bin/cyac-inject -listen :80 -upstream https://nano-gpt.com/api/v1 -value-file %d/key -prefix "Bearer "
LoadCredential=key:/var/lib/secrets/nanogpt
Restart=on-failure
DynamicUser=yes
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
MemoryMax=64M
```

To enable it:

1. Write the unit as `/etc/systemd/system/nanogpt.service`, and run `systemctl daemon-reload`.
2. Run `cyac service new nanogpt --unit nanogpt.service`.
3. Run `cyac attach service:nanogpt direct`, so that it can reach its upstream.
4. Run `cyac attach dev nanogpt`. This also starts the unit.
5. Call `http://nanogpt.cyac.internal/...` from a box on `dev`.

`cyac-inject` reads `-value-file` once at start; restart its unit after updating the secret.

## DNS

`cydns@<tenant>` runs `cyac dns <tenant>` unprivileged (`DynamicUser=yes`) in the router's network namespace, and serves port **53** over UDP and TCP on every leg. It has two helpers with `CAP_NET_ADMIN`: `cymap@<tenant>` sets the real address behind a virtual IP, and `cyegress@<tenant>` runs the [egress audit](#egress-audit).

- The daemon writes a zone file per tenant to `/run/cyac-dns/<tenant>.json`, which `cyac dns` rereads at most once per second.
- Answers depend on the client's source address. A client resolves the names it has routes for, and a box also `<name>.cyac.internal` for the boxes on its own network. Unknown sources are refused.
- Other names go to the resolver of the client's `default` exit, through that exit. Without a `default`, they are refused.
- An exit's resolver is its `DNS=` (defaults to **1.1.1.1** and **1.0.0.1**).
- A box's `/etc/resolv.conf` contains only `nameserver <DNS>`. `Domains=cyac.internal` is written to `/etc/systemd/network/10-cyac.network`, so bare `<name>` works only if `systemd-networkd`/`systemd-resolved` handle DNS.
- `cydns` caches forwarded `NOERROR` and `NXDOMAIN` replies per exit (up to **4096** entries, **1-hour** max TTL, **30s** default TTL).
- On upstream failure, `cydns` serves stale cache entries for up to **1 hour**.
- Forwarded queries retry UDP twice (**2s** each) and fall back to TCP on truncated replies. Concurrency is capped at **256** for each of UDP and TCP, and per client at **32** UDP queries and **16** TCP connections.

## Migrating from `cygateway`

Before routes, networks attached gateways and container services. `cyac` can't [import](configuration.md#upgrading-from-configuration-files) those files. Before you upgrade, run `systemctl stop 'cybox@*' 'cyservice@*' 'cynetwork@*' 'cygateway@*' cyac.target` and change the files as in the table. After the upgrade, restart `cyac daemon`, and run `systemctl start cyac.target`. If boxes ran under `runc` or `runsc`, also follow [those steps](boxes-and-runtimes.md#upgrading-from-runc-or-runsc). If a `cygateway` file is left, the daemon exits with an error. `systemctl --failed` lists the imported objects that still have errors.

| Before | After |
| :--- | :--- |
| `cygateway` with `Kind=direct` | Delete the file. `DNS=` and `Uplink=` go in `direct.cyservice`. |
| `cygateway` with `Kind=wireguard` | Delete the file. Add a `cyservice` with `Unit=` and `Exit=wg0`, and [a unit](#wireguard) |
| `Attach=gateway:<name>` | `Route=default service:<name>`, or `service:direct` |
| `Attach=service:<name>` | `Route=<name>.cyac.internal service:<name>` |
| `cyservice` with `Image=`, `Exec=`, `Secret=` | A `cyservice` with `Unit=`, and a unit with `ExecStart=` and `LoadCredential=` |

A tenant that had two `direct` gateways with different `Uplink=` or `DNS=` needs a second service with `Kind=direct`.

The disks of the old container services stay until you run `zfs destroy -r $CYAC_ZFS/services`.
