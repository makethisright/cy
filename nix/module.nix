# Host setup for cradle on NixOS. Import via the flake:
#
#   imports = [ cradle.nixosModules.default ];
#   services.cradle = { enable = true; buildGuestKernel = true; dataset = "rpool/cradle"; };
self:
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.cradle;
  edgeServe = cfg.edge.serve;
  edgeConnects = lib.filterAttrs (_: ec: ec.enable) cfg.edge.connect;
  hasEdgeConnect = edgeConnects != { };
  localCA = cfg.proxy.localCA;
  ownCA = localCA.enable && localCA.certFile != null;
  edgeDomain = if edgeServe.domain != null then edgeServe.domain else cfg.proxy.domain;
  edgePeerArgs = lib.concatLists (
    lib.mapAttrsToList (name: pin: [
      "--peer"
      "${name}=${pin}"
    ]) edgeServe.peers
  );
  portArgs = [
    "--http-port"
    (toString cfg.proxy.httpPort)
    "--https-port"
    (toString cfg.proxy.httpsPort)
  ];
  cyac = config.services.cyac or { enable = false; };
  proxyExecStart =
    if edgeServe.enable then
      lib.escapeShellArgs (
        [
          (lib.getExe cfg.package)
          "edge"
          "serve"
          "--domain"
          edgeDomain
          "--key"
          "%d/edge.key"
        ]
        ++ portArgs
        ++ lib.optionals cfg.enable [
          "--broker"
          "/run/cradle/proxy.sock"
        ]
        ++ lib.optionals (edgeServe.tunnelName != null) [
          "--tunnel-name"
          edgeServe.tunnelName
        ]
        ++ lib.optionals (edgeServe.tunnelListen != null) [
          "--tunnel-listen"
          edgeServe.tunnelListen
        ]
        ++ edgePeerArgs
        ++ lib.optionals (!localCA.enable && config.security.acme.defaults.email != null) [
          "--acme-email"
          config.security.acme.defaults.email
        ]
        ++ lib.optional (localCA.enable && localCA.certFile == null) "--local-ca"
        ++ lib.optionals ownCA [
          "--ca-cert"
          "%d/ca.crt"
          "--ca-key"
          "%d/ca.key"
        ]
      )
    else
      lib.escapeShellArgs (
        [
          (lib.getExe cfg.package)
          "proxy"
          "--domain"
          cfg.proxy.domain
        ]
        ++ portArgs
        ++ lib.optionals (!localCA.enable && config.security.acme.defaults.email != null) [
          "--acme-email"
          config.security.acme.defaults.email
        ]
        ++ lib.optional (localCA.enable && localCA.certFile == null) "--local-ca"
        # %d is the unit's credentials directory.
        ++ lib.optionals ownCA [
          "--ca-cert"
          "%d/ca.crt"
          "--ca-key"
          "%d/ca.key"
        ]
      );
  proxyCredentials =
    lib.optionals ownCA [
      "ca.crt:${localCA.certFile}"
      "ca.key:${localCA.keyFile}"
    ]
    ++ lib.optional edgeServe.enable "edge.key:${edgeServe.keyFile}";
  # For the generated cradle-box@ units: added to them, not replacing them.
  boxDropin = {
    overrideStrategy = "asDropin";
    # The host's zfs, which matches its kernel module, for the disks, which
    # are there once the pools are imported.
    path = [ config.boot.zfs.package ];
    wants = [ "zfs.target" ];
    after = [ "zfs.target" ];
    environment.CRADLE_ZFS = cfg.dataset;
  };
