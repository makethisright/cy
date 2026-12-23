# Component Communication Architecture

## Execution Contexts

| Entity | Systemd Unit / Process | User : Group | Privileges and Capabilities | Isolation Boundary |
| :--- | :--- | :--- | :--- | :--- |
| `user` (HTTP client) | External browser or HTTP client | Untrusted remote client | None on host; authenticates with cyac token or accesses `--public` hosts | Reaches TCP **80** and **443** only; TLS SNI rejects unknown hosts; `__Host-` cookies and `Origin-Agent-Cluster: ?1` isolate box origins |
| `user` (`cyac` CLI) | Host login session (`cyac <cmd>`) | `root` or member of `cyac` | Group `cyac` grants root-equivalent daemon control (`PUT /v1/state/*` requires `uid == 0`) | Host user session; connects to `/run/cyac/cyac.sock` (`AF_UNIX`) |
| `cyac proxy` | `cyac-proxy.service` (`edge.serve.enable = false`) | `cyac-proxy:cyac-proxy` | `CAP_NET_BIND_SERVICE` only; `NoNewPrivileges=true` | Host netns off all `cyn*` bridges; `StateDirectory=cyac-proxy` (**0700**); `LoadCredential` for `ca.crt`/`ca.key`; `ProtectSystem=strict`, `PrivateDevices=true`, `ProtectProc=invisible`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6`, `SystemCallFilter=@system-service` |
| `cyac edge serve` | `cyac-proxy.service` (`edge.serve.enable = true`) | `cyac-proxy:cyac-proxy` | `CAP_NET_BIND_SERVICE` only; `NoNewPrivileges=true` | Same systemd sandbox as `cyac proxy`; `LoadCredential` for `edge.key` (and optional `ca.crt`/`ca.key`); reaches remote peers only by opening `yamux` streams over inbound SPKI-pinned PQC mTLS **1.3** sessions (plus `/run/cyac/proxy.sock` when `services.cyac.enable = true`) |
| `cyac edge connect` | `cyedge-<name>.service` | `cyac-edge:cyac-edge` (supplementary group: `cyac`) | Zero capabilities; `NoNewPrivileges=true` | Host netns off all `cyn*` bridges; outbound TCP/TLS only; `LoadCredential` for `edge.key`; `cyac-edge` group opens `/run/cyac/edge.sock` and `cyac` group opens `/run/cyac/cyac.sock`; same systemd filesystem/syscall sandbox as `cyac proxy` |
| `cyac daemon` | `cyac.service` | `root:root` | Full root (`setns`, `chown`, `systemctl`, `zfs send`/`receive`, `runc exec`) | Host root namespace; locks `/var/lib/cyac` (**0700**); owns `RuntimeDirectory=cyac` (**0755**) with `/run/cyac/{cyac,proxy,edge}.sock` |
| Box supervisor | `cybox@<name>.service` (`cyac run start` / `stop`) | `root:root` | Full root (ZFS zvols, mounts, `ip`, `nft`, VMM/OCI launch) | Host root namespace (`PartOf=cyac.target`); writes teardown plans and `/run/cyac-run/<name>.cybox.sock` in `/run/cyac-run` (**0700**) |
| `box` (VM: `cloud-hypervisor`) | Child of `cybox@<name>.service` (`Setsid`) | Host VMM: `root:root`; guest `cyac-init`: guest `root` (workload runs as guest `root` or `User=`) | Host VMM uses `/dev/kvm`, zvols, and TAP; guest `cyac-init agent` sets `oom_score_adj` **-1000** (reset to **0** on exec) | Hardware KVM VM boundary (`/var/lib/cyac/vmlinux`); host control over `AF_VSOCK` CID **3** port **52** (`v.sock`) and VMM API (`ch.sock`); guest `eth0` on isolated bridge `cyn<N>` (MAC and IPv4 pinned by `nftables`, host input dropped) |
| `box` (`runc` container) | Container `<name>.cyac` under `cybox@<name>.service` | Container `root` (or `User=` in `command` mode) | `boxCaps` (includes `CAP_SYS_ADMIN`, `CAP_NET_ADMIN`, `CAP_NET_RAW`, `CAP_MKNOD`), `NoNewPrivileges=false`, `/dev/net/tun`, writable `/sys/fs/cgroup` | Dedicated `pid`, `ipc`, `uts`, `mount`, `cgroup`, and `net` (`/run/netns/cybox-<name>`) namespaces under cgroup `/cyac/<name>`; **not** a security boundary (trusted boxes only) |
| `box` (`runsc` container) | Container `<name>.cyac` under `cybox@<name>.service` | Container `root` (or `User=`) inside gVisor sentry | Guest capabilities handled inside gVisor user-space kernel (`--overlay2=none`) | gVisor syscall sandbox + `/run/netns/cybox-<name>`; cannot run `systemd` or receive host-proxied ports because gVisor terminates `eth0` in user space |
| `cydns` | `cydns@<gateway>.service` (`cyac dns <gateway>`) | `DynamicUser=yes` | `CAP_NET_BIND_SERVICE` only; `NoNewPrivileges=true` | Runs inside `/run/netns/cygw-<gateway>`; `MemoryMax=256M`, `TasksMax=64`, full systemd filesystem/syscall sandbox |
| `cyservice` | `cyservice@<name>.service` (`runsc` default, or `runc`) | Supervisor: `root:root`; container: `root` or `User=` | `confinedCaps` only (no `CAP_SYS_ADMIN`, `CAP_NET_ADMIN`, `CAP_NET_RAW`, `CAP_MKNOD`, `CAP_SYS_CHROOT`); `NoNewPrivileges=true` | gVisor (`runsc`) or confined `runc` with deny-all device cgroup, `nodev` mounts, read-only `/run/secrets` (`LoadCredential`), and `/run/netns/cysvc-<name>` with IP forwarding disabled and `nftables` `forward drop` |
| `cygateway` / `cynetwork` | `cygateway@<name>.service`, `cynetwork@<name>.service` | `root:root` | Full root (`Type=oneshot`, `RemainAfterExit=yes`) | Gateway runs in `/run/netns/cygw-<name>` (`direct` `/31` to host or `wireguard` via `LoadCredential`); network creates IPv4 `/24` bridge `cyn<N>` in `10.42.0.0/16` with no host IP |

## Communication Channels

| Channel | Endpoint / Path | Access Control | Protocol and Framing |
| :--- | :--- | :--- | :--- |
| Public HTTP | TCP `:80` | Open | HTTP/1.1: ACME HTTP-01 challenges, `GET http://<domain>/ca.crt` in local-CA mode, and **302** redirects to HTTPS |
| Public HTTPS | TCP `:443` | TLS SNI gate + cyac token (unless `--public`) | TLS 1.2/1.3 (`autocert` ACME or local ECDSA CA), HTTP/1.1, HTTP/2 (`h2`), and WebSocket/streaming passthrough |
| Daemon API socket | `/run/cyac/cyac.sock` (`$CYAC_SOCKET`) | Mode **0660** `root:cyac` (**0600** without `--group`); `SO_PEERCRED` `uid == 0` on `PUT /v1/state/*` | JSON over HTTP/1.1 (`/v1/*`); `101 Switching Protocols` with `Upgrade: cyac-exec` (raw PTY) and `Upgrade: cyac-console` (log tail + FIFO input) |
| Local proxy broker | `/run/cyac/proxy.sock` | Mode **0660** `root:cyac-proxy` (**0600** without `--proxy-group`) | One JSON line per `AF_UNIX` connection (**1 KiB** max, **30s** deadline): `{"op":"state"}` returns `proxy.State` JSON; `{"op":"dial","host":"<h>","port":<p>}` returns `"OK\n"` with 1 connected fd in `SCM_RIGHTS` (or `"ERR <reason>\n"`) |
| Edge connector broker | `/run/cyac/edge.sock` | Mode **0660** `root:cyac-edge` (**0600** without `--edge-group`) | Same broker protocol as `/run/cyac/proxy.sock`, carrying `"edge":"<name>"` to select the named edge's host table and scoped token hashes |
| Edge backhaul tunnel | TCP `:443` (SNI `--tunnel-name` + ALPN `cyac-edge/1`) or `--tunnel-listen` | PQC TLS **1.3** mTLS (`RequireAnyClientCert`) with mutual `sha256/<base64>` SPKI pins (`ML-DSA-87` default; `ML-DSA-65+` / `ECDSA P-384+`; `X25519MLKEM768` / `SecP256r1MLKEM768` / `SecP384r1MLKEM1024` KEX) | Connector dials outbound and runs `yamux.Server` (**2** sessions default, **4 MiB** stream window, **10s** keepalive); `cyac edge serve` runs `yamux.Client` and opens streams back to the connector |
| Edge yamux control stream | `yamux` stream (`{"op":"state"}`) | Bound to authenticated `(peer, edge)` | Server sends `{"op":"state"}` + initial `StateAck{"domain":...}`; connector pushes `proxy.State` JSON every **5s** and on `StateAck` nudges; server replies with `StateAck` hostname allocations (**60s** disconnect grace) |
| Edge yamux dial stream | `yamux` stream (`{"op":"dial","host":"<h>","port":<p>}`) | Bound to authenticated `(peer, edge)` owning `<h>` | Server sends `{"op":"dial",...}` (**15s** handshake deadline); connector dials `/run/cyac/edge.sock`, replies `"OK\n"`, and splices raw HTTP/1.1 bytes to the `SCM_RIGHTS` box fd |
| VM guest agent vsock | `/var/lib/cyac/run/<name>/v.sock` ↔ guest `AF_VSOCK` CID **3** port **52** | Directory `/var/lib/cyac` mode **0700** (`root:root`) | Cloud Hypervisor `CONNECT 52\n` → `OK <host-port>\n` (VMM-assigned ephemeral port; client checks the `OK ` prefix), then HTTP/1.1: `GET /metrics`, `PUT`/`DELETE /files`, `POST /poweroff`, `POST /dial?addr=<ip>:<port>` (`101` `Upgrade: cyac-tcp`, passed via `SCM_RIGHTS`), and `GET /exec` (WebSocket JSON control + binary PTY frames) |
| Cloud Hypervisor API | `/var/lib/cyac/run/<name>/ch.sock` | Directory `/var/lib/cyac` mode **0700** (`root:root`) | JSON over HTTP/1.1 (`/api/v1/vm.info`, `/api/v1/vm.resize`, `/api/v1/vm.power-button`) |
| `runc` box dial & exec | `/run/netns/cybox-<name>` & `runc exec -t <name>.cyac` | Host `root` (`CAP_SYS_ADMIN`) | `driver.DialIn` locks an OS thread, calls `setns(CLONE_NEWNET)`, dials TCP `<box-ip>:<port>` (**5s** timeout), and passes the TCP fd via `SCM_RIGHTS`; `runc exec` attaches a host PTY for shells and atomic file writes |
| Workload supervisor socket | `/run/cyac-run/<name>.<kind>.sock` | Directory `/run/cyac-run` mode **0700** (`root:root`) | HTTP/1.1 `GET /state` returning `api.State` JSON on daemon restart |

