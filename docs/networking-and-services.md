# Networking, DNS, and Services

## Networks and Isolation

Each `cynetwork` creates an IPv4-only bridge (`cyn<number>`) with a `/24` subnet in `10.42.0.0/16`:

- The attached gateway uses `.1`.
- Boxes and services share `.3` through `.254` (**252** addresses).
- Boxes receive no IPv6 addresses, including link-local.
- The host has no IP address on the bridge (`addrgenmode none`), drops all input and forward traffic on `cyn*`, and does not forward between bridges.
- `nftables` pins every bridge port to its assigned MAC and IPv4 address so a box cannot spoof another address.
- A network without a gateway is sealed: its boxes reach only each other and attached services.

## Gateways

A `cygateway` runs in its own network namespace. Its firewall forwards traffic from attached network legs and service `/31` legs (`10.42.255.0/24`) only out of its uplink. It drops traffic to private, CGNAT, link-local (cloud metadata), Azure WireServer (`168.63.129.16`), special-use ranges, and `10.42.0.0/16`.

### Direct Gateway (`Kind=direct`)

Creates a `/31` link to the host (`cygw*`) in `10.42.254.0/24`. The host masquerades traffic out of its default route, or restricts it to `Uplink=` when set, and duplicates the private-range drop with a port **53** exception for `DNS=`.

### WireGuard Gateway (`Kind=wireguard`)

Reads a `wg-quick` file from `Config=`:

- The systemd unit loads the file via `LoadCredential=`, keeping it outside the Nix store, and pipes the private key to `wg setconf` on stdin.
- `cyac` creates the interface in the host namespace so encrypted packets use host routes and `Endpoint=` resolves with host DNS, then moves it into the gateway namespace as the sole route.
- IPv4 `Address=` and `MTU=` entries are applied; IPv6 addresses are skipped.
- If the file sets `DNS=`, the `.cygateway` file must also set `DNS=` for `cyac dns`.
- Hooks (`PreUp=`, etc.), `Table=`, and `SaveConfig=` are rejected.

## DNS

One `cydns@<gateway>.service` runs `cyac dns <gateway>` unprivileged (`DynamicUser=yes`) inside each gateway's network namespace. It binds UDP and TCP port **53** on all interfaces in that namespace, serving attached network `.1` addresses and service `/31` gateway links. Gateway nftables blocks port **53** on the uplink, and `cydns` refuses unknown source IPs.

- `cyac run start` writes per-gateway zone files to `/run/cyac-dns/<gateway>.json`, which `cyac dns` rereads at most once per second.
- Answers are scoped by client source IP: a box resolves `<name>.cyac.internal` for its own network only, while a service resolves names across all networks that attach it.
- `/etc/resolv.conf` contains only `nameserver <DNS>`. `Domains=cyac.internal` is written to `/etc/systemd/network/10-cyac.network`, so bare `<name>` works only if `systemd-networkd`/`systemd-resolved` handle DNS.
- External queries forward from inside the gateway to `DNS=` (defaults to **1.1.1.1** and **1.0.0.1**).
- `cydns` caches forwarded `NOERROR` and `NXDOMAIN` replies (up to **4096** entries, **1-hour** max TTL, **30s** default TTL).
- On upstream failure, `cydns` serves stale cache entries for up to **1 hour**.
- Forwarded queries retry UDP twice (**2s** each), fall back to TCP on truncated replies, and cap concurrency at **256**.
- Sealed networks (no gateway) have no DNS resolver and resolve neither internal nor external names.

## Services (`cyservice`)

A `cyservice` is a confined container (default runtime **runsc**) that attaches to one or more networks and routes outbound traffic through its own `Gateway=` via a `/31` in `10.42.255.0/24`.

- Its namespace disables IP forwarding and installs an `inet svc` nftables table with a `forward` drop policy.
- Under `runc`, services run confined (`NoNewPrivileges`, no `CAP_SYS_ADMIN`, `CAP_NET_ADMIN`, `CAP_NET_RAW`, `CAP_MKNOD`, `CAP_SYS_CHROOT`, no writable cgroups, and no `/dev/net/tun`).
- `Secret=NAME:/abs/path` entries map to systemd `LoadCredential=` and appear read-only at `/run/secrets/<NAME>`. `cyac` does not read secret contents.
- A service builds its network legs on start; restart `cyservice@<name>` after attaching it to a new network.
- To reseed a service under an unchanged tag, stop the unit, and destroy its dataset with `zfs destroy -r $CYAC_ZFS/services/<name>`. A service that hasn't started since the dataset layout came in has its disk as `$CYAC_ZFS/services/<name>` and its image record as `$CYAC_DIR/services/disks/<name>.json`: remove both.

### Example: `cyac-inject`

`cmd/cyac-inject` is a reverse proxy service that adds one header (default `Authorization`) from a single-line secret file to each forwarded request. It strips `X-Forwarded-*` headers, replaces any box-supplied value for the target header, and streams responses (`FlushInterval: -1`). Defaults are `-listen :8080` and `ReadHeaderTimeout: 30s`.

```ini
# /var/lib/cyac/conf/default/nanogpt.cyservice
[Service]
Image=/var/lib/cyac/images/cyac-inject.tar
Exec=/bin/cyac-inject -listen :80 -upstream https://nano-gpt.com/api/v1 -value-file /run/secrets/key -prefix "Bearer "
Memory=64M
Gateway=out
Port=80
Secret=key:/var/lib/secrets/nanogpt
```

To enable it:

1. Add `Attach=service:nanogpt` to the target `.cynetwork` file.
2. Run `systemctl daemon-reload`.
3. Run `systemctl restart cyservice@nanogpt`.
4. Call `http://nanogpt.cyac.internal/...` from a box on that network.

`cyac-inject` reads `-value-file` once at start; restart the service after updating the secret. The NixOS module links the image to `/var/lib/cyac/images/cyac-inject.tar`; elsewhere, build it with `nix build .#cyac-inject-image`.
