# runsc from 20261116.0 on boots the Sentry from sidecar binaries in
# bin/gvisor-bin, which nixpkgs' gvisor doesn't build yet
# (NixOS/nixpkgs#596344). This builds them when the package lacks them,
# and passes any other gvisor through.
{ lib, gvisor }:

if lib.versionOlder gvisor.version "20261116" || lib.elem "runsc/cmd/sentry" gvisor.subPackages then
  gvisor
else
  gvisor.overrideAttrs (old: {
    subPackages = old.subPackages ++ [
      "runsc/cmd/sentry"
      "runsc/cmd/metricserver"
      "runsc/cmd/netgofer"
      "runsc/checkpointgofer"
    ];
    # The C sidecars are freestanding: no libc, so none of its hardening.
    hardeningDisable = [ "all" ];
    postInstall = old.postInstall + ''
      bin=$out/bin/gvisor-bin
      mkdir -p $bin
      mv $out/bin/sentry $bin/gvisor_sentry
      mv $out/bin/metricserver $bin/runsc-metric-server
      mv $out/bin/netgofer $bin/runsc-netgofer
      mv $out/bin/checkpointgofer $bin/checkpointgofer

      sidecar() {
        $CC -Os -ffreestanding -fno-stack-protector -fno-pie -no-pie -static -nostdlib -nostartfiles \
          -o $bin/$2 runsc/$1/$1.c
      }
      sidecar prewarmer gvisor-sentry-prewarmer
      sidecar fdparking runsc-fd-parking
      sidecar procumounter gvisor-proc-umounter
    '';
  })
