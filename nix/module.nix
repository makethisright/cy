# Host setup for cyac on NixOS. Import via the flake:
#
#   imports = [ cyacrt.nixosModules.default ];
#   services.cyac = { enable = true; dataset = "rpool/cyac"; };
self:
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.cyac;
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
        ++ lib.optionals cfg.enable [
          "--broker"
          "/run/cyac/proxy.sock"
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
  # For the generated cybox@ and cyservice@ units: added to them, not
  # replacing them.
  workloadDropin = {
    overrideStrategy = "asDropin";
    # The host's zfs, which matches its kernel module, for the disks, which
    # are there once the pools are imported.
    path = [ config.boot.zfs.package ];
    wants = [ "zfs.target" ];
    after = [ "zfs.target" ];
    environment = {
      CYAC_ZFS = cfg.dataset;
    }
    // lib.optionalAttrs (cfg.defaultRuntime != null) { CYAC_RUNTIME = cfg.defaultRuntime; };
  };
in
{
  options.services.cyac = {
    enable = lib.mkEnableOption "the cyac runtime (daemon and proxy, CLI, kernel modules, sysctls, state dir)";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default.override {
        inherit (cfg.proxy) theme;
      };
      defaultText = lib.literalMD "the flake's `cyac`, built with `proxy.theme`";
      description = "The cyac package. Its wrapper already carries runc, cloud-hypervisor, iproute2, nftables and friends.";
    };

    confDir = lib.mkOption {
      type = lib.types.str;
      default = "/var/lib/cyac/conf";
      description = "Where the box, service, network and gateway files live, one subdirectory per tenant (CYAC_CONF).";
    };

    dataset = lib.mkOption {
      type = lib.types.str;
      example = "rpool/cyac";
      description = ''
        ZFS dataset that boxes and services live under, each in a dataset
        of its own with its disks as sparse zvols (<dataset>/boxes/<name>,
        <dataset>/services/<name>; CYAC_ZFS). Its pool must exist; cyac
        creates the datasets below it as needed.
      '';
    };

    defaultRuntime = lib.mkOption {
      type = lib.types.nullOr (
        lib.types.enum [
          "cloud-hypervisor"
          "runc"
          "runsc"
        ]
      );
      default = null;
      example = "runc";
      description = ''
        Runtime for boxes whose file sets no Runtime= (CYAC_RUNTIME). Null
        means cloud-hypervisor. Set "runc" on a machine without KVM whose
        boxes are all trusted: runc is no sandbox. Services ignore this.
      '';
    };

    buildGuestKernel = lib.mkEnableOption ''
      building a guest kernel from the host kernel's source
      (`boot.kernelPackages.kernel`) as the default guestKernel. Without a
      guest kernel, Cloud Hypervisor is unavailable, and only boxes with
      Runtime=runc (or defaultRuntime = "runc") start'';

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
        /var/lib/cyac/vmlinux.
      '';
    };

    proxy = {
      domain = lib.mkOption {
        type = lib.types.str;
        example = "boxes.example.com";
        description = ''
          Root domain for exposed boxes: `cyac expose web app=8000`
          serves https://app.web.<domain>. Point a wildcard DNS record
          (*.<domain>) at this host. The proxy always serves :80 and :443 and gets Let's Encrypt
          certificates on demand, using security.acme.defaults.email when
          set; it requires security.acme.acceptTerms, unless localCA is on.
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
          /var/lib/cyac-proxy/ca. Clients trust it by fetching
          http://<domain>/ca.crt and checking it against the SHA-256 the
          proxy logs'';

        certFile = lib.mkOption {
          type = lib.types.nullOr lib.types.path;
          default = null;
          example = "/etc/cyac/ca.crt";
          description = "Your own CA certificate (PEM), with keyFile.";
        };

        keyFile = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "/run/secrets/cyac-ca.key";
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
        description = "Open TCP 80 and 443.";
      };
    };

    edge = {
      serve = {
        enable = lib.mkEnableOption ''
          serving as a remote cyac edge proxy. Can run standalone (with
          services.cyac.enable = false, no ZFS or daemon needed) or combined
          with a local cyac node so one :80/:443 proxy serves both local boxes
          and tunneled peers'';

        domain = lib.mkOption {
          type = lib.types.nullOr lib.types.str;
          default = null;
          example = "edge.example.com";
          description = "Root domain served by the edge. Defaults to services.cyac.proxy.domain when services.cyac.enable is true.";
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
          example = "/run/secrets/cyac-edge.key";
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
          description = "Open TCP 80 and 443 for the edge proxy.";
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
                example = "/run/secrets/cyac-edge.key";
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
          Named remote cyac edge servers to connect this host's edge broker
          (/run/cyac/edge.sock) to. Each attribute name becomes the endpoint
          name passed to `cyac expose --edge <name>` and spawns a
          `cyedge-<name>.service` unit.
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
            message = "services.cyac.edge.connect requires services.cyac.enable = true.";
          }
        ]
        ++ lib.mapAttrsToList (name: _: {
          assertion = name != "local" && builtins.match "^[a-z][a-z0-9-]{0,30}$" name != null;
          message = "services.cyac.edge.connect.${name}: edge name must match ^[a-z][a-z0-9-]{0,30}$ and must not be \"local\".";
        }) edgeConnects;
    }

    (lib.mkIf (cfg.enable || edgeServe.enable) {
      environment.systemPackages = [ cfg.package ];

      assertions = [
        {
          assertion = localCA.enable || config.security.acme.acceptTerms;
          message = "services.cyac: the proxy uses Let's Encrypt, so it needs security.acme.acceptTerms = true (or proxy.localCA.enable).";
        }
        {
          assertion = (localCA.certFile == null) == (localCA.keyFile == null);
          message = "services.cyac: proxy.localCA.certFile and keyFile go together.";
        }
        {
          assertion = localCA.certFile == null || localCA.enable;
          message = "services.cyac: proxy.localCA.certFile is set, but proxy.localCA.enable is not.";
        }
        {
          assertion = !edgeServe.enable || edgeServe.tunnelName != null || edgeServe.tunnelListen != null;
          message = "services.cyac.edge.serve: set tunnelName (to share :443) or tunnelListen.";
        }
        {
          assertion = !edgeServe.enable || cfg.enable || edgeServe.domain != null;
          message = "services.cyac.edge.serve: domain is required when services.cyac.enable is false.";
        }
        {
          assertion = !(cfg.enable && edgeServe.enable) || edgeServe.domain == null || edgeServe.domain == cfg.proxy.domain;
          message = "services.cyac.edge.serve: in combined mode (services.cyac.enable = true), edge.serve.domain must be null or match services.cyac.proxy.domain.";
        }
      ];

      # The proxy faces the internet, so it gets nothing but :80/:443, the
      # broker socket (when local cyac is enabled) and its own state dir
      # (certificates).
      users.users.cyac-proxy = {
        isSystemUser = true;
        group = "cyac-proxy";
      };
      users.groups.cyac-proxy = { };
      systemd.services.cyac-proxy = {
        description = if edgeServe.enable then "cyac edge proxy" else "cyac proxy";
        wantedBy = [ "multi-user.target" ];
        wants = [ "network-online.target" ] ++ lib.optional cfg.enable "cyac.service";
        after = [ "network-online.target" ] ++ lib.optional cfg.enable "cyac.service";
        serviceConfig = {
          ExecStart = proxyExecStart;
          LoadCredential = lib.mkIf (proxyCredentials != [ ]) proxyCredentials;
          User = "cyac-proxy";
          Group = "cyac-proxy";
          StateDirectory = "cyac-proxy";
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
        80
        443
      ];
    })

    (lib.mkIf cfg.enable {
      environment.variables.CYAC_CONF = cfg.confDir;
      environment.variables.CYAC_ZFS = cfg.dataset;

      # Disks are zvols. This needs networking.hostId, as any ZFS host does.
      boot.supportedFilesystems.zfs = true;
      # tun: VM taps; bridge: each network's bridge.
      boot.kernelModules = [
        "tun"
        "bridge"
      ];
      # cyac sets this itself on start; declaring it keeps NixOS from fighting it.
      boot.kernel.sysctl."net.ipv4.ip_forward" = lib.mkDefault 1;

      systemd.tmpfiles.rules = [
        "d /var/lib/cyac 0700 root root -"
        # Networking objects: one file per box, service, network or gateway.
        "d ${cfg.confDir} 0700 root root -"
        "d ${cfg.confDir}/default 0700 root root -"
      ]
      ++ lib.optional (cfg.guestKernel != null) "L+ /var/lib/cyac/vmlinux - - - - ${cfg.guestKernel}"
      # The header-injecting proxy's image, at a path a cyservice's Image= can
      # name that survives upgrades and garbage collection.
      ++ [
        "d /var/lib/cyac/images 0700 root root -"
        "L+ /var/lib/cyac/images/cyac-inject.tar - - - - ${
          self.packages.${pkgs.stdenv.hostPlatform.system}.cyac-inject-image
        }"
      ];

      # The daemon owns /var/lib/cyac and serves the CLI's API on /run/cyac/cyac.sock
      # (root and the cyac group, no other auth for now), and the proxy its
      # routes and connections to boxes on /run/cyac/proxy.sock (root and
      # the cyac-proxy group).
      # Like the docker group: members can drive the daemon, which is as good as
      # root. Add users with users.users.<name>.extraGroups = [ "cyac" ].
      users.groups.cyac = { };
      systemd.services.cyac = {
        description = "cyac daemon";
        wantedBy = [ "multi-user.target" ];
        # Export and import run zfs send and receive.
        path = [ config.boot.zfs.package ];
        wants = [ "zfs.target" ];
        after = [ "zfs.target" ];
        environment.CYAC_CONF = cfg.confDir;
        environment.CYAC_ZFS = cfg.dataset;
        serviceConfig = {
          ExecStart = lib.escapeShellArgs (
            [
              (lib.getExe cfg.package)
              "daemon"
              "--domain"
              cfg.proxy.domain
              "--group"
              "cyac"
              "--proxy-group"
              "cyac-proxy"
            ]
            ++ lib.optionals hasEdgeConnect [
              "--edge-group"
              "cyac-edge"
            ]
          );
          RuntimeDirectory = "cyac";
          # The sockets inside are 0660 root:cyac, root:cyac-proxy, and root:cyac-edge.
          RuntimeDirectoryMode = "0755";
          Restart = "on-failure";
        };
      };

      # cyac-generator turns the files in confDir into units (cygateway@,
      # cydns@, cynetwork@, cyservice@, cybox@ and cyac.target) at boot and
      # on every `systemctl daemon-reload`. Generators get the manager's
      # environment, so it reads CYAC_CONF there, and passes it on to the
      # units it writes. These drop-ins give the workload units the ZFS
      # dataset.
      systemd.generators.cyac = "${cfg.package}/bin/cyac-generator";
      systemd.managerEnvironment.CYAC_CONF = cfg.confDir;
      systemd.services."cybox@" = workloadDropin;
      systemd.services."cyservice@" = workloadDropin;

      warnings =
        lib.optional (config.networking.nftables.enable && config.networking.nftables.flushRuleset)
          ''
            services.cyac: networking.nftables.flushRuleset wipes the nft tables cyac's gateway, network
            and box units load, on every firewall reload, until those units restart. Consider flushRuleset = false.
          '';
    })

    (lib.mkIf hasEdgeConnect {
      users.users.cyac-edge = {
        isSystemUser = true;
        group = "cyac-edge";
      };
      users.groups.cyac-edge = { };
      systemd.services = lib.mapAttrs' (
        name: ec:
        lib.nameValuePair "cyedge-${name}" {
          description = "cyac edge connector (${name})";
          wantedBy = [ "multi-user.target" ];
          wants = [
            "network-online.target"
            "cyac.service"
          ];
          after = [
            "network-online.target"
            "cyac.service"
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
            User = "cyac-edge";
            Group = "cyac-edge";
            SupplementaryGroups = [ "cyac" ];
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
