# Objects and conf files

**Everything is a file.** cyac's only state is one ini file per object in
`/var/lib/cyac/conf`, named `<name>.<kind>`. There are four kinds:

- **cybox**: a box, a VM (or runc container) with its own disk, on one
  network.
- **cynetwork**: a bridge with a /24 in `10.42.0.0/16`. Boxes on the
  same network can reach each other; what else they reach is exactly what
  the network attaches: at most one gateway, and up to seven services.
- **cygateway**: a network namespace with one way out, either the host's
  own route (`Kind=direct`) or a WireGuard tunnel (`Kind=wireguard`).
- **cyservice**: a confined container that boxes reach on their network
  and that leaves through its own gateway, for things like a proxy that
  holds an API key the box never sees.

```ini
# out.cygateway
[Gateway]
Kind=direct

# dev.cynetwork
[Network]
Attach=gateway:out

# web.cybox
[Box]
Image=ghcr.io/boldsoftware/exeuntu
CPU=2
Memory=4G
Network=dev
DiskSize=25G
Autostart=yes
```

`cyac-generator`, a systemd generator, turns the files into units at boot
and on every `systemctl daemon-reload`: `cygateway@`, `cynetwork@`,
`cydns@` (socket and service), `cyservice@` and `cybox@`, each named after
its object, plus `cyac.target`, which starts every `Autostart=yes` box.
The units depend on each other (a box `Wants` its network, a network its
gateway), so systemd brings things up in order. Restarting a network or
gateway leaves the boxes and services on it running: when it comes back
it puts their ports and legs back, so nothing on it needs a restart.
Networks and gateways stay up until stopped (or `cyac.target` is). A
file that doesn't parse, or refers to something missing or broken, still
gets a unit, one that fails with the reason when started, so it shows up
in `systemctl status`.

Each unit runs `cyac run start|stop <kind> <name>`. That renders the
object into a plan, a list of `ip` and `nft` commands to bring it up and
another to take it down, and runs it. The down steps are recorded in
`/run/cyac-run` before anything runs, so a stop removes exactly what that
start created, even if the file changed in between. Boxes and services
then run in the foreground of their unit.

The full set of keys:

| Kind | Section | Keys |
|---|---|---|
| cybox, cyservice | `[Box]`, `[Service]` | `Image=` (required until it has a disk; a change reseeds it), `Root=keep` or `replace` (reseed when `Image=` changes; default: what the image's `cyac.nullvoid.space/root` label says, else replace), `Exec=` (replaces the image's `ENTRYPOINT`+`CMD`), `Env=KEY=VALUE` (repeatable), `WorkingDirectory=`, `User=`, `CPU=` (default 1), `Memory=` (default 1G), `DiskSize=` (default 10G), `Runtime=` (box: default `cloud-hypervisor`; service: default `runsc`, or `runc`) |
| cybox | `[Box]` | `Network=`, `Autostart=`, `Volume=/path` (repeatable; kept on the data disk, on top of the image's `VOLUME`s), `DataSize=` (default 10G, shared by all volumes) |
| cyservice | `[Service]` | `Gateway=`, `Port=` (required), `Secret=NAME:/abs/path` (repeatable) |
| cynetwork | `[Network]` | `Attach=gateway:<name>`, `Attach=service:<name>` (up to 7) |
| cygateway | `[Gateway]` | `Kind=direct` or `wireguard`, `DNS=`, and `Uplink=<host interface>` (direct) or `Config=<wg-quick file>` (wireguard) |

Nobody writes addresses into the files. Boxes and services find each
other by name in DNS, so every start hands each object in the conf a
lease, by kind and name, on the numbers that pick its addresses and
interface names: a network's /24, a gateway's uplink, a service's link
and its address on each network, a box's address. Leases live in
`/var/lib/cyac/leases/<pool>/<number>` and are sticky: an object keeps
its numbers across restarts and reboots, and keeps them while it still
runs even after its file changed or went away, so nothing new can take a
bridge or address that is still in use. Once an object is gone from the
conf and stopped, its numbers are free; a new owner gets one never used
before if there is one, otherwise the one freed longest ago.
