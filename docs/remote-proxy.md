# A Proxy on Another Host

The ports of boxes can be served by a `cradle-proxy` on another host, such as a VPS in front of a host at home. The home host runs a relay (`cradle-proxy relay`), which connects to the VPS over mutually authenticated, post-quantum TLS 1.3. No port of the home host has to be reachable. The VPS reaches only the ports that are exposed at its endpoint.

```text
browser ──► VPS: cradle-proxy serve ◄── home: cradle-proxy relay ──► cradle daemon ──► box
```

## Endpoints

An endpoint is a root domain that the daemon serves ports at, with a name. The home host has one for its own proxy (`local` with the NixOS module) and one for each remote proxy. `--endpoint` says where a port is served, and can be repeated:

```sh
cradle expose --endpoint public web app=8000                     # only at the endpoint public
cradle expose --endpoint local --endpoint public web app=8000    # at both
cradle unexpose --endpoint public web app                        # no longer at public
cradle token create --endpoint public web --note phone           # a token for public, with its login URL
cradle routes                                                    # every URL
```

- Without `--endpoint`, `expose`, `token create` and `grant add` use the first endpoint of the daemon, and `unexpose` uses all of them.
- A token is valid only at the endpoints that it has grants for. The daemon gives each proxy only the ports, grants and token hashes of its endpoint.
- In `/run/cyac/box.json`, the `host` and `url` of a port are of the first endpoint that isn't under `.internal`.
- The [page for approving access requests](networking-and-services.md#access-requests) and the [admin panel](admin-panel.md) are at the endpoint of the daemon's `--pages`, or of `services.cradle.pages`, which is `local` by default. A host that has only relays has neither unless you set it. The daemon believes the proxy of that endpoint about who the visitor is, so use one that you trust with that.
- URLs are shown also while the relay isn't connected. `journalctl -u cradle-relay-<name>` on the home host and `journalctl -u cradle-proxy` on the VPS show the connections.

## Keys

Make a key on each side. Each side is configured with the pin of the other's:

```sh
# on the VPS
cradle-proxy keygen --out /var/lib/cradle-tunnel.key    # prints sha256/...

# on the home host
cradle-proxy keygen --out /etc/cradle/tunnel.key        # prints sha256/...
```

`cradle-proxy pin <key-file>` prints the pin of an existing key.

## NixOS

On the VPS, which needs no ZFS and no daemon:

```nix
security.acme.acceptTerms = true;
services.cradle.proxy = {
  sites."home.example.com" = "home"; # a root domain, and the peer that has its boxes
  tunnel = {
    keyFile = "/var/lib/cradle-tunnel.key";
    peers.home = "sha256/...";
  };
  openFirewall = true; # 80, 443 and tunnel.port, 7443
};
```

Point a wildcard DNS record (`*.home.example.com`) at the VPS, and `home.example.com` itself.

On the home host:

```nix
services.cradle.relays.public = {
  domain = "home.example.com"; # as in sites
  server = "vps.example.com:7443";
  pin = "sha256/...";
  keyFile = "/etc/cradle/tunnel.key";
};
```

This adds the endpoint `public` and the unit `cradle-relay-public.service`.

- Each peer needs a root domain of its own. No root domain of a proxy may be below another one.
- A VPS with `services.cradle.enable = true` and `proxy.domain` serves its own boxes at that domain, beside the sites.
- If the VPS serves HTTPS on another port than **443**, set `httpsPort` of the relay to it.

Without NixOS, the same is:

```sh
# VPS
cradle-proxy serve --site home.example.com=peer:home --tunnel :7443 --key <file> --peer home=sha256/...

# home host
cradle daemon --endpoint public=https://home.example.com --link-group public=<group of the relay> ...
cradle-proxy relay unix:/run/cradle/links/public.sock vps.example.com:7443 --peer sha256/... --key <file>
```

## Cryptographic Policy (2026-12)

Baseline: **NIST Level 3+ / 192-bit+ floor**, **ML-DSA-87 (Level 5) identity default**, no classical-only key exchange, open to future `crypto/x509` key implementations.

| Layer | Allowed | Default | Disallowed |
| :--- | :--- | :--- | :--- |
| Protocol | TLS 1.3 only, ALPN `cradle-link/1` | TLS 1.3 | TLS 1.2 and earlier |
| Key exchange | `X25519MLKEM768` (Level 3), `SecP256r1MLKEM768` (Level 3), `SecP384r1MLKEM1024` (Level 5) | `X25519MLKEM768` (Go TLS 1.3 fixed preference order among allowed hybrids) | Classical-only groups (`X25519`, `P-256`, `P-384`, `P-521`) |
| Identity / peer keys | `ML-DSA-87` (Level 5), `ML-DSA-65` (Level 3), `ECDSA P-384` (192-bit), `ECDSA P-521` (256-bit), and future `crypto/x509` key types | `ML-DSA-87` (Level 5) | `ML-DSA-44` (Level 2), `ECDSA P-224`/`P-256`, `Ed25519`, `RSA` |
| Peer authentication | mTLS with `sha256/<base64>` SPKI pinning (`RequireAnyClientCert`, no CA) | SPKI pin | Unpinned / CA-only peers |

`checkPublicKey` is enforced both when loading a local identity key and during `VerifyPeerCertificate` on every handshake. Because peer pins hash `SubjectPublicKeyInfo` (`sha256/<base64>`), future signature algorithms added to Go's `crypto/x509` work without changing the pin format.