---

## Per-Component Diagrams

### 1. `user`

`user` connects as an HTTP client on ports **80** and **443**. On the host, `user` runs the `cyac` CLI against `/run/cyac/cyac.sock`.

```mermaid
flowchart LR
    Daemon["cyac daemon (cyac.service)"]
    User(["user (Browser / HTTP Client & Local cyac CLI)"])
    Proxy["cyac proxy (local :80 / :443)"]
    EdgeServe["cyac edge serve (remote or combined :80 / :443)"]

    Daemon <-->|"AF_UNIX /run/cyac/cyac.sock: HTTP /v1/* JSON API (cyac CLI)"| User
    Daemon <-->|"AF_UNIX /run/cyac/cyac.sock: POST /v1/boxes/{name}/exec -> 101 Upgrade: cyac-exec"| User
    Daemon <-->|"AF_UNIX /run/cyac/cyac.sock: POST /v1/boxes/{name}/console -> 101 Upgrade: cyac-console"| User

    User -->|"HTTP :80: GET /ca.crt (local CA) or 302 HTTPS redirect"| Proxy
    User <-->|"HTTPS :443: root / splash & /__cyac/login (__Host-cyac_token, 1m ticket)"| Proxy
    User <-->|"HTTPS :443: HTTP/1.1, h2, WebSocket to {port}.{box}.{domain}"| Proxy

    User -->|"HTTP :80: GET /ca.crt (local CA) or 302 HTTPS redirect"| EdgeServe
    User <-->|"HTTPS :443: root / splash & /__cyac/login (__Host-cyac_token, 1m ticket)"| EdgeServe
    User <-->|"HTTPS :443: HTTP/1.1, h2, WebSocket to {port}.{box}.{edge-domain}"| EdgeServe
```

