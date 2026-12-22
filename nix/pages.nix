# The proxy's pages (internal/proxy/web), rendered with cy-design-system's
# components into Go templates for go:embed. One directory per theme: cy
# (neutral) and cyberacme. package.nix picks one.
{
  stdenvNoCC,
  importNpmLock,
  nodejs,
  python3,
  cy-design-system,
}:

let
  # React, in the versions the design system locks.
  nodeModules = importNpmLock.buildNodeModules {
    npmRoot = cy-design-system;
    inherit nodejs;
  };
  fonts = "${cy-design-system}/packages/cy-theme-cyberacme/fonts";
in
stdenvNoCC.mkDerivation {
  name = "cyac-pages";
  src = ../internal/proxy/web;

  nativeBuildInputs = [
    nodejs
    (python3.withPackages (ps: [
      ps.fonttools
      ps.brotli
    ]))
  ];

  # The pages show ASCII only. ModeNine's terms don't cover changing the
  # font, so it stays whole.
  buildPhase = ''
    ln -s ${nodeModules}/node_modules .
    mkdir fonts
    cp ${fonts}/ModeNine.ttf fonts/
    for font in ${fonts}/*-latin.woff2; do
      pyftsubset "$font" --unicodes=U+0020-007E --flavor=woff2 --output-file="fonts/$(basename "$font")"
    done
    node build.mjs ${cy-design-system} fonts $out
  '';

  # The fonts' licences have to travel with the binary.
  installPhase = ''
    install -Dm644 -t $out/cyberacme/licenses ${fonts}/OFL.txt ${fonts}/ModeNine-readme.txt
  '';
}