in
{
  options.services.cradle = {
    enable = lib.mkEnableOption "the cradle runtime (daemon and proxy, CLI, kernel modules, sysctls, state dir)";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default.override {
        inherit (cfg.proxy) theme;
      };
      defaultText = lib.literalMD "the flake's `cradle`, built with `proxy.theme`";
      description = "The cradle package. Its wrapper already carries cloud-hypervisor, iproute2, nftables and friends.";
    };

    dataset = lib.mkOption {
      type = lib.types.str;
      example = "rpool/cradle";
      description = ''
        ZFS dataset that boxes live under, each in a dataset of its own
        with its disks as sparse zvols (<dataset>/boxes/<name>; CRADLE_ZFS).
        Its pool must exist; cradle creates the datasets below it as needed.
      '';
    };

    buildGuestKernel = lib.mkEnableOption ''
      building a guest kernel from the host kernel's source
      (`boot.kernelPackages.kernel`) as the default guestKernel. Without a
      guest kernel, no box starts'';

    guestKernel = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default =
        if cfg.buildGuestKernel then
          pkgs.callPackage ./guest-kernel.nix { inherit (config.boot.kernelPackages.kernel) src version; }
        else
          null;
      defaultText = lib.literalMD ''
        with buildGuestKernel, a guest vmlinux built from the host kernel's
        source (`boot.kernelPackages.kernel`); otherwise none
      '';
      description = ''
        Guest kernel (uncompressed vmlinux) for Cloud Hypervisor, linked to
        /var/lib/cradle/vmlinux.
      '';
    };

    decisionModel.apiKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/anthropic-api-key";
      description = ''
        File with the Anthropic API key that tenants' decision models use
        (`cradle request policy`). A path as a string, read at runtime through
        systemd's LoadCredential, so it stays out of the nix store.
      '';
    };

    proxy = {
      domain = lib.mkOption {
        type = lib.types.str;
        example = "boxes.example.com";
        description = ''
          Root domain for exposed boxes: `cradle expose web app=8000`
          serves https://app.web.<domain>. Point a wildcard DNS record
          (*.<domain>) at this host. The proxy gets Let's Encrypt
          certificates on demand, using security.acme.defaults.email when
          set; it requires security.acme.acceptTerms, unless localCA is on.
        '';
      };

      httpPort = lib.mkOption {
        type = lib.types.port;
        default = 80;
        description = "Port the proxy, or the edge, redirects HTTP on.";
      };

      httpsPort = lib.mkOption {
        type = lib.types.port;
        default = 443;
        example = 8443;
        description = ''
          Port the proxy, or the edge, serves HTTPS on; the links cradle
          prints include it. Let's Encrypt only connects to 80 and 443, so
          other ports need localCA, unless something forwards 443 to this one.
        '';
      };

      theme = lib.mkOption {
        type = lib.types.enum (lib.attrNames self.inputs.cy-design-system.themes);
        default = "cyberacme";
        example = "cy";
        description = ''
          Look of the proxy's own pages (login, box unavailable, root
          domain): any theme of cy-design-system, of which "cy" is the
          neutral one. It is built into the default package, so it does
          nothing if you set package.
        '';
      };

      localCA = {
        enable = lib.mkEnableOption ''
          certificates from a local CA instead of Let's Encrypt, for hosts
          without internet access. Without certFile and keyFile, the proxy
          makes a CA on first start, limited to the root domain, in
          /var/lib/cradle-proxy/ca. Clients trust it by fetching
          http://<domain>/ca.crt and checking it against the SHA-256 the
          proxy logs'';

        certFile = lib.mkOption {
          type = lib.types.nullOr lib.types.path;
          default = null;
          example = "/etc/cradle/ca.crt";
          description = "Your own CA certificate (PEM), with keyFile.";
        };

        keyFile = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "/run/secrets/cradle-ca.key";
          description = ''
            Private key (PEM) of certFile. A path as a string, read at
            runtime through systemd's LoadCredential, so it stays out of
            the nix store.
          '';
        };
      };

      openFirewall = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Open httpPort and httpsPort.";
      };
    };

    edge = {
      serve = {
        enable = lib.mkEnableOption ''
          serving as a remote cradle edge proxy. Can run standalone (with
          services.cradle.enable = false, no ZFS or daemon needed) or combined
          with a local cradle node so one :80/:443 proxy serves both local boxes
          and tunneled peers'';

        domain = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "edge.example.com";
          description = "Root domain served by the edge. Defaults to services.cradle.proxy.domain when services.cradle.enable is true.";
        };

        tunnelName = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "tunnel.edge.example.com";
          description = "SNI hostname used to demux edge tunnels on TCP 443 via ALPN cyac-edge/1.";
        };

        tunnelListen = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "10.77.0.1:7443";
          description = "Optional dedicated TCP address for edge tunnels (for example over WireGuard).";
        };

        keyFile = lib.mkOption {
          type = lib.types.str;
          example = "/run/secrets/cradle-edge.key";
          description = "Path to the edge private key PEM (loaded via systemd LoadCredential).";
        };

        peers = lib.mkOption {
          type = lib.types.attrsOf lib.types.str;
          default = { };
          example = {
            home = "sha256/...";
          };
          description = "Allowed internal peers, mapping peer name to sha256/<base64> SPKI pin.";
        };

        openFirewall = lib.mkOption {
          type = lib.types.bool;
          default = false;
          description = "Open proxy.httpPort and proxy.httpsPort for the edge proxy.";
        };
      };

      connect = lib.mkOption {
        type = lib.types.attrsOf (
          lib.types.submodule {
            options = {
              enable = lib.mkOption {
                type = lib.types.bool;
                default = true;
                description = "Whether to run the connector for this named edge.";
              };

              server = lib.mkOption {
                type = lib.types.str;
                example = "tls://perimeter.example.com:443";
                description = "Remote edge server URL (tls://<host>:443 or tcp://<host>:<port>).";
              };

              serverName = lib.mkOption {
                type = lib.types.nullOr lib.types.str;
                default = null;
                example = "tunnel.perimeter.example.com";
                description = "TLS SNI hostname for the edge tunnel (defaults to the host in server).";
              };

              serverPin = lib.mkOption {
                type = lib.types.str;
                example = "sha256/...";
                description = "Pinned SPKI digest (sha256/<base64>) of the remote edge server.";
              };

              keyFile = lib.mkOption {
                type = lib.types.str;
                example = "/run/secrets/cradle-edge.key";
                description = "Path to this host's edge private key PEM (loaded via systemd LoadCredential).";
              };

              sessions = lib.mkOption {
                type = lib.types.ints.positive;
                default = 2;
                description = "Number of concurrent mTLS + yamux sessions to maintain.";
              };
            };
          }
        );
        default = { };
        description = ''
          Named remote cradle edge servers to connect this host's edge broker
          (/run/cradle/edge.sock) to. Each attribute name becomes the endpoint
          name passed to `cradle expose --edge <name>` and spawns a
          `cradle-edge-<name>.service` unit.
        '';
      };
    };
  };

  config = lib.mkMerge [
    {
      assertions =
        [
          {
            assertion = !hasEdgeConnect || cfg.enable;
            message = "services.cradle.edge.connect requires services.cradle.enable = true.";
          }
        ]
        ++ lib.mapAttrsToList (name: _: {
          assertion = name != "local" && builtins.match "^[a-z][a-z0-9-]{0,30}$" name != null;
          message = "services.cradle.edge.connect.${name}: edge name must match ^[a-z][a-z0-9-]{0,30}$ and must not be \"local\".";
        }) edgeConnects;
    }

    (lib.mkIf (cfg.enable || edgeServe.enable) {
      environment.systemPackages = [ cfg.package ];

      assertions = [
        {
          assertion = localCA.enable || config.security.acme.acceptTerms;
          message = "services.cradle: the proxy uses Let's Encrypt, so it needs security.acme.acceptTerms = true (or proxy.localCA.enable).";
        }
        {
          assertion = (localCA.certFile == null) == (localCA.keyFile == null);
          message = "services.cradle: proxy.localCA.certFile and keyFile go together.";
        }
        {
          assertion = localCA.certFile == null || localCA.enable;
          message = "services.cradle: proxy.localCA.certFile is set, but proxy.localCA.enable is not.";
        }
        {
          assertion = !edgeServe.enable || edgeServe.tunnelName != null || edgeServe.tunnelListen != null;
          message = "services.cradle.edge.serve: set tunnelName (to share :443) or tunnelListen.";
        }
        {
          assertion = !edgeServe.enable || cfg.enable || edgeServe.domain != null;
          message = "services.cradle.edge.serve: domain is required when services.cradle.enable is false.";
        }
        {
          assertion = !(cfg.enable && edgeServe.enable) || edgeServe.domain == null || edgeServe.domain == cfg.proxy.domain;
          message = "services.cradle.edge.serve: in combined mode (services.cradle.enable = true), edge.serve.domain must be null or match services.cradle.proxy.domain.";
        }
        {
          assertion =
            !(cyac.enable || cyac.edge.serve.enable or false)
            || lib.intersectLists [ cfg.proxy.httpPort cfg.proxy.httpsPort ] [ 80 443 ] == [ ];
          message = "services.cradle: cyac's proxy serves :80 and :443 on this host, so set proxy.httpPort and proxy.httpsPort to others.";
        }
        {
          assertion = !(cfg.enable && cyac.enable) || cfg.dataset != cyac.dataset;
          message = "services.cradle: dataset is also services.cyac.dataset; boxes of the same name would share disks.";
        }
      ];

      # The proxy faces the internet, so it gets nothing but its ports, the
      # broker socket (when local cradle is enabled) and its own state dir
      # (certificates).
      users.users.cradle-proxy = {
        isSystemUser = true;
        group = "cradle-proxy";
      };
      users.groups.cradle-proxy = { };
      systemd.services.cradle-proxy = {
        description = if edgeServe.enable then "cradle edge proxy" else "cradle proxy";
        wantedBy = [ "multi-user.target" ];
        wants = [ "network-online.target" ] ++ lib.optional cfg.enable "cradle.service";
        after = [ "network-online.target" ] ++ lib.optional cfg.enable "cradle.service";
        serviceConfig = {
          ExecStart = proxyExecStart;
          LoadCredential = lib.mkIf (proxyCredentials != [ ]) proxyCredentials;
          User = "cradle-proxy";
          Group = "cradle-proxy";
          StateDirectory = "cradle-proxy";
          StateDirectoryMode = "0700";
          AmbientCapabilities = [ "CAP_NET_BIND_SERVICE" ];
          CapabilityBoundingSet = [ "CAP_NET_BIND_SERVICE" ];
          NoNewPrivileges = true;
          ProtectSystem = "strict";
          ProtectHome = true;
          PrivateTmp = true;
          PrivateDevices = true;
          ProtectKernelTunables = true;
          ProtectKernelModules = true;
          ProtectKernelLogs = true;
          ProtectControlGroups = true;
          ProtectClock = true;
          ProtectHostname = true;
          ProtectProc = "invisible";
          RestrictAddressFamilies = [
            "AF_UNIX"
            "AF_INET"
            "AF_INET6"
          ];
          RestrictNamespaces = true;
          RestrictRealtime = true;
          RestrictSUIDSGID = true;
          LockPersonality = true;
          MemoryDenyWriteExecute = true;
          SystemCallArchitectures = "native";
          SystemCallFilter = [ "@system-service" ];
          Restart = "on-failure";
        };
      };

      networking.firewall.allowedTCPPorts = lib.mkIf (cfg.proxy.openFirewall || edgeServe.openFirewall) [
        cfg.proxy.httpPort
        cfg.proxy.httpsPort
      ];
    })

    (lib.mkIf cfg.enable {
      environment.variables.CRADLE_ZFS = cfg.dataset;

      # Disks are zvols. This needs networking.hostId, as any ZFS host does.
      boot.supportedFilesystems.zfs = true;
      # tun: VM taps; bridge: each network's bridge.
      boot.kernelModules = [
        "tun"
        "bridge"
      ];
      # cradle sets this itself on start; declaring it keeps NixOS from fighting it.
      # Weaker than mkDefault, which cyac's module uses for the same sysctl.
      boot.kernel.sysctl."net.ipv4.ip_forward" = lib.mkOverride 1100 1;

      systemd.tmpfiles.rules = [
        "d /var/lib/cradle 0700 root root -"
      ]
      ++ lib.optional (cfg.guestKernel != null) "L+ /var/lib/cradle/vmlinux - - - - ${cfg.guestKernel}";
      # The daemon owns /var/lib/cradle and serves the CLI's API on /run/cradle/cradle.sock
      # (root and the cradle group, no other auth for now), and the proxy its
      # routes and connections to boxes on /run/cradle/proxy.sock (root and
      # the cradle-proxy group).
      # Like the docker group: members can drive the daemon, which is as good as
      # root. Add users with users.users.<name>.extraGroups = [ "cradle" ].
      users.groups.cradle = { };
      systemd.services.cradle = {
        description = "cradle daemon";
        wantedBy = [ "multi-user.target" ];
        # Export and import run zfs send and receive.
        path = [ config.boot.zfs.package ];
        wants = [ "zfs.target" ];
        after = [ "zfs.target" ];
        environment.CRADLE_ZFS = cfg.dataset;
        serviceConfig = {
          # Up once the units of the boxes, networks and services are written.
          Type = "notify";
          ExecStart = lib.escapeShellArgs (
            [
              (lib.getExe cfg.package)
              "daemon"
              "--domain"
              cfg.proxy.domain
              "--https-port"
              (toString cfg.proxy.httpsPort)
              "--group"
              "cradle"
              "--proxy-group"
              "cradle-proxy"
            ]
            ++ lib.optionals hasEdgeConnect [
              "--edge-group"
              "cradle-edge"
            ]
            ++ lib.optionals (cfg.decisionModel.apiKeyFile != null) [
              "--model-key-file"
              "%d/model.key"
            ]
          );
          LoadCredential = lib.mkIf (
            cfg.decisionModel.apiKeyFile != null
          ) "model.key:${cfg.decisionModel.apiKeyFile}";
          RuntimeDirectory = "cradle";
          # The sockets inside are 0660 root:cradle, root:cradle-proxy, and root:cradle-edge.
          RuntimeDirectoryMode = "0755";
          Restart = "on-failure";
        };
      };

      # The daemon writes the box units to /run/systemd/system. The drop-in
      # gives them the ZFS dataset.
      systemd.services."cradle-box@" = boxDropin;

      warnings =
        lib.optional (config.networking.nftables.enable && config.networking.nftables.flushRuleset)
          ''
            services.cradle: networking.nftables.flushRuleset wipes the nft tables cradle's network, box
            and router units load on the host, on every firewall reload, until those units restart. Consider flushRuleset = false.
          '';
    })

    (lib.mkIf hasEdgeConnect {
      users.users.cradle-edge = {
        isSystemUser = true;
        group = "cradle-edge";
      };
      users.groups.cradle-edge = { };
      systemd.services = lib.mapAttrs' (
        name: ec:
        lib.nameValuePair "cradle-edge-${name}" {
          description = "cradle edge connector (${name})";
          wantedBy = [ "multi-user.target" ];
          wants = [
            "network-online.target"
            "cradle.service"
          ];
          after = [
            "network-online.target"
            "cradle.service"
          ];
          serviceConfig = {
            ExecStart = lib.escapeShellArgs (
              [
                (lib.getExe cfg.package)
                "edge"
                "connect"
                "--name"
                name
                "--server"
                ec.server
                "--server-pin"
                ec.serverPin
                "--key"
                "%d/edge.key"
                "--sessions"
                (toString ec.sessions)
              ]
              ++ lib.optionals (ec.serverName != null) [
                "--server-name"
                ec.serverName
              ]
            );
            LoadCredential = [ "edge.key:${ec.keyFile}" ];
            User = "cradle-edge";
            Group = "cradle-edge";
            SupplementaryGroups = [ "cradle" ];
            NoNewPrivileges = true;
            ProtectSystem = "strict";
            ProtectHome = true;
            PrivateTmp = true;
            PrivateDevices = true;
            ProtectKernelTunables = true;
            ProtectKernelModules = true;
            ProtectKernelLogs = true;
            ProtectControlGroups = true;
            ProtectClock = true;
            ProtectHostname = true;
            ProtectProc = "invisible";
            RestrictAddressFamilies = [
              "AF_UNIX"
              "AF_INET"
              "AF_INET6"
            ];
            RestrictNamespaces = true;
            RestrictRealtime = true;
            RestrictSUIDSGID = true;
            LockPersonality = true;
            MemoryDenyWriteExecute = true;
            SystemCallArchitectures = "native";
            SystemCallFilter = [ "@system-service" ];
            Restart = "on-failure";
          };
        }
      ) edgeConnects;
    })
  ];
}