- **Browser login handoff**: Unauthenticated browser requests to a private host redirect to `https://<root-domain>/__cyac/login`. The root login stores up to **8** tokens in `__Host-cyac_token` and redirects with a **1-minute** single-use `?ticket=<id>`. The target host exchanges that ticket at `/__cyac/login` for its own host-only `__Host-cyac_token` cookie.
- **Direct API / script auth**: Non-browser requests authenticate with `X-Cyac-Authorization`, `X-Exedev-Authorization`, `Authorization: Bearer`, or HTTP Basic password.
- **Host CLI (`cyac`)**: Commands send JSON over HTTP to `/run/cyac/cyac.sock`. `cyac exec` and `cyac console` upgrade the Unix socket via `101 Switching Protocols` to a bidirectional terminal stream.

---

### 2. `cyac proxy`

`cyac proxy` terminates public HTTP/HTTPS as unprivileged user `cyac-proxy` with no route to box networks. It polls route and token-hash state from `cyac daemon` and forwards HTTP/1.1 directly over file descriptors received via `SCM_RIGHTS`.

```mermaid
flowchart LR
    User["user (Browser / HTTP Client)"]
    Proxy(["cyac proxy (cyac-proxy.service)"])
    ACME["Let's Encrypt ACME CA"]
    Daemon["cyac daemon (cyac.service)"]
    BoxVM["box: Cloud Hypervisor VM (cyac-init agent)"]
    BoxRunc["box: runc Container (/run/netns/cybox-{name})"]

    User -->|"HTTP :80: ACME HTTP-01, GET /ca.crt, 302 redirect"| Proxy
    User <-->|"HTTPS :443: / splash & /__cyac/login (__Host-cyac_token, 1m ticket)"| Proxy
    User <-->|"HTTPS :443: HTTP/1.1, h2, WebSocket to {port}.{box}.{domain}"| Proxy

    Proxy <-->|"HTTPS :443: on-demand ACME cert issuance & renewal"| ACME
    Proxy <-->|"AF_UNIX /run/cyac/proxy.sock: op=state -> JSON hosts & SHA-256 grants (5s poll)"| Daemon
    Proxy <-->|"AF_UNIX /run/cyac/proxy.sock: op=dial, host, port -> OK + box fd via SCM_RIGHTS"| Daemon
    Proxy <-->|"HTTP/1.1 over SCM_RIGHTS v.sock fd (vsock :52 cyac-tcp -> guest TCP)"| BoxVM
    Proxy <-->|"HTTP/1.1 over SCM_RIGHTS kernel TCP fd ({box-ip}:{port} in box netns)"| BoxRunc
```

