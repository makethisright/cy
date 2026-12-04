# Networking and DNS

Each network is a bridge, `cyn<number>`, with the gateway's
leg on `.1` and its services and boxes anywhere from `.3` to `.254`,
from one pool. The host has no address on it, not even an IPv6
link-local one, and drops anything that reaches it there anyway. Every port on the bridge is pinned by nftables to its machine's MAC and IPv4 address, so a
box can't take another's address, and a box's address is its identity.
The host forwards nothing between the bridge and anything else; the only
ways out are the ones the network attaches.
Networks are IPv4-only: boxes get no IPv6 address at all, not even
link-local.

## Gateways

A gateway is a netns whose firewall forwards its legs out of its uplink
and nowhere else, and never to private, CGNAT, link-local (cloud metadata)
or other special-use ranges, nor to cyac's own `10.42.0.0/16`. A direct
gateway has a /31 to the host in `10.42.254.0/24`, which the host
masquerades out of its default route (or only `Uplink=`). A WireGuard
gateway reads a wg-quick file, the kind a VPN provider hands out, from
its `Config=`. The file stays root's and outside the Nix store: the unit
loads it with `LoadCredential=` on every start, and the private key goes
to `wg setconf` on stdin, never to disk. The interface is created and
configured in the host netns, so its encrypted packets use the host's
routes and an `Endpoint=` hostname resolves with the host's DNS, then
moved into the gateway, where the tunnel is the only route. The file's
IPv4 `Address=`es go on the tunnel (networks are IPv4-only, so IPv6 ones
are skipped) and its `MTU=` on the interface. `DNS=` in the file is
wg-quick's, for resolvconf: if it has one, the `.cygateway` needs a
`DNS=` too, which cyac dns forwards to. Hooks (`PreUp=` and the like),
`Table=` and `SaveConfig=` are refused. A network without a gateway is isolated: its boxes
reach each other and its services, and nothing else.

## Services

A service gets a netns with a leg on every network that attaches it, on
an address from that network's pool, and a /31 into its own gateway in `10.42.255.0/24`
as its default route. The netns forwards nothing, and the container gets neither `CAP_NET_ADMIN` nor `CAP_SYS_ADMIN`, so a box can
reach the service but never route through it. `Secret=` files reach the
container through the unit's `LoadCredential=`, at `/run/secrets/<NAME>`;
cyac itself never reads them.

## DNS

`cydns@<gateway>` runs `cyac dns` unprivileged in the gateway's
netns, where boxes reach it on their network's `.1`, and it answers for `<name>.cyac.internal` (boxes search that zone, so
`<name>` works too) from the conf files, for the network's boxes and the
services it attaches; every network has its own resolver, so a service on
several networks resolves to its address in each. Everything else is forwarded from inside the
network's gateway, to its `DNS=` or 1.1.1.1, so a box can only resolve what
its packets could reach. A network without a gateway gets no answers for outside
names.
