# The proxy's pages (internal/proxy/web), rendered with cy-design-system's
# components into Go templates for go:embed: one directory for each theme the
# design system has. package.nix picks one.
{
  lib,
  stdenvNoCC,
  importNpmLock,
  nodejs,
  python3,
  writeText,
  cy-design-system,
}:

let
  inherit (cy-design-system) themes;
  # React, in the versions the design system locks.
  nodeModules = importNpmLock.buildNodeModules {
    npmRoot = cy-design-system.outPath;
    inherit nodejs;
  };
in
stdenvNoCC.mkDerivation {
  name = "cradle-pages";
  src = ../internal/proxy/web;

  nativeBuildInputs = [
    nodejs
    (python3.withPackages (ps: [
      ps.fonttools
      ps.brotli
    ]))
  ];

  # The pages show ASCII only, so woff2 fonts are cut down to that. Others may
  # not be changed. The licences have to travel with the binary.
  buildPhase = ''
    ln -s ${nodeModules}/node_modules .
  ''
  + lib.concatMapStrings (theme: ''
    mkdir -p fonts/${theme.id} $out/${theme.id}/licenses
    for font in ${theme.fonts}/*; do
      case $font in
        *-latin-ext.woff2) ;;
        *.woff2) pyftsubset "$font" --unicodes=U+0020-007E --flavor=woff2 --output-file="fonts/${theme.id}/$(basename "$font")" ;;
        *.txt) cp "$font" $out/${theme.id}/licenses/ ;;
        *) cp "$font" fonts/${theme.id}/ ;;
      esac
    done
  '') (lib.filter (theme: theme.fonts != null) (lib.attrValues themes))
  + ''
    node build.mjs ${cy-design-system} ${writeText "themes.json" (builtins.toJSON themes)} fonts $out
  '';
  dontInstall = true;
}