- **State synchronization**: `cyac proxy` polls `/run/cyac/proxy.sock` with `{"op":"state"}` every **5 seconds**, and on cache misses at most once per second. Cached routes and grants expire after **15 seconds** of broker failure.
- **FD handoff and pooling**: `cyac proxy` sends `{"op":"dial","host":"<h>","port":<p>}` to `/run/cyac/proxy.sock` and wraps the `SCM_RIGHTS` descriptor with `net.FileConn`. `http.Transport` pools up to **16** idle connections per `(Peer, Edge, Box, Name, host)` key for **90 seconds**. Idle connections close whenever any target changes.
- **Header and cookie sanitization**: `cyac proxy` strips `X-Cyac-*`, `X-Exedev-Authorization`, cyac `Authorization` tokens, and `__Host-cyac_token` from forwarded requests. It also strips `Domain` attributes from box `Set-Cookie` response headers.

---

### 3. `cyac edge serve`

`cyac edge serve` runs the public HTTP/HTTPS proxy alongside `edge.TunnelBackend`. It runs standalone (`services.cyac.enable = false`) or in combined mode (`--broker /run/cyac/proxy.sock`) serving both local boxes and tunneled peers.

```mermaid
flowchart LR
    User["user (Browser / HTTP Client)"]
    EdgeServe(["cyac edge serve (cyac-proxy.service)"])
    ACME["Let's Encrypt ACME CA"]
    EdgeConn["cyac edge connect (cyedge-{name}.service on peer host)"]
    Daemon["cyac daemon (local, combined mode --broker)"]
    LocalBox["local box (VM or runc, combined mode)"]

    User -->|"HTTP :80: ACME HTTP-01, GET /ca.crt, 302 redirect"| EdgeServe
    User <-->|"HTTPS :443: / splash & /__cyac/login (__Host-cyac_token, 1m ticket)"| EdgeServe
    User <-->|"HTTPS :443: HTTP/1.1, h2, WebSocket to {port}.{box}.{edge-domain}"| EdgeServe

    EdgeServe <-->|"HTTPS :443: on-demand ACME certs (excludes --tunnel-name)"| ACME
    EdgeServe <-->|"TCP :443 (SNI --tunnel-name, ALPN cyac-edge/1) or --tunnel-listen: inbound PQC mTLS 1.3 + yamux.Client"| EdgeConn
    EdgeServe <-->|"yamux control stream: op=state & StateAck / peer proxy.State"| EdgeConn
    EdgeServe <-->|"yamux dial streams: op=dial, host, port -> OK + proxied HTTP/1.1 stream"| EdgeConn

    EdgeServe <-->|"AF_UNIX /run/cyac/proxy.sock: op=state -> local hosts (reserved in Allocator) & grants"| Daemon
    EdgeServe <-->|"AF_UNIX /run/cyac/proxy.sock: op=dial -> OK + local box fd via SCM_RIGHTS"| Daemon
    EdgeServe <-->|"HTTP/1.1 over SCM_RIGHTS v.sock or netns TCP fd"| LocalBox
```

