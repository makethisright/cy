{
  description = "cyacrt, the cyac runtime";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    # Go 1.27-built staticcheck (go-tools) and deadcode (gotools); nixos-26.05
    # ships Go 1.26-built versions that cannot analyze Go 1.27 packages.
    nixpkgs-tools.url = "github:NixOS/nixpkgs/nixos-26.11";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-tools,
    }:
    let
      forAllSystems =
        f:
        nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (
          system:
          f (
            import nixpkgs {
              inherit system;
              # GHSA-v7p5-939x-236r affects QCOW2; cyac only uses raw ZFS zvols.
              config.permittedInsecurePackages = [ "cloud-hypervisor-53.1" ];
            }
          ) nixpkgs-tools.legacyPackages.${system}
        );
      mkApp = pkgs: name: runtimeInputs: text: {
        type = "app";
        program = nixpkgs.lib.getExe (
          pkgs.writeShellApplication {
            inherit name runtimeInputs text;
          }
        );
      };
    in
    {
      # The cyac binary, wrapped so every tool it shells out to is on its PATH.
      packages = forAllSystems (
        pkgs: _toolsPkgs: rec {
          cyac = pkgs.callPackage ./nix/package.nix { buildGoModule = pkgs.buildGo127Module; };
          default = cyac;
          # The header-injecting proxy as an image for a cyservice's Image=.
          cyac-inject-image = pkgs.callPackage ./nix/inject.nix {
            inherit cyac;
            buildGoModule = pkgs.buildGo127Module;
          };
          # A Cloud Hypervisor guest vmlinux from nixpkgs' default kernel. On NixOS,
          # services.cyac.buildGuestKernel builds one from the host's kernel.
          guest-kernel = pkgs.callPackage ./nix/guest-kernel.nix { inherit (pkgs.linux) src version; };
        }
      );

      apps = forAllSystems (
        pkgs: toolsPkgs:
        let
          go = pkgs.go_1_27;
        in
        {
          gofmt = mkApp pkgs "cyac-gofmt" [ go ] ''
            unformatted=$(gofmt -l .)
            [ -z "$unformatted" ] || { echo "$unformatted"; exit 1; }
          '';
          vet = mkApp pkgs "cyac-vet" [ go ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec go vet "$@"
          '';
          test = mkApp pkgs "cyac-test" [ go pkgs.nftables pkgs.util-linux ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec go test "$@"
          '';
          staticcheck = mkApp pkgs "cyac-staticcheck" [ go toolsPkgs.go-tools ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec staticcheck "$@"
          '';
          deadcode = mkApp pkgs "cyac-deadcode" [ go toolsPkgs.gotools pkgs.gnused ] ''
            if [ -n "''${GITHUB_ACTIONS:-}" ]; then
              deadcode -test \
                -f '{{range .Funcs}}::warning file={{.Position.File}},line={{.Position.Line}},col={{.Position.Col}}::unreachable func: {{.Name}}{{println}}{{end}}' \
                ./... | sed "s|file=$PWD/|file=|"
            else
              if [ "$#" -eq 0 ]; then set -- ./...; fi
              exec deadcode -test "$@"
            fi
          '';
        }
      );

      devShells = forAllSystems (
        pkgs: toolsPkgs: {
          default = pkgs.mkShell {
            inputsFrom = [ self.packages.${pkgs.system}.cyac ];
            packages = [
              pkgs.gopls
              toolsPkgs.go-tools
              toolsPkgs.gotools
            ] ++ self.packages.${pkgs.system}.cyac.runtimeTools;
          };
        }
      );

      # Host setup for NixOS: `imports = [ cyacrt.nixosModules.default ];`
      nixosModules.default = import ./nix/module.nix self;
    };
}
