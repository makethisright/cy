// Renders the proxy's pages as Go templates, once per theme, into <out>/<theme>:
//   node build.mjs <cy-design-system checkout> <themes.json> <fonts> <out>
// <themes.json> is the design system flake's themes output. <fonts>/<theme> holds
// the font files to embed, under the names the theme's stylesheet has for them.
// Every page is one file with no scripts: styles and fonts are inlined.
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import React, { createElement as h, Fragment } from "react";
import { renderToStaticMarkup } from "react-dom/server";

const [designSystem, themesFile, fonts, out] = process.argv.slice(2);
const cy = join(designSystem, "packages/cy");
const read = (...path) => readFileSync(join(...path), "utf8");
const local = (name) => readFileSync(new URL(name, import.meta.url), "utf8");

globalThis.window = { React };
await import(pathToFileURL(join(cy, "components/bundle.js")));
const { Button, Field, PageHead, Registration, RuleStack, SequenceLog, TickStrip } = window.Cy;

// What the pages say, unless a theme has its own words.
const plain = {
  token: { title: "Log in" },
  unavailable: { title: "Box unavailable" },
};
const wording = {
  cyberacme: {
    token: {
      title: "Establish neural link",
      signal: "cobalt",
      sector: "SEC-401",
      fluff: ["ESTEP READY", "***JUMP PAD ACTIVATION INITIATION START***", "***TRANSPORT WHEN READY***", "have a nice run"],
    },
    unavailable: { title: "Neural link severed", sector: "SEC-502" },
  },
};

// The theme's faces as data URLs, for those whose file is in <fonts>.
const faces = ({ id, stylesheet }) => (stylesheet ? read(stylesheet).match(/@font-face \{.*\}/g) ?? [] : [])
  .map((face) => ({ face, file: join(fonts, id, face.match(/fonts\/([^"]+)/)[1]) }))
  .filter(({ file }) => existsSync(file))
  .map(({ face, file }) => face.replace(/url\([^)]*\)/, `url(data:font/${file.split(".").pop()};base64,${readFileSync(file, "base64")})`));

const when = (field, yes, no = "") => `{{if ${field}}}${yes}{{else}}${no}{{end}}`;
const html = (element) => renderToStaticMarkup(element);

const page = ({ title, head = "", signal = "accent", css, body }) => `<!doctype html>
<html lang="en" data-theme="dark" data-signal="${signal}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">${head}
<title>${title}</title>
<style>
${css.join("\n")}
</style>
</head>
<body>
${body}
</body>
</html>
`;

// Two pixel figures and the link between them, on a 16x26 grid.
const HOLLOW = "M5 0h6v6h-6zM6 1h4v4h-4zM4 7h8v10h-8zM5 8h6v8h-6zM0 7h3v10h-3zM1 8h1v8h-1zM13 7h3v10h-3zM14 8h1v8h-1zM4 18h3v8h-3zM5 19h1v6h-1zM9 18h3v8h-3zM10 19h1v6h-1z";
const SOLID = "M5 0h6v6h-6zM4 7h8v10h-8zM0 7h3v10h-3zM13 7h3v10h-3zM4 18h3v8h-3zM9 18h3v8h-3z";
const person = (d) => h("svg", { viewBox: "0 0 16 26" }, h("path", { d }));
const link = (fluff) => h("div", { className: "linkbox" },
  h("div", { className: "link" }, person(HOLLOW), h("b"), person(SOLID)),
  fluff ? h("p", null, fluff.map((line, i) => h(Fragment, { key: i }, i ? h("br") : null, line)), h("i")) : null);

// Two thirds content, one third decoration on the signal colour.
const frame = (theme, { title, sector }, figure, content) => html(
  h("div", { className: "frame" },
    h("main", null,
      h("p", { className: "cy-mark host" }, "{{.Host}}"),
      h("div", { className: "content" }, h(PageHead, { title, size: "article" }), h("div", { dangerouslySetInnerHTML: { __html: content } }))),
    h("aside", { className: "cy-accent-ground", "aria-hidden": "true" },
      h(Registration, null, h("span", { className: "code" }, "{{.Code}}"), h("span", { className: "cy-mark" }, "{{.Status}}")),
      figure,
      h("div", { className: "foot" },
        h(RuleStack, { thickness: 5, gap: 10 }), h(TickStrip, { height: 10 }),
        h("div", { className: "foot-row" },
          h("span", { className: "wordmark" },
            theme.mark ? h("span", { className: "logo", dangerouslySetInnerHTML: { __html: read(theme.mark) } }) : null,
            theme.wordmark),
          sector ? h("span", { className: "cy-mark" }, sector) : null)))));

const field = (error) => html(h(Field, {
  id: "token", name: "token", label: "Access token", type: "password", error,
  required: true, autoFocus: true, autoComplete: "current-password", spellCheck: false,
}));
const login = `<form method="post" action="{{.Action}}">
${html(h(Fragment, null,
  h("input", { type: "hidden", name: "to", value: "{{.Host}}" }),
  h("input", { type: "hidden", name: "next", value: "{{.Next}}" }),
  h("input", { type: "text", name: "username", defaultValue: "{{.Host}}", autoComplete: "username", hidden: true })))}
${when(".Rejected", field("token rejected"), field())}
${html(h(Button, { type: "submit", variant: "primary" }, "Connect"))}
</form>`;

const log = `${html(h(SequenceLog, { lines: [{ label: "Route" }, { label: "Token" }, { label: "Box", status: "fail", value: "No answer" }] }))}
<div class="actions"><a class="cy-btn cy-btn--primary" href="">Reconnect</a>${when(".Retry", '<span class="cy-mark">Retrying every 10s</span>')}</div>`;

for (const theme of Object.values(JSON.parse(read(themesFile)))) {
  const { token, unavailable } = wording[theme.id] ?? plain;
  const tokens = theme.tokens.map((file) => read(file)).join("\n");
  const css = [tokens, ...faces(theme), read(cy, "components/bundle.css"), local("pages.css")];
  // The splash is one line of mono, so it only takes that face.
  const mono = [...tokens.matchAll(/--font-mono: ([^,;]+)/g)].pop()[1];
  const pages = {
    token: page({ ...token, css, body: frame(theme, token, link(token.fluff), login) }),
    unavailable: page({
      ...unavailable,
      head: when(".Retry", '\n<meta http-equiv="refresh" content="10">'),
      css,
      body: frame(theme, unavailable, h("div"), log),
    }),
    splash: page({
      title: "cyacrt",
      css: [tokens, ...faces(theme).filter((f) => f.includes(`font-family: ${mono};`) && f.includes("font-weight: 400;")), local("splash.css")],
      body: html(h("p", null, `[ ${theme.claim ?? theme.wordmark} ]`)),
    }),
  };
  mkdirSync(join(out, theme.id), { recursive: true });
  for (const [file, content] of Object.entries(pages)) writeFileSync(join(out, theme.id, `${file}.html`), content);
}