- **Tunnel demultiplexing**: With `--tunnel-name`, `DemuxTLSConfig` routes port **443** handshakes matching SNI `--tunnel-name` and ALPN `cyac-edge/1` to PQC mTLS. All other known SNI names use public HTTPS (`h2`, `http/1.1`). `--tunnel-listen` opens a dedicated TCP listener that also requires ALPN `cyac-edge/1`.
- **Reversed-role `yamux`**: After verifying the peer's SPKI pin, `cyac edge serve` wraps the mTLS connection in `yamux.Client`. It opens one `"state"` control stream per session and opens `"dial"` streams round-robin across the peer's sessions.
- **Hostname allocation and grant isolation**: `Allocator` assigns `<port>.<box>.<edge-domain>` first-come-first-served, falling back to `<port>.<box>-<4hex>.<edge-domain>` on collision (**60-second** disconnect grace window). In combined mode, `MultiBackend` reserves all local hosts first and routes dials by the authorized `(peer, edge)` in request context.

---

### 4. `cyac edge connect` (`cyedge-<name>`)

`cyac edge connect` runs on an internal host as `cyedge-<name>.service`. It maintains outbound PQC mTLS **1.3** sessions to `cyac edge serve` and registers assigned hostnames with `cyac daemon`. It bridges remote `yamux` dial streams to local box file descriptors obtained from `/run/cyac/edge.sock`.

