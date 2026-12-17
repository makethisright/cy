# Remote Edge Proxy (`cyac edge`)

`cyac edge` serves selected ports of boxes running on an internal host through a `cyac` proxy on a remote VPS. The internal host dials out to the VPS over a mutually authenticated, post-quantum TLS 1.3 + `yamux` tunnel; the VPS cannot reach anything on the internal host except ports explicitly assigned to the edge.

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

Ports and tokens remain local-only by default.

```sh
cyac expose --edge web app=8000              # add edge (keeps local)
cyac expose --edge --only web app=8000       # edge only
cyac unexpose --edge web app                 # remove from edge (keeps local)
cyac token create --edge web --note phone    # edge-scoped token and login URL
cyac routes                                  # live URLs across active endpoints
cyac edge status                             # endpoint state, sessions, RTT, assigned hosts
```

The daemon serves a filtered broker socket at `/run/cyac/edge.sock` containing only ports assigned to `edge` and tokens scoped to `edge`. On a combined node running both local boxes and an edge server, `HostRecord.Edge` and `Scope.ForEdge` keep local tokens and edge tokens isolated.

## Hostname Allocation

Multiple tenants or internal hosts can share one edge domain (`*.edge.example.com`). The edge server allocates hostnames first-come-first-served:

- Preferred name: `<port>.<box>.<edge-domain>`.
- Local boxes on a combined node take precedence over tunneled boxes.
- Collisions receive a deterministic fallback `<port>.<box>-<4hex>.<edge-domain>`.
- Claims are held for a **60 s** grace window across disconnects and released on unexpose.
- Assigned hostnames are sent back to the internal daemon so `/run/cyac/box.json`, `cyac routes`, and `cyac token create` reflect the live URLs.

## Key Generation and CLI

Generate a keypair on each side and configure the peer's SPKI pin:

```sh
# Edge server (VPS)
cyac edge keygen --out /var/lib/cyac-edge/server.key    # prints sha256/...

# Internal host
cyac edge keygen --out /etc/cyac/edge.key               # prints sha256/...
```

Print the pin of an existing key with `cyac edge pin <key-file>`.

## NixOS Configuration

Serving examples use Let's Encrypt by default, which requires `security.acme.acceptTerms = true` (or `services.cyac.proxy.localCA.enable = true` for a local CA). Set `keyFile` to the path where you generated or provisioned the key (for example `/var/lib/cyac-edge/server.key`, `/etc/cyac/edge.key`, or a secrets manager path such as `/run/secrets/cyac-edge.key`).

### Standalone Edge Server (no ZFS / no daemon)

```nix
security.acme.acceptTerms = true;
services.cyac.edge.serve = {
  enable = true;
  domain = "edge.example.com";
  tunnelName = "tunnel.edge.example.com";
  keyFile = "/var/lib/cyac-edge/server.key";
  peers.home = "sha256/...";
  openFirewall = true;
};
```

### Combined Node (local `runc` boxes + remote edge server)

When both `services.cyac.enable = true` and `services.cyac.edge.serve.enable = true` are set, `cyac-proxy.service` serves both local boxes (from `/run/cyac/proxy.sock`) and tunneled peers on `:80`/`:443` under `services.cyac.proxy.domain`:

```nix
security.acme.acceptTerms = true;
services.cyac = {
  enable = true;
  dataset = "rpool/cyac";
  defaultRuntime = "runc";
  proxy = {
    domain = "perimeter.example.com";
    openFirewall = true;
  };
  edge.serve = {
    enable = true;
    tunnelName = "tunnel.perimeter.example.com";
    keyFile = "/var/lib/cyac-edge/server.key";
    peers.home = "sha256/...";
  };
};
```

### Internal Host Connector (`cyedge.service`)

```nix
services.cyac.edge.connect = {
  enable = true;
  server = "tls://perimeter.example.com:443";
  serverName = "tunnel.perimeter.example.com";
  serverPin = "sha256/...";
  keyFile = "/etc/cyac/edge.key";
};
```
