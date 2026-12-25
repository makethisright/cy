# Routes and Services

Status: **implemented**. [Networking, DNS, and Services](../networking-and-services.md) explains how to use it.

This spec replaced `cygateway` and the container-based `cyservice` with one model:

- A network or a service has routes.
- A route sends a DNS name, or all other traffic, to a service.
- A service is a network namespace that runs one or more systemd units.

`cyac` owns names, routes, namespaces and box identity. systemd owns processes, sandboxing, secrets and state. `cyac` must not add a key for something a systemd unit can already express.

## Goals

- Chain services: a request gets an API key injected and then leaves through WireGuard.
- Run one WireGuard interface per tunnel, shared by all its clients in the tenant.
- Drop traffic when a hop is down. Never fall back to another path.
- Give a network an egress allowlist by name, on any port.
- Run services without images, disks or a container runtime.

Not in v1: wildcard names, routes on single boxes, HTTPS interception, per-box keys, IPv6, sharing a service between tenants. A box that needs its own policy gets its own network.

Services do not run from OCI images. Each service is built for this model, like `cyac-inject`.

## Configuration

These are the settings of the objects, in the format that `cyac` stored them in when this was written. [State and Units in the Daemon](state.md) replaced the files with a database and commands, and `cyac-generator` with the daemon.

```ini
# dev.cynetwork
[Network]
Route=nanogpt.cyac.internal service:nanogpt
Route=github.com service:mullvad
Route=default service:direct

# nanogpt.cyservice
[Service]
Unit=nanogpt.service
Route=default service:mullvad

# mullvad.cyservice
[Service]
Unit=mullvad.service
Exit=wg0
Route=default service:direct
```

| Kind | Key | Meaning |
| :--- | :--- | :--- |
| `cynetwork`, `cyservice` | `Route=<name>\|default service:<service>` | Repeatable. At most one route per name and one `default`. |
| `cyservice` | `Unit=<unit>` | A systemd service that runs in the namespace. Repeatable. A template instance is allowed. |
| `cyservice` | `Exit=<interface>` | The service forwards packets out of this interface. Without it, the service accepts connections. |
| `cyservice` | `DNS=<address>` | The resolver for lookups that leave through this exit. Default **1.1.1.1** and **1.0.0.1**. |
| `cyservice` | `Kind=direct`, `Uplink=<host interface>` | The built-in exit through the host. It has no `Unit=`. |

`service:direct` exists in every tenant. A `cyservice` called `direct` changes its `Uplink=` or `DNS=`. A `direct` service gets its host link and address lease only if a route uses it.

`cyac` must reject:

- a route to a service that doesn't exist in the tenant;
- a cycle of services;
- a `default` route to a service that is not an exit;
- two services with the same `Unit=`, in any tenant;
- `Kind=direct` with `Unit=`, `Exit=` or `Route=`;
- any other service without `Unit=`;
- `DNS=` on a service that is not an exit.

### No route means no access

`direct` always exists, but nothing uses it without a route. A network with no routes is sealed, as today.

A network with name routes and no `default` has an allowlist. It can reach those names and nothing else, and the resolver refuses every other external name:

```ini
[Network]
Route=github.com service:direct
Route=registry.npmjs.org service:direct
```

## Services

### Two behaviors, one kind

| | Accepts connections | Exit |
| :--- | :--- | :--- |
| Example | `cyac-inject` | `direct`, WireGuard |
| Receives | traffic to its virtual IPs | packets with real destination addresses |
| Sees the box's address | yes | yes |
| Usable as `default` | no | yes |
| Next hop | its own routes, for the new connections it opens | its own routes, for the tunnel's packets |

A service that accepts connections ends the box's connection and opens a new one. The router can't match the two, so the next hop belongs to the service and not to the box's route. Sending the same API through two different exits takes two instances of the injector. Both can use the same `mullvad`.

### The unit

The daemon writes a drop-in for each `Unit=` that contains only what connects it to the network. For `mullvad`, whose next hop is `direct` in the default tenant:

```ini
[Unit]
BindsTo=cyns@mullvad.service
After=cyns@mullvad.service cydns@default.service
Wants=cyattach@mullvad.service

[Service]
NetworkNamespacePath=/run/netns/cysvc-mullvad
BindReadOnlyPaths=/run/cyac-dns/mullvad.resolv.conf:/etc/resolv.conf
InaccessiblePaths=-/run/nscd -/run/systemd/resolve/io.systemd.Resolve
```

