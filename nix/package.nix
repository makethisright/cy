{
  lib,
  stdenv,
  buildGoModule,
  makeWrapper,
  installShellFiles,
  iproute2,
  nftables,
  util-linux,
  e2fsprogs,
  gnutar,
  cloud-hypervisor,
  procps,
  wireguard-tools,
  pages,
  # The look of the proxy's pages: any theme cy-design-system has.
  theme ? "cy",
  # The themes the admin panel offers besides it.
  panelThemes ? pages.themes,
}:

let
  # Everything cradle execs, but zfs: that has to match the host's kernel
  # module, so it comes from the host (the NixOS module puts it on PATH).
  runtimeTools = [
    iproute2
    nftables
    util-linux
    e2fsprogs
    gnutar
    cloud-hypervisor
    procps # sysctl, for `cradle run`
    wireguard-tools # wg, for cradle-wg
  ];
  version = lib.fileContents ../VERSION;
  otherThemes = lib.remove theme (lib.unique panelThemes);
in
buildGoModule {
  pname = "cradle";
  inherit version;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };
  ldflags = [ "-X main.version=${version}" ];
  vendorHash = "sha256-UsEJ9Xsi7G29b0UzUuUziH3n8pbPzwqD765EefNUFhI=";
  subPackages = [
    "cmd/cradle"
    "cmd/cradle-init"
    "cmd/cradle-inject"
    "cmd/cradle-proxy"
    "cmd/cradle-wg"
  ];
  # cradle-init runs before, and beside, any image, so it must be static.
  env.CGO_ENABLED = 0;

  nativeBuildInputs = [
    makeWrapper
    installShellFiles
  ];
  preBuild = ''
    install -Dm644 -t internal/pages/html ${pages}/${theme}/{login,unavailable,splash}.html
    install -Dm644 -t internal/mcp/html ${pages}/${theme}/requests.html
    install -Dm644 -t internal/panel/html ${pages}/${theme}/panel/*
    brands=
    for other in ${toString otherThemes}; do
      cat ${pages}/$other/panel/brand.css >> internal/panel/html/panel.css
      brands+=$(< ${pages}/$other/panel/brand.html)
    done
    substituteInPlace internal/panel/html/panel.html --replace-fail '<!-- themes -->' "$brands"
  '';
  # Completion scripts ask `cradle __complete` for box, port, tenant, token
  # and credential names when they run, so they need no rebuild.
  postInstall = lib.optionalString (stdenv.buildPlatform.canExecute stdenv.hostPlatform) ''
    installShellCompletion --cmd cradle \
      --bash <($out/bin/cradle completion bash) \
      --fish <($out/bin/cradle completion fish) \
      --zsh <($out/bin/cradle completion zsh)
  '' + ''
    for embedded in ${toString ([ theme ] ++ otherThemes)}; do
      if [ -d ${pages}/$embedded/licenses ]; then
        install -Dm644 -t $out/share/doc/cradle/fonts/$embedded ${pages}/$embedded/licenses/*
      fi
    done
    install -Dm644 -t $out/share/doc/cradle/panel ${pages}/panel-licenses/*
    mkdir -p $out/libexec/cradle
    mv $out/bin/cradle-init $out/libexec/cradle/
    wrapProgram $out/bin/cradle --prefix PATH : ${lib.makeBinPath runtimeTools} \
      --set-default CRADLE_INIT $out/libexec/cradle/cradle-init
    wrapProgram $out/bin/cradle-wg --prefix PATH : ${
      lib.makeBinPath [
        iproute2
        wireguard-tools
      ]
    }
  '';

  passthru = { inherit runtimeTools; };

  meta = {
    description = "Disk-backed VMs under Cloud Hypervisor, behind a closed-by-default proxy";
    mainProgram = "cradle";
    platforms = lib.platforms.linux;
  };
}
