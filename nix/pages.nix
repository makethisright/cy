# The HTML pages (internal/pages/web), rendered with cy-design-system's
# components into Go templates for go:embed, and the admin panel
# (internal/panel/web): one directory for each theme the design system has.
# package.nix picks the ones to embed.
{
  lib,
  stdenvNoCC,
  importNpmLock,
  esbuild,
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
  panelModules = importNpmLock.buildNodeModules {
    npmRoot = ../internal/panel/web;
    inherit nodejs;
  };
in
stdenvNoCC.mkDerivation {
  name = "cradle-pages";
  src = lib.fileset.toSource {
    root = ../internal;
    fileset = lib.fileset.unions [
      ../internal/pages/web
      ../internal/panel/web
    ];
  };

  nativeBuildInputs = [
    esbuild
    nodejs
    (python3.withPackages (ps: [
      ps.fonttools
      ps.brotli
    ]))
  ];

  # The pages use ASCII only, so woff2 fonts are subsetted to ASCII. Other fonts
  # aren't modified. Font and panel package licenses are shipped with the binary.
  buildPhase = ''
    ln -s ${panelModules}/node_modules panel/web/
    esbuild panel/web/panel.jsx --bundle --minify --jsx=automatic --outdir=bundled \
      --define:process.env.NODE_ENV='"production"' --alias:cy=${cy-design-system}/packages/cy/components/bundle.js
    cp panel/web/panel.html bundled/
    mkdir -p $out/panel-licenses
    for license in ${panelModules}/node_modules/{,@*/}*/LICENSE*; do
      package=''${license%/*}
      package=''${package#*/node_modules/}
      cp "$license" "$out/panel-licenses/''${package//\//-}.txt"
    done
    cd pages/web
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
    node build.mjs ${cy-design-system} ${writeText "themes.json" (builtins.toJSON themes)} fonts ../../bundled $out
  '';
  dontInstall = true;

  passthru.themes = lib.attrNames themes;
}