```mermaid
flowchart LR
    EdgeServe["cyac edge serve (remote :443 or :port)"]
    EdgeConn(["cyac edge connect (cyedge-{name}.service)"])
    Daemon["cyac daemon (cyac.service)"]
    BoxVM["box: Cloud Hypervisor VM (cyac-init agent)"]
    BoxRunc["box: runc Container (/run/netns/cybox-{name})"]

    EdgeServe <-->|"Outbound PQC mTLS 1.3 (ALPN cyac-edge/1, --server-pin) + yamux.Server"| EdgeConn
    EdgeServe <-->|"yamux control stream (op=state): StateAck / 5s & nudged proxy.State"| EdgeConn
    EdgeServe <-->|"yamux dial streams (op=dial): OK + bidirectional HTTP/1.1 stream"| EdgeConn

    EdgeConn <-->|"AF_UNIX /run/cyac/edge.sock: op=state, edge={name} -> filtered hosts & grants"| Daemon
    EdgeConn <-->|"AF_UNIX /run/cyac/edge.sock: op=dial, edge={name} -> OK + box fd via SCM_RIGHTS"| Daemon
    EdgeConn -->|"AF_UNIX /run/cyac/cyac.sock: PUT & DELETE /v1/endpoints/{name} (domain, hosts, sessions, RTT)"| Daemon

    EdgeConn <-->|"HTTP/1.1 splice over SCM_RIGHTS v.sock fd (vsock :52 cyac-tcp)"| BoxVM
    EdgeConn <-->|"HTTP/1.1 splice over SCM_RIGHTS kernel TCP fd ({box-ip}:{port})"| BoxRunc
```

- **Session pool and endpoint reconciliation**: Workers maintain `--sessions` (default **2**) outbound mTLS + `yamux.Server` connections with **1s**–**30s** backoff and measure RTT via `Ping()`. One reconciler calls `PUT /v1/endpoints/<name>` on `/run/cyac/cyac.sock` when sessions or `StateAck` hosts change. It calls `DELETE /v1/endpoints/<name>` when all sessions close.
- **Scoped broker queries**: Every request to `/run/cyac/edge.sock` sets `"edge":"<name>"`, so the connector receives only routes exposed with `--edge <name>` and token hashes scoped to `<name>`.
- **Stream splicing**: On each `{"op":"dial"}` stream, `serveDial` requests the box fd via `SCM_RIGHTS` from `/run/cyac/edge.sock` and replies `"OK\n"`. It copies bytes in both directions, propagates `CloseWrite`, and closes the box fd if the `yamux` session closes.

---

### 5. `cyac daemon`

`cyac daemon` runs as `root` in `cyac.service` and listens on `/run/cyac/cyac.sock`, `/run/cyac/proxy.sock`, and `/run/cyac/edge.sock`. It manages tokens, routes, credentials, VM metrics and ballooning, `exec`/console streams, and backend box dials.

