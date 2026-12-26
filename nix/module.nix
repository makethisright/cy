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
  localCA = cfg.proxy.localCA;
  ownCA = localCA.enable && localCA.certFile != null;
  tunnel = cfg.proxy.tunnel;
  hasLocal = cfg.enable && cfg.proxy.domain != null;
  hasTunnel = tunnel.peers != { };
  hasProxy = hasLocal || cfg.proxy.sites != { };
  # The daemon's, with the default one first.
  endpoints =
    lib.optional hasLocal {
      name = "local";
      inherit (cfg.proxy) domain httpsPort;
    }
    ++ lib.mapAttrsToList (name: relay: {
      inherit name;
      inherit (relay) domain httpsPort;
    }) cfg.relays;
  # Only the group of an endpoint, that of its proxy or relay, can use its
  # socket.
  linkGroup = name: "cradle-link-${name}";
  linkSocket = name: "/run/cradle/links/${name}.sock";
  cyac = config.services.cyac or { enable = false; };
  proxyExe = lib.getExe' cfg.package "cradle-proxy";
  # %d is the unit's credentials directory.
  proxyExecStart = lib.escapeShellArgs (
    [
      proxyExe
      "serve"
      "--http-port"
      (toString cfg.proxy.httpPort)
      "--https-port"
      (toString cfg.proxy.httpsPort)
    ]
    ++ lib.optionals hasLocal [
      "--site"
      "${cfg.proxy.domain}=unix:${linkSocket "local"}"
    ]
    ++ lib.concatLists (
      lib.mapAttrsToList (domain: peer: [
        "--site"
        "${domain}=peer:${peer}"
      ]) cfg.proxy.sites
    )
    ++ lib.optionals hasTunnel [
      "--tunnel"
      "${tunnel.address}:${toString tunnel.port}"
      "--key"
      "%d/tunnel.key"
    ]
    ++ lib.concatLists (
      lib.mapAttrsToList (name: pin: [
        "--peer"
        "${name}=${pin}"
      ]) tunnel.peers
    )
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
  );
  proxyCredentials =
    lib.optionals ownCA [
      "ca.crt:${localCA.certFile}"
      "ca.key:${localCA.keyFile}"
    ]
    ++ lib.optional hasTunnel "tunnel.key:${tunnel.keyFile}";
  # Of the units that face other hosts.
  hardening = {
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
        theme = cfg.proxy.theme.default;
        panelThemes = cfg.proxy.theme.selectable;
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

    proxy = {
      domain = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = null;
        example = "boxes.example.com";
        description = ''
          Root domain for the exposed ports of this host's boxes: `cradle
          expose web app=8000` serves https://app.web.<domain>. It is the
          endpoint `local`, the default one. Point a wildcard DNS record
          (*.<domain>) at this host. The proxy gets Let's Encrypt
          certificates on demand, using security.acme.defaults.email when
          set; it requires security.acme.acceptTerms, unless localCA is on.
        '';
      };

      httpPort = lib.mkOption {
        type = lib.types.port;
        default = 80;
        description = "Port the proxy redirects HTTP on.";
      };

      httpsPort = lib.mkOption {
        type = lib.types.port;
        default = 443;
        example = 8443;
        description = ''
          Port the proxy serves HTTPS on; the links cradle prints include it.
          Let's Encrypt only connects to 80 and 443, so other ports need
          localCA.
        '';
      };

      # Both are built into the default package, so they do nothing if you
      # set package.
      theme = {
        default = lib.mkOption {
          type = lib.types.enum (lib.attrNames self.inputs.cy-design-system.themes);
          default = "cy";
          example = "cyberacme";
          description = ''
            Look of the proxy's own pages (login, box unavailable, root
            domain), and of the admin panel until a browser picks another:
            any theme of cy-design-system.
          '';
        };

        selectable = lib.mkOption {
          type = lib.types.listOf (lib.types.enum (lib.attrNames self.inputs.cy-design-system.themes));
          default = lib.attrNames self.inputs.cy-design-system.themes;
          defaultText = lib.literalMD "every theme of cy-design-system";
          example = [ "cyberacme" ];
          description = ''
            Themes the admin panel's settings offer besides the default one.
            With none, its settings only have dark and light mode.
          '';
        };
      };

      localCA = {
        enable = lib.mkEnableOption ''
          certificates from a local CA instead of Let's Encrypt, for hosts
          without internet access. Without certFile and keyFile, the proxy
          makes a CA on first start, limited to its root domains, in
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
        description = "Open httpPort, httpsPort and, with peers, tunnel.port.";
      };

      sites = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
        example = {
          "home.example.com" = "home";
        };
        description = ''
          Root domains to serve for the boxes of other hosts, each with the
          peer of tunnel.peers that has them. This works without
          services.cradle.enable, on a host without boxes or ZFS. No domain
          may be below another one.
        '';
      };

      tunnel = {
        address = lib.mkOption {
          type = lib.types.str;
          default = "";
          example = "10.77.0.1";
          description = "Address that the relays of other hosts connect to (all if empty). An IPv6 address needs brackets.";
        };

        port = lib.mkOption {
          type = lib.types.port;
          default = 7443;
          description = "Port that the relays of other hosts connect to.";
        };

        keyFile = lib.mkOption {
          type = lib.types.str;
          example = "/run/secrets/cradle-tunnel.key";
          description = ''
            Private key of this side (`cradle-proxy keygen`). A path as a
            string, read at runtime through systemd's LoadCredential.
          '';
        };

        peers = lib.mkOption {
          type = lib.types.attrsOf lib.types.str;
          default = { };
          example = {
            home = "sha256/...";
          };
          description = "Relays that may connect, each with the pin of its key.";
        };
      };
    };

    relays = lib.mkOption {
      type = lib.types.attrsOf (
        lib.types.submodule {
          options = {
            domain = lib.mkOption {
              type = lib.types.str;
              example = "home.example.com";
              description = "Root domain that the other host serves this endpoint at (its proxy.sites).";
            };

            httpsPort = lib.mkOption {
              type = lib.types.port;
              default = 443;
              description = "The other host's proxy.httpsPort.";
            };

            server = lib.mkOption {
              type = lib.types.str;
              example = "vps.example.com:7443";
              description = "The other host's tunnel, <host>:<port>.";
            };

            pin = lib.mkOption {
              type = lib.types.str;
              example = "sha256/...";
              description = "Pin of the other host's key.";
            };

            keyFile = lib.mkOption {
              type = lib.types.str;
              example = "/run/secrets/cradle-tunnel.key";
              description = ''
                Private key of this side (`cradle-proxy keygen`). A path as a
                string, read at runtime through systemd's LoadCredential.
              '';
            };

            sessions = lib.mkOption {
              type = lib.types.ints.positive;
              default = 2;
              description = "How many connections to keep.";
            };
          };
        }
      );
      default = { };
      description = ''
        Endpoints whose proxy is on another host. `cradle expose --endpoint
        <name>` serves a port there. Each has a unit of its own,
        cradle-relay-<name>.service, which connects to that host.
      '';
    };

    pages = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = if hasLocal then "local" else null;
      defaultText = lib.literalExpression ''if proxy.domain != null then "local" else null'';
      example = "public";
      description = ''
        Endpoint that has the page for approving access requests and the admin
        panel on its root domain: "local", which is that of proxy.domain, or
        the name of one of relays. The proxy of that endpoint can approve
        requests and do everything that the panel can. Without one, there is no
        panel, and only `cradle request` approves.
      '';
    };
  };

  config = lib.mkMerge [
    {
      assertions = [
        {
          assertion = cfg.enable || (cfg.proxy.domain == null && cfg.relays == { });
          message = "services.cradle: proxy.domain and relays are for this host's boxes, so they need enable = true.";
        }
        {
          assertion = !(cfg.enable && cyac.enable) || cfg.dataset != cyac.dataset;
          message = "services.cradle: dataset is also services.cyac.dataset; boxes of the same name would share disks.";
        }
        {
          assertion = cfg.pages == null || lib.any (e: e.name == cfg.pages) endpoints;
          message = "services.cradle.pages: \"${toString cfg.pages}\" is neither \"local\" (with proxy.domain) nor one of relays.";
        }
      ]
      # The name is also part of a group's, which has at most 31 characters.
      ++ lib.mapAttrsToList (name: _: {
        assertion = name != "local" && builtins.match "[a-z][a-z0-9-]{0,18}" name != null;
        message = "services.cradle.relays.${name}: the name must match [a-z][a-z0-9-]{0,18}, and \"local\" is the endpoint of proxy.domain.";
      }) cfg.relays;

      environment.systemPackages = lib.mkIf (cfg.enable || hasProxy) [ cfg.package ];
    }

    (lib.mkIf hasProxy {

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
          assertion = lib.all (peer: tunnel.peers ? ${peer}) (lib.attrValues cfg.proxy.sites);
          message = "services.cradle.proxy.sites: each site needs its peer in proxy.tunnel.peers.";
        }
        {
          assertion =
            !(cyac.enable || cyac.edge.serve.enable or false)
            || lib.intersectLists [ cfg.proxy.httpPort cfg.proxy.httpsPort ] [ 80 443 ] == [ ];
          message = "services.cradle: cyac's proxy serves :80 and :443 on this host, so set proxy.httpPort and proxy.httpsPort to others.";
        }
      ];

      # The proxy faces the internet, so it gets nothing but its ports, the
      # socket of the local endpoint and its own state dir (certificates).
      users.users.cradle-proxy = {
        isSystemUser = true;
        group = "cradle-proxy";
      };
      users.groups.cradle-proxy = { };
      systemd.services.cradle-proxy = {
        description = "cradle proxy";
        wantedBy = [ "multi-user.target" ];
        wants = [ "network-online.target" ] ++ lib.optional hasLocal "cradle.service";
        after = [ "network-online.target" ] ++ lib.optional hasLocal "cradle.service";
        serviceConfig = hardening // {
          ExecStart = proxyExecStart;
          LoadCredential = lib.mkIf (proxyCredentials != [ ]) proxyCredentials;
          User = "cradle-proxy";
          Group = "cradle-proxy";
          SupplementaryGroups = lib.optional hasLocal (linkGroup "local");
          StateDirectory = "cradle-proxy";
          StateDirectoryMode = "0700";
          AmbientCapabilities = [ "CAP_NET_BIND_SERVICE" ];
          CapabilityBoundingSet = [ "CAP_NET_BIND_SERVICE" ];
        };
      };

      networking.firewall.allowedTCPPorts = lib.mkIf cfg.proxy.openFirewall (
        [
          cfg.proxy.httpPort
          cfg.proxy.httpsPort
        ]
        ++ lib.optional hasTunnel tunnel.port
      );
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
      # (root and the cradle group, no other auth for now), and the ports and
      # connections to boxes of each endpoint on /run/cradle/links/<name>.sock
      # (root and the endpoint's own group).
      # Like the docker group: members can drive the daemon, which is as good as
      # root. Add users with users.users.<name>.extraGroups = [ "cradle" ].
      users.groups = {
        cradle = { };
      }
      // lib.listToAttrs (map (e: lib.nameValuePair (linkGroup e.name) { }) endpoints);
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
              "--group"
              "cradle"
            ]
            ++ lib.concatMap (e: [
              "--endpoint"
              "${e.name}=https://${e.domain}:${toString e.httpsPort}"
              "--link-group"
              "${e.name}=${linkGroup e.name}"
            ]) endpoints
            ++ lib.optionals (cfg.pages != null) [
              "--pages"
              cfg.pages
            ]
          );
          RuntimeDirectory = "cradle";
          # The sockets inside are 0660, root's and the groups' above.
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

    (lib.mkIf cfg.enable {
      systemd.services = lib.mapAttrs' (
        name: relay:
        lib.nameValuePair "cradle-relay-${name}" {
          description = "cradle relay of endpoint ${name}";
          wantedBy = [ "multi-user.target" ];
          wants = [
            "network-online.target"
            "cradle.service"
          ];
          after = [
            "network-online.target"
            "cradle.service"
          ];
          serviceConfig = hardening // {
            ExecStart = lib.escapeShellArgs [
              proxyExe
              "relay"
              "unix:${linkSocket name}"
              relay.server
              "--peer"
              relay.pin
              "--key"
              "%d/tunnel.key"
              "--sessions"
              (toString relay.sessions)
            ];
            LoadCredential = [ "tunnel.key:${relay.keyFile}" ];
            DynamicUser = true;
            SupplementaryGroups = [ (linkGroup name) ];
            CapabilityBoundingSet = [ "" ];
          };
        }
      ) cfg.relays;
    })
  ];
}
