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
  runc,
  gvisor,
  cloud-hypervisor,
  procps,
  wireguard-tools,
}:

let
  # Everything cyac execs, but zfs: that has to match the host's kernel
  # module, so it comes from the host (the NixOS module puts it on PATH).
  # cloud-hypervisor is only used on hosts with KVM.
  runtimeTools = [
    iproute2
    nftables
    util-linux
    e2fsprogs
    gnutar
    runc
    (import ./gvisor.nix { inherit lib gvisor; }) # runsc, for services
    cloud-hypervisor
    procps # sysctl, for `cyac run`
    wireguard-tools # wg, for Kind=wireguard gateways
  ];
  version = lib.fileContents ../VERSION;
in
buildGoModule {
  pname = "cyac";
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
  vendorHash = "sha256-rz3FG6jFw+wDpQMsW+T+Ve1L1XB/qcb3zcpzEXJ0TbE=";
  subPackages = [
    "cmd/cyac"
    "cmd/cyac-generator"
    "cmd/cyac-init"
  ];
  # cyac-init runs in VMs and images, so it must be static.
  env.CGO_ENABLED = 0;

  nativeBuildInputs = [
    makeWrapper
    installShellFiles
  ];
  # Completion scripts ask `cyac __complete` for box, port, tenant, token
  # and credential names when they run, so they need no rebuild.
  postInstall = lib.optionalString (stdenv.buildPlatform.canExecute stdenv.hostPlatform) ''
    installShellCompletion --cmd cyac \
      --bash <($out/bin/cyac completion bash) \
      --fish <($out/bin/cyac completion fish) \
      --zsh <($out/bin/cyac completion zsh)
  '' + ''
    mkdir -p $out/libexec/cyac
    mv $out/bin/cyac-init $out/libexec/cyac/
    wrapProgram $out/bin/cyac --prefix PATH : ${lib.makeBinPath runtimeTools} \
      --set-default CYAC_INIT $out/libexec/cyac/cyac-init
  '';

  passthru = { inherit runtimeTools; };

  meta = {
    description = "Disk-backed boxes under Cloud Hypervisor or runc, behind a closed-by-default proxy";
    mainProgram = "cyac";
    platforms = lib.platforms.linux;
  };
}