```mermaid
flowchart LR
    UserCLI["user: cyac CLI"]
    Proxy["cyac proxy / combined cyac edge serve"]
    EdgeConn["cyac edge connect (cyedge-{name}.service)"]
    Supervisor["cyac run supervisor (cybox@ / cyservice@)"]
    Daemon(["cyac daemon (cyac.service)"])
    Systemd["systemd (PID 1) & /run/cyac-run/*.sock"]
    BoxVM["box: Cloud Hypervisor VM (v.sock & ch.sock)"]
    BoxRunc["box: runc Container (/run/netns/cybox-{name})"]

    UserCLI <-->|"AF_UNIX /run/cyac/cyac.sock: HTTP /v1/* JSON API"| Daemon
    UserCLI <-->|"AF_UNIX /run/cyac/cyac.sock: POST /exec -> 101 Upgrade: cyac-exec"| Daemon
    UserCLI <-->|"AF_UNIX /run/cyac/cyac.sock: POST /console -> 101 Upgrade: cyac-console"| Daemon

    Proxy <-->|"AF_UNIX /run/cyac/proxy.sock: op=state -> local hosts & SHA-256 grants"| Daemon
    Proxy <-->|"AF_UNIX /run/cyac/proxy.sock: op=dial -> OK + box fd via SCM_RIGHTS"| Daemon

    EdgeConn <-->|"AF_UNIX /run/cyac/edge.sock: op=state, edge={name} -> edge hosts & grants"| Daemon
    EdgeConn <-->|"AF_UNIX /run/cyac/edge.sock: op=dial, edge={name} -> OK + box fd via SCM_RIGHTS"| Daemon
    EdgeConn -->|"AF_UNIX /run/cyac/cyac.sock: PUT & DELETE /v1/endpoints/{name}"| Daemon

    Supervisor -->|"AF_UNIX /run/cyac/cyac.sock: PUT /v1/state/{kind}/{name} (SO_PEERCRED uid=0)"| Daemon

    Daemon -->|"systemctl start, stop, try-restart cybox@{name}.service"| Systemd
    Daemon <-->|"AF_UNIX /run/cyac-run/{name}.{kind}.sock: GET /state on startup"| Systemd

    Daemon <-->|"AF_UNIX v.sock CONNECT 52: POST /dial (Upgrade: cyac-tcp -> fd for SCM_RIGHTS)"| BoxVM
    Daemon -->|"AF_UNIX v.sock CONNECT 52: PUT & DELETE /files (box.json, credentials)"| BoxVM
    Daemon <-->|"AF_UNIX v.sock CONNECT 52: GET /metrics (10s poll)"| BoxVM
    Daemon <-->|"AF_UNIX v.sock CONNECT 52: GET /exec WebSocket (cyac agent-exec PTY)"| BoxVM
    Daemon <-->|"AF_UNIX ch.sock: GET /api/v1/vm.info & PUT /api/v1/vm.resize (balloon)"| BoxVM
    Daemon <-->|"Console files: logs/{name}.console.log & run/{name}/console.in FIFO"| BoxVM

    Daemon <-->|"setns CLONE_NEWNET TCP dial ({box-ip}:{port} -> fd for SCM_RIGHTS)"| BoxRunc
    Daemon <-->|"runc exec -t {name}.cyac PTY (exec shell, box.json, credentials)"| BoxRunc
    Daemon <-->|"Console files: logs/{name}.console.log & run/{name}/console.in FIFO"| BoxRunc
```

- **Broker fd passing**: On `{"op":"dial"}`, `cyac daemon` connects inside the box via `v.sock` (`POST /dial`, `Upgrade: cyac-tcp`) or `/run/netns/cybox-<name>` (`setns` TCP dial). For VMs, it reads the `101` response byte-by-byte so no payload bytes remain buffered. It sends the socket fd over `SCM_RIGHTS` and closes its own copy, carrying no HTTP traffic.
- **Periodic sync and metrics**: `cyac daemon` reloads route tables every **5 seconds**. It syncs `/run/cyac/box.json` (**0644**) and requested `/run/cyac/credentials/<name>` (**0600**) every **5 seconds**, every **1 minute**, and on route or credential changes. Every **10 seconds**, it polls VM `GET /metrics` and resizes Cloud Hypervisor's virtio-balloon over `ch.sock`.

---

### 6. `box`

A `box` runs in `cybox@<name>.service` under `cloud-hypervisor` (default), `runc`, or `runsc`. Host ingress and control enter over vsock or host `setns` and `runc exec`. The box's `eth0` link carries only `cynetwork` bridge traffic, `cydns` queries, `cyservice` calls, and `cygateway` egress.

