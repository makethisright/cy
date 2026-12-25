# Egress Audit

Status: **implemented**.

[Routes](routes.md) enforces names only on a network without a `default` route. On any other network, a box can skip the resolver and connect to an address directly. This spec records those connections and can block them: a box may connect to an address only after it looked up a name that resolves to it.

## Goals

- Record which names each box looks up, and which addresses it connects to without a lookup.
- Optionally drop connections to addresses that were not looked up.
- Fail visibly when a client uses another resolver.

Not in v1: detecting suspicious patterns, alerts, reading TLS handshakes, a command to search the records.

## Configuration

| Kind | Key | Meaning |
| :--- | :--- | :--- |
| `network` | `Egress=audit\|enforce` | What happens to connections to addresses that were not looked up. `audit` (default) records and allows them. `enforce` records and drops them. |

`cradle` must reject `Egress=` on a network without routes. A change applies to a box when it starts again.

On a network without a `default` route, the router drops these connections in both modes. The records show the attempts.

## Rules at the box's port

Each box on a network with routes has two sets in its nftables table on the host (`table bridge cradle-box-<box>`):

| Set | Contains | Entries expire | Size |
| :--- | :--- | :--- | :--- |
| `resolved` | Addresses the box may connect to | **24 hours** after the last lookup or packet | **65,536** |
| `unresolved` | Address, protocol and port of other connections | **1 hour** after the first packet | **1,024** |

For each IPv4 packet from the box, after the rules that pin its source address:

1. Accept it if it is for the box's own network, a virtual IP, or multicast or broadcast. The router controls these, or they stay on the network.
2. Accept it if its destination is in `resolved`, and restart that entry's 24 hours. An open connection therefore stays allowed.
3. Add its destination to `unresolved`. Only the first fragment of a packet counts, because the others have no ports. The router reassembles packets, so it never forwards the others alone.
4. In `enforce` mode, drop it, except for ports **53** and **853**, which the router rejects.

The sets belong to the box's port, so a box starts with empty sets. Restarting the router doesn't affect them.

## Lookups

The resolver reports each answer for a box to a helper before it sends the answer:

1. It lowers every TTL in the answer that is longer than **12 hours**. An address therefore leaves the box's cache long before it leaves `resolved`.
2. It sends the helper the box's address, the name, the type and every IPv4 address in the answer, including the address hints of HTTPS and SVCB records.
3. The helper records the lookup, and then adds the public addresses to `resolved` or restarts their 24 hours. The record comes first, so that a box can't avoid it, for example by filling its set. A full disk doesn't stop lookups: the helper logs the error.
4. The resolver sends the answer.

If step 3 fails, or the answer has more than **64** addresses, the resolver answers with a server failure in `enforce` mode. In `audit` mode it logs the failure and sends the answer. The record of an answer with more addresses has the first 64, even if the box got a failure instead.

The helper writes the addresses for every answer, also if they are already in the set. A write takes about 50 microseconds, and nothing has to remember what a set contains when a box restarts. A failed write takes milliseconds, so after one, lookups of that box fail for a second without another try.

## The helper

`cradle-egress@<tenant>` runs on the host's network with `CAP_NET_ADMIN`, because the sets are on the host. It has no other privileges. Like `cradle-map@`, it listens on a socket that only root can open, and systemd passes the connection to `cradle-dns@`.

It finds the box by its address in the tenant's zone file, which root writes. The resolver can't name a table, another tenant's box, or an address that is not public.

## Records

Records are lines of JSON in `/var/log/cradle-egress/<tenant>/<box>.jsonl`. Only root can read them.

```json
{"time":"2026-12-24T10:00:00Z","name":"github.com.","type":"A","addresses":["140.82.121.4"]}
{"time":"2026-12-24T10:00:07Z","address":"203.0.113.7","protocol":"tcp","port":443}
```

- **Lookups.** The same answer is normally recorded at most once per hour. It can be recorded again after the helper restarts, or after the box got 4,096 other answers.
- **Unresolved connections.** The helper reads each `unresolved` set every **10 seconds**. The time is that of the first packet. The same destination is recorded at most once per hour, unless the helper restarts. Attempts in the last 10 seconds before a box stops can be missing, and so can those that don't fit in the set.
- **Limits.** A file that reaches **32 MiB** is renamed to `<box>.jsonl.1`, which replaces the previous one. Lookups of one box can use **200 bytes per second** on average, after a burst of **1 MiB**. The next record then has the number of lookups that are missing (`"missed"`). A box therefore can't push its records of the last day out by looking up random names, and never affects those of another box.

## Other resolvers

- The router rejects ports **53** and **853** from boxes, except to its own resolver and to names that have a route. TCP connections are reset and UDP gets an ICMP error, so a client fails at once and doesn't wait for a timeout.
- The resolver answers `use-application-dns.net` with "no such name", which makes Firefox use the system's resolver.
- DNS over HTTPS uses port 443 and is not blocked. Its lookups are unknown to the resolver, so the connections that follow appear as unresolved, and `enforce` drops them.

## Limits of this design

- **A lookup is not proof of intent.** Whoever controls a DNS name can point it at any address. The record then contains that name and address.
- **An address is not a name.** On a shared CDN address, a lookup of one name allows connections to all others.
- **Services are not audited.** Their units are trusted configuration.

## Acceptance tests

1. A connection to an address that was looked up works in both modes, and has no unresolved record.
2. A connection to any other address works in `audit` mode and is dropped in `enforce` mode. Both record its address, protocol, port and time.
3. Test 2 also holds for ICMP.
4. A query to another resolver on port 53 or 853 fails at once, over UDP and TCP, in both modes.
5. After a box restarts, addresses it looked up before are unresolved until it looks them up again.
6. After the router restarts, open connections and earlier lookups still work.
7. If the helper can't write to a set, lookups fail in `enforce` mode and work in `audit` mode.
8. A lookup of a public name that resolves to a private address adds nothing to `resolved`.
9. While one box looks up random names as fast as it can, lookups of another box take less than **20 milliseconds** longer at the 99th percentile.
10. A box that looks up random names doesn't remove its earlier records of unresolved connections, and a lookup is recorded even if the box's set is full.
11. The rules also apply if `br_netfilter` loads after the box started.
