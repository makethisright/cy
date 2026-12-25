# Remote Edge Proxy (`cradle edge`)

`cradle edge` serves selected ports of boxes running on an internal host through a `cradle` proxy on a remote VPS. The internal host dials out to the VPS over a mutually authenticated, post-quantum TLS 1.3 + `yamux` tunnel; the VPS cannot reach anything on the internal host except ports explicitly assigned to the edge.

## Cryptographic Policy (2026-12)

Baseline: **NIST Level 3+ / 192-bit+ floor**, **ML-DSA-87 (Level 5) identity default**, no classical-only key exchange, open to future `crypto/x509` key implementations.

| Layer | Allowed | Default | Disallowed |
| :--- | :--- | :--- | :--- |
| Protocol | TLS 1.3 only, ALPN `cyac-edge/1` | TLS 1.3 | TLS 1.2 and earlier |
| Key exchange | `X25519MLKEM768` (Level 3), `SecP256r1MLKEM768` (Level 3), `SecP384r1MLKEM1024` (Level 5) | `X25519MLKEM768` (Go TLS 1.3 fixed preference order among allowed hybrids) | Classical-only groups (`X25519`, `P-256`, `P-384`, `P-521`) |
| Identity / peer keys | `ML-DSA-87` (Level 5), `ML-DSA-65` (Level 3), `ECDSA P-384` (192-bit), `ECDSA P-521` (256-bit), and future `crypto/x509` key types | `ML-DSA-87` (Level 5) | `ML-DSA-44` (Level 2), `ECDSA P-224`/`P-256`, `Ed25519`, `RSA` |
| Peer authentication | mTLS with `sha256/<base64>` SPKI pinning (`RequireAnyClientCert`, no CA) | SPKI pin | Unpinned / CA-only peers |

`CheckPublicKey` is enforced both when loading a local identity key and during `VerifyPeerCertificate` on every handshake. Because peer pins hash `SubjectPublicKeyInfo` (`sha256/<base64>`), future signature algorithms added to Go's `crypto/x509` work without changing the pin format.

## Selective Exposure and Tokens

Ports and tokens remain local-only by default. Passing `--edge <name>` exposes the ports **only** on the named edge(s); repeat `--edge` (including `--edge local`) to serve on more than one endpoint.

```sh
cradle expose --edge perimeter web app=8000                 # perimeter only
cradle expose --edge local --edge perimeter web app=8000    # both local and perimeter
cradle unexpose --edge perimeter web app                    # remove from perimeter only
cradle token create --edge perimeter web --note phone       # perimeter-scoped token and login URL
cradle routes                                               # live URLs across active endpoints
cradle edge status                                          # endpoint state, sessions, RTT, assigned hosts
```

The daemon serves a per-edge filtered broker socket at `/run/cradle/edge.sock` containing only ports assigned to each named edge and tokens scoped to it. On a combined node running both local boxes and an edge server, `HostRecord.Edge` and `Scope.ForEdge` keep local tokens and edge tokens isolated. In `/run/cyac/box.json`, each exposed port's primary `host` and `url` prefer non-`.internal` hosts over `.internal`, and remote edges over `local` on ties.

## Hostname Allocation

Multiple tenants or internal hosts can share one edge domain (`*.edge.example.com`). The edge server allocates hostnames first-come-first-served:

- Preferred name: `<port>.<box>.<edge-domain>`.
- Local boxes on a combined node take precedence over tunneled boxes.
- Collisions receive a deterministic fallback `<port>.<box>-<4hex>.<edge-domain>`.
- Claims are held for a **60 s** grace window across disconnects and released on unexpose.
- The links that an internal host prints for an edge have no port, so clients must reach the edge on **443**.
- Assigned hostnames are sent back to the internal daemon so `/run/cyac/box.json`, `cradle routes`, and `cradle token create` reflect the live URLs.

## Key Generation and CLI

Generate a keypair on each side and configure the peer's SPKI pin:

```sh
# Edge server (VPS)
cradle edge keygen --out /var/lib/cradle-edge/server.key    # prints sha256/...

# Internal host
cradle edge keygen --out /etc/cradle/edge.key               # prints sha256/...
```

Print the pin of an existing key with `cradle edge pin <key-file>`.

## NixOS Configuration

Serving examples use Let's Encrypt by default, which requires `security.acme.acceptTerms = true` (or `services.cradle.proxy.localCA.enable = true` for a local CA). Set `keyFile` to the path where you generated or provisioned the key (for example `/var/lib/cradle-edge/server.key`, `/etc/cradle/edge.key`, or a secrets manager path such as `/run/secrets/cradle-edge.key`).

### Standalone Edge Server (no ZFS / no daemon)

```nix
security.acme.acceptTerms = true;
services.cradle.edge.serve = {
  enable = true;
  domain = "edge.example.com";
  tunnelName = "tunnel.edge.example.com";
  keyFile = "/var/lib/cradle-edge/server.key";
  peers.home = "sha256/...";
  openFirewall = true;
};
```

### Combined Node (local boxes + remote edge server)

When both `services.cradle.enable = true` and `services.cradle.edge.serve.enable = true` are set, `cradle-proxy.service` serves both local boxes (from `/run/cradle/proxy.sock`) and tunneled peers on `:80`/`:443` under `services.cradle.proxy.domain`:

```nix
security.acme.acceptTerms = true;
services.cradle = {
  enable = true;
  dataset = "rpool/cradle";
  buildGuestKernel = true;
  proxy = {
    domain = "perimeter.example.com";
    openFirewall = true;
  };
  edge.serve = {
    enable = true;
    tunnelName = "tunnel.perimeter.example.com";
    keyFile = "/var/lib/cradle-edge/server.key";
    peers.home = "sha256/...";
  };
};
```

### Internal Host Connector (`cradle-edge-<name>.service`)

Each attribute under `services.cradle.edge.connect` defines a named endpoint (for example `perimeter`, usable as `cradle expose --edge perimeter ...`) and spawns a `cradle-edge-<name>.service` unit:

```nix
services.cradle.edge.connect.perimeter = {
  server = "tls://perimeter.example.com:443";
  serverName = "tunnel.perimeter.example.com";
  serverPin = "sha256/...";
  keyFile = "/etc/cradle/edge.key";
};
```