```mermaid
flowchart LR
    Proxy["cyac proxy / combined cyac edge serve"]
    EdgeConn["cyac edge connect (cyedge-{name}.service)"]
    Daemon["cyac daemon (cyac.service)"]
    Supervisor["cyac run supervisor (cybox@{name}.service)"]
    Box(["box (cybox@{name}.service: Cloud Hypervisor VM or runc/runsc)"])
    DNS["cydns@{gateway}.service (10.42.{N}.1:53)"]
    Service["cyservice@{svc}.service (bridge cyn{N})"]
    PeerBox["Peer box on same cynetwork (bridge cyn{N})"]
    Gateway["cygateway@{gw}.service (10.42.{N}.1 direct or wireguard)"]

    Proxy <-->|"VM HTTP/1.1 via SCM_RIGHTS v.sock fd (vsock :52 cyac-tcp -> guest TCP)"| Box
    Proxy <-->|"runc HTTP/1.1 via SCM_RIGHTS netns TCP fd ({box-ip}:{port})"| Box

    EdgeConn <-->|"Tunneled HTTP/1.1 via SCM_RIGHTS v.sock fd (VM vsock :52 cyac-tcp)"| Box
    EdgeConn <-->|"Tunneled HTTP/1.1 via SCM_RIGHTS netns TCP fd (runc)"| Box

    Daemon <-->|"VM v.sock vsock :52: POST /dial (Upgrade: cyac-tcp)"| Box
    Daemon -->|"VM v.sock vsock :52: PUT & DELETE /files (box.json, credentials)"| Box
    Daemon <-->|"VM v.sock vsock :52: GET /metrics (10s) & ch.sock vm.info/vm.resize"| Box
    Daemon <-->|"VM v.sock vsock :52: GET /exec WebSocket (cyac agent-exec PTY)"| Box
    Daemon <-->|"runc: setns TCP dial & runc exec -t PTY (shell, box.json, credentials)"| Box
    Daemon <-->|"Console log & console.in FIFO (VM serial ttyS0/ttyAMA0 or container stdio)"| Box

    Supervisor -->|"Boot zvols, TAP or netns, initramfs or OCI bundle"| Box
    Supervisor -->|"Stop: vsock POST /poweroff + ch.sock vm.power-button (VM) or kill 37 (container)"| Box

    Box <-->|"eth0 UDP/TCP :53: {name}.cyac.internal & upstream DNS"| DNS
    Box <-->|"eth0 IPv4 10.42.{N}.3-254 (MAC+IP pinned by nftables)"| Service
    Box <-->|"eth0 IPv4 10.42.{N}.3-254 east-west on bridge cyn{N}"| PeerBox
    Box -->|"eth0 IPv4 outbound egress via 10.42.{N}.1 (private/metadata ranges dropped)"| Gateway
```

- **VM vsock path (`cloud-hypervisor`)**: `cyac-init agent` listens on guest `AF_VSOCK` port **52**. On `POST /dial?addr=<ip>:<port>` (`Upgrade: cyac-tcp`), it dials guest TCP `<ip>:<port>` and replies `101 Switching Protocols`. It then copies raw bytes between the upgraded vsock stream and the guest TCP socket.
- **Container netns path (`runc` / `runsc`)**: Under `runc`, `cyac proxy` and `cyac edge connect` read and write directly on the kernel TCP socket opened inside `/run/netns/cybox-<name>`. Under `runsc`, gVisor's user-space network stack owns `eth0`, so host-proxied dials fail while `runsc exec` and `eth0` network egress remain operational.
- **Network isolation (`eth0`)**: The host assigns no IP address to bridge `cyn<N>`, drops all host input and cross-bridge forwarding on `cyn*`, and enforces MAC+IPv4 anti-spoofing in `nftables`. Gateways forward traffic only to their uplink (`direct` or `wireguard`) while dropping `10.42.0.0/16`, RFC 1918, CGNAT, and link-local/metadata destinations.