A network namespace doesn't isolate Unix sockets that have a path. Without the last line, glibc can send lookups to the host's `nscd` or `systemd-resolved`, and they bypass the service's routes. The line hides the `systemd-resolved` socket and not its directory, because `/etc/resolv.conf` can be a symlink into that directory.

`cyns@` writes the `resolv.conf` before the unit starts. Its only nameserver is the router's end of the service's link, so it never changes while the unit runs.

The unit's author is responsible for its sandbox, with two limits:

- `PrivateUsers=yes` removes the unit's capabilities in the service's namespace. A unit with `CAP_NET_ADMIN` must not use it.
- A unit that configures interfaces needs `AF_NETLINK` in `RestrictAddressFamilies=`.

Don't enable a service's unit yourself, such as with `WantedBy=`. The routes that lead to the service start it. If the `cyservice` is gone or invalid, the unit has no drop-in, and starting it runs it in the host's namespace.

A service must not depend on local state, so that a restart is always safe.

### Lifecycle

| Unit | Does |
| :--- | :--- |
| `cyrouter@<tenant>` | Creates the tenant's router, with every policy rule and an `unreachable` route in every exit's table. `Wants=cyattach@` for every service that a route leads to, so a router that was stopped gets its routes back. |
| `cydns@<tenant>` | Runs the tenant's resolver in the router. Active once it answers queries. |
| `cymap@<tenant>` | Runs the helper that installs mappings (see [Resolver](#resolver)). |
| `cyns@<service>` | Creates the namespace, its link to the router, its `resolv.conf` and its firewall. `Wants=` and `After=` the router. |
| `<Unit=>` | Runs the service, or creates the exit interface and stays active (`RemainAfterExit=yes`). |
| `cyattach@<service>` | Adds the route to the service in the router, and the route to the exit interface in the service's namespace. `BindsTo=` and `After=` every `Unit=` of the service. `PartOf=` and `After=` the router, so a router restart adds the routes again. |

`cyattach@` adds and removes only these routes. The policy rules and `unreachable` routes stay for the life of the router. When a service stops, open connections still match its `unreachable` route.

**Start.** `cynetwork@` has `Wants=cyattach@<service>` for each of its routes, and that pulls in the service's units. A service's units have `Wants=` and `After=` on `cyattach@` of each next hop, so a tunnel can resolve its `Endpoint=` through its own routes. Boxes don't wait for services: until a service is attached, its traffic is dropped.

**Stop.** When any unit of the service stops, systemd stops `cyattach@` first. The namespace stays, so the unit can start again without the router changing. A unit that creates an interface must therefore replace one that is left from a failed stop. Starting the unit again starts `cyattach@` again. Clients of the service don't restart.

A service that needs setup privileges uses two `Unit=` lines: a oneshot that creates the interface, and a confined daemon ordered after it. They must be separate units because every command of a unit can read all of its `LoadCredential=` secrets.

### Exit namespaces

`cyns@` prepares the namespace of a service with `Exit=`, before the interface exists:

- It enables IPv4 forwarding.
- It masquerades traffic that leaves through the exit interface. A WireGuard peer usually accepts only the tunnel's own address.
- It drops new connections that arrive from the exit interface.

### `cyac-inject`

The injector is a static host binary:

```ini
# nanogpt.service
[Service]
ExecStart=/usr/bin/cyac-inject -listen :80 -upstream https://api.nano-gpt.com -value-file %d/key -prefix "Bearer "
LoadCredential=key:/var/lib/secrets/nanogpt
Restart=on-failure
DynamicUser=yes
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
```

The unit should also have the sandbox settings that `cydns@` has. [Networking, DNS, and Services](../networking-and-services.md#cyac-inject) has a full example.

The box uses `http://nanogpt.cyac.internal` as its base URL. The key comes from `LoadCredential=` and never enters the credential store that boxes read from.

A public name can also be routed to an injector, but plain HTTP makes this unsafe as a default. If the box moves to a network without that route, `http://api.nano-gpt.com` sends its requests unencrypted over the internet. A `cyac.internal` name fails instead.

### WireGuard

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

`cyac-wg` is the current `wg-quick` parser as a small binary. It creates `wg0` inside the service's namespace, so the encrypted packets follow the service's own routes. WireGuard inside WireGuard is therefore one more route. It logs and ignores `DNS=` in the file: the resolver uses `DNS=` from the `cyservice`.

Each tenant that uses WireGuard has its own service, unit and key. Two interfaces must not use the same key: the peer keeps one endpoint per key, so they would interrupt each other. `cyac` doesn't read the key and can't detect this.

An endpoint on a private address doesn't work through `direct`, which drops private ranges.

## Router

Each tenant has one router: a namespace with one leg per network, one `/31` per service, and one uplink to the host per `direct` service. Services have no leg on a box network. Tenants have no router, resolver or service in common.

The router's firewall drops everything that no route allows, including traffic between two networks of the tenant. When the router restarts, it reattaches its legs, as gateways did. Each leg's MAC address is derived from its IP address, so boxes don't keep sending to the old one from their ARP cache.

- Attaching a service to another network does not restart it, because it uses one router link instead of bridge legs.
- Replies from a virtual IP pass through the router instead of a bridge, whose port pin would drop them.

The router rejects ports 53 and 853 from boxes to any other resolver, except names with a route. A client with a resolver of its own then fails at once.

The router must not translate source addresses between a network and a service. The bridge pins a box's source address, so a service can use it as the box's identity.

### Virtual IPs

Each pair of a name and a service in a tenant has a virtual IP from **198.18.0.0/15**, leased like other addresses. The router never forwards that range to the internet. Leasing per pair prevents collisions when two clients route one name to different services, or when two exits resolve it to different addresses.

| Route target | What the router does with the virtual IP |
| :--- | :--- |
| Accepts connections | Forwards it unchanged. `cyac` adds the address as local (`/32`) in the service's namespace. |
| Exit | Replaces it with the name's real address, and sends the packet to the exit. |

The service's namespace must accept only its own virtual IPs. With the whole range as local, the service couldn't connect to names that its own routes resolve to a virtual IP. A new route to a running service adds a `/32` and doesn't restart it. A router restart also removes the addresses of routes that are gone.

A mapping contains one real address, the first in the resolver's answer. The next lookup replaces it. A mapping doesn't expire, because the exit it uses never changes. A virtual IP that leads to an exit but has no mapping is unreachable, and the router resets TCP connections to it. After a router restart, a client that reuses an open connection then connects again, instead of waiting for a timeout.

Returning a virtual IP lets two names on one CDN address use different routes. It also ensures a box with a stale DNS cache hits a dropped address instead of its `default` route.

### Resolver

The resolver identifies its client by source address and applies that client's routes:

| Query | Answer |
| :--- | :--- |
| Name routed to a service that accepts connections | The virtual IP. |
| Name routed to an exit | Look up the real address through that exit, install the mapping, then answer with the virtual IP. |
| AAAA, HTTPS, SVCB or ANY for a routed name | No records. They could contain real addresses or ECH keys. |
| Other types for a name routed to a service that accepts connections | No records. |
| Other types for a name routed to an exit | Forward it through that exit. |
| `<box>.cyac.internal`, on the client's network | The box's address, as today. |
| `use-application-dns.net`, from a box | The name doesn't exist, so Firefox uses the system's resolver. |
| Any other name under `cyac.internal` | The name doesn't exist. It is never forwarded. |
| Any other name, client has `default` | Forward it through the `default` exit. |
| Any other name, no `default` | Refuse. |

`<service>.cyac.internal` needs a `Route=` like any other name. Config must be rejected if a network has a box and a route with the same `cyac.internal` name.

Each router has its own resolver, with one cache per exit. Virtual IP answers have a TTL of **5 seconds**, so clients trigger a new mapping soon after the router restarts. The resolver restarts with the router, so it never treats a lost mapping as installed. A cached answer may be used while the exit is down: the connection that follows is dropped.

The resolver selects the exit by binding its socket to the router's address on that exit's link. The router has a policy rule for each of those addresses. This needs no privileges.

The router's output firewall allows the resolver to reach only port **53** at each exit's `DNS=`, from that exit's link address. This `DNS=` address may be private, for example Mullvad's **10.64.0.1**. The private-range drop for clients still applies.

The resolver stays unprivileged. A separate helper installs mappings. It accepts only the virtual IP of a name routed to an exit, and an address that is not private. If it refuses or fails, the resolver answers with a server failure and not with the virtual IP.

The helper listens on a Unix socket that only root can open. The resolver's unit uses `OpenFile=`, so systemd connects to it and passes the connection. The resolver exits if it loses the connection, so that systemd restarts it with a new one.

### Packet rules

These rules prevent traffic from leaving through the wrong exit:

1. Routing for `198.18.0.0/15` and `10.42.0.0/16` comes before every other policy rule.
2. The exit is chosen when a connection starts and stored in its connection mark. Later packets use the mark, so a changed DNS mapping can't move a connection.
3. The mark applies only to packets in the connection's original direction. Applied to replies, it would send them back into the tunnel.
4. Every exit's routing table ends in an `unreachable` route.
5. In an exit's namespace, traffic from the router uses a table that contains only the exit interface and an `unreachable` route. If `wg0` disappears while its unit is active, packets are dropped and don't return to the router.
6. The private-range drop applies after address translation, in the router. A service can't change it.
7. `rp_filter` is off in the router, because the kernel's check does not follow these policy rules. The firewall accepts a new connection from a leg only if its source address belongs to that leg. It accepts replies by connection state. A reply from an exit carries an internet source address, and a reply from an injector carries a virtual address.

## Security

- **Isolation changes.** Services ran under gVisor. As units, they share the host kernel behind seccomp, capabilities and a dynamic user. This suits small programs we build ourselves. Untrusted code belongs in a box.
- **Units are trusted configuration.** Whoever can write a unit is root on the host. An image or an imported box must not be able to create or select one.
- **A name is not a tenant boundary.** Allowing a name on a shared CDN may allow other sites on that CDN through domain fronting.
- **A name route is not enforced on a network with a `default`.** A client that gets the real address another way, such as from its own resolver, uses the `default` exit. To enforce a route, omit `default`, or make `default` the stricter exit. `Egress=enforce` blocks addresses that a box didn't look up (see [Egress Audit](egress-audit.md)).

## Migration

This breaks the configuration format:

| Before | After |
| :--- | :--- |
| `cygateway` with `Kind=direct` | `Route=default service:direct` |
| `cygateway` with `Kind=wireguard` | `cyservice` with `Unit=` and `Exit=wg0` |
| `Attach=gateway:<name>` | `Route=default service:<name>` |
| `Attach=service:<name>` | `Route=<name>.cyac.internal service:<name>` |
| `cyservice` with `Image=`, `Exec=`, `Secret=` | a unit with `ExecStart=`, `LoadCredential=` |

This migration removes `cyservice` disks, reseeding, the `Confined` container mode, and the `runsc` runtime, which mainly ran services. The `runc` runtime goes too, so every box is a VM.

`cyac routes` keeps its meaning: the ports that boxes expose. v1 adds no command for `Route=`. A service's state is the state of its units, in `systemctl status`, and it no longer reports to the daemon.

## Kubernetes

The model must stay portable, but v1 doesn't include a port. This is a sketch, and the CNI rows need research:

| `cyac` | Kubernetes |
| :--- | :--- |
| Service process | A Deployment. It has no local state. |
| Setup unit, then confined daemon | An init container with `NET_ADMIN`, then an unprivileged container in the same pod |
| `LoadCredential=` per unit | A Secret mounted into one container |
| Box source address | Pod IP, if the CNI keeps it between pods |
| Name to virtual IP | Depends on the CNI or mesh |
| `default` through an exit pod | Depends on the CNI. Egress features often select a node and not a pod. |

To stay portable, a service must take its configuration from arguments and files. It must not call the `cyac` API or depend on the router's addresses.

## Acceptance tests

1. `box → nanogpt → mullvad`: the upstream receives the key and sees the tunnel's address.
2. A direct client and `nanogpt` use `mullvad` at the same time, with one WireGuard interface and one peer.
3. `github.com` through `mullvad` works on ports 22 and 443. Another name on the same address goes direct.
4. DNS queries for tunneled names reach the upstream resolver only from the tunnel's address, including on a host that runs `nscd`.
5. After `mullvad` stops, no packet or DNS query of its clients leaves another way, if they use the router's resolver. This includes a connection that was open.
6. Test 5 passes when `wg0` is deleted and the unit stays active.
7. After `mullvad` starts again, its clients recover without a restart.
8. A routed name that resolves to a private address is unreachable.
9. On a network without `default`, only routed names resolve, and real addresses are unreachable.
10. Two tenants each have a service called `mullvad`. Each uses its own tunnel, and stopping one doesn't affect the other.
11. Two networks route one name to different services. Each connection uses its own network's route.
12. An injector with only `Route=<upstream> service:mullvad` and no `default` reaches its upstream.
13. After a reboot, `box → nanogpt → mullvad` works without a manual start, with a hostname in `Endpoint=`.
14. After an injector is killed or the router restarts, clients recover without a restart.
15. Queries for unknown names under `cyac.internal` never reach an upstream resolver.
16. Tests 1 and 4 pass on a host where `/etc/resolv.conf` is a symlink into `/run/systemd/resolve`.
