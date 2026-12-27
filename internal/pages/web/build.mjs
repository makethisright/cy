// Renders the proxy's pages as Go templates, once per theme, into <out>/<theme>:
//   node build.mjs <cy-design-system checkout> <themes.json> <fonts> <panel> <out>
// <themes.json> is the design system flake's themes output. <fonts>/<theme> holds
// the font files to embed, under the names the theme's stylesheet has for them.
// Every page is one file with no scripts: styles and fonts are inlined. <panel>
// has the files of the admin panel (internal/panel/web), which does have a script.
// They go into <out>/<theme>/panel, with the theme in the stylesheet.
import { copyFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import React, { createElement as h, Fragment } from "react";
import { renderToStaticMarkup } from "react-dom/server";

const [designSystem, themesFile, fonts, panel, out] = process.argv.slice(2);
const cy = join(designSystem, "packages/cy");
const read = (...path) => readFileSync(join(...path), "utf8");
const local = (name) => readFileSync(new URL(name, import.meta.url), "utf8");

globalThis.window = { React };
await import(pathToFileURL(join(cy, "components/bundle.js")));
const { Button, Field, Heading, Notice, PageHead, Registration, RuleStack, SequenceLog, TickStrip } = window.Cy;

// What the pages say, unless a theme has its own words.
const plain = {
  login: { title: "Log in" },
  unavailable: { title: "Box unavailable" },
};
const wording = {
  cyberacme: {
    login: {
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

// Theme logo SVG, or plain wordmark text if no lockup exists.
const logo = ({ lockup, wordmark }) =>
  lockup ? read(lockup).replace("<svg ", `<svg class="logo" role="img" aria-label="${wordmark}" `) : wordmark;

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
          h("span", { className: "wordmark", dangerouslySetInnerHTML: { __html: logo(theme) } }),
          sector ? h("span", { className: "cy-mark" }, sector) : null)))));

const failed = (label) => `{{with .Error}}${html(h(Notice, { tone: "alert", label }, "{{.}}"))}{{end}}`;
const login = `${failed("No access")}
{{range .Methods}}${when(".Field", `<form method="post" action="{{.URL}}">
${html(h(Fragment, null,
  h("input", { type: "text", name: "username", defaultValue: "{{$.Host}}", autoComplete: "username", hidden: true }),
  h(Field, {
    id: "{{.Field}}", name: "{{.Field}}", label: "{{.Label}}", type: "password",
    required: true, autoFocus: true, autoComplete: "current-password", spellCheck: false,
  }),
  h(Button, { type: "submit", variant: "primary" }, "Connect")))}
</form>`, '<div class="actions"><a class="cy-btn cy-btn--primary" href="{{.URL}}">{{.Label}}</a></div>')}{{end}}`;

const log = `${html(h(SequenceLog, { lines: [{ label: "Route" }, { label: "Token" }, { label: "Box", status: "fail", value: "No answer" }] }))}
<div class="actions"><a class="cy-btn cy-btn--primary" href="">Reconnect</a>${when(".Retry", '<span class="cy-mark">Retrying every 10s</span>')}</div>`;

// The page for approving access requests. Everything a box wrote (names and
// reason) is template output, so html/template escapes it.
const button = (label, action, variant) => html(h(Button, { type: "submit", name: "do", value: action, variant, size: "s" }, label));
const decide = `<form class="decide" method="post" action="{{$.Data.Action}}"><input type="hidden" name="id" value="{{.ID}}">
${button("Approve", "approve", "primary")}${button("Deny", "deny")}</form>`;
const utc = (field) => `{{${field}.UTC.Format "2006-01-02 15:04 UTC"}}`;
const param = (label, value) => `<div><dt>${label}</dt><dd>${value}</dd></div>`;
const list = (field) => `<ul class="names">{{range ${field}}}<li><code>{{.}}</code></li>{{end}}</ul>`;
const requested = `{{with .Data.Access.Request}}<section>
${html(h(Heading, null, "Request {{.ID}}"))}
<dl class="cy-params">
${param("Box", "<code>{{.Box}}</code>")}
${param("DNS names", list(".Names"))}
${param("Through service", "<code>{{.Service}}</code>")}
${param("Reason given by the box", '<p class="words">{{.Reason}}</p>')}
${param("Requested", utc(".Created"))}
${param("Status", `{{.Status}}{{with .By}} by {{.}}{{end}}{{if not .Decided.IsZero}}, ${utc(".Decided")}{{end}}{{with .Note}}<p class="words">{{.}}</p>{{end}}`)}
</dl>
{{if eq .Status "pending"}}
${html(h(Notice, { tone: "caution", label: "Applies to" }, h("div", { dangerouslySetInnerHTML: { __html:
  `<p>Approving gives the names to <strong>every box</strong> of network <code>{{.Network}}</code>:</p>${list("$.Data.Access.Boxes")}` } })))}
${decide}
{{end}}
</section>{{end}}`;
const pending = `<section>
${html(h(Heading, null, "{{if .Data.Access.Request}}Other pending requests{{else}}Pending requests{{end}}"))}
{{if .Data.Access.Pending}}<div class="cy-tablewrap"><table class="cy-table"><thead><tr><th>Request</th><th>Box</th><th>DNS names</th><th>Service</th></tr></thead><tbody>
{{range .Data.Access.Pending}}<tr><td><a href="{{.URL}}">{{.ID}}</a></td><td class="cy-table__code">{{.Box}}</td><td>${list(".Names")}</td><td class="cy-table__code">{{.Service}}</td></tr>
{{end}}</tbody></table></div>{{else}}<p>None.</p>{{end}}
</section>`;
const access = `<section>
${html(h(Heading, null, "Existing access"))}
{{if .Data.Access.Access}}<div class="cy-tablewrap"><table class="cy-table"><thead><tr><th>Network</th><th>DNS name</th><th>Service</th><th>Approved</th><th></th></tr></thead><tbody>
{{range .Data.Access.Access}}<tr><td class="cy-table__code">{{.Network}}</td><td><code>{{.Name}}</code></td><td class="cy-table__code">{{.Service}}</td>
{{if .Approved.IsZero}}<td>set on the host</td><td></td>
{{else}}<td>by {{.By}} for {{.Box}}, ${utc(".Approved")}</td><td><form method="post" action="{{$.Data.Action}}"><input type="hidden" name="network" value="{{.Network}}"><input type="hidden" name="service" value="{{.Service}}"><input type="hidden" name="name" value="{{.Name}}">${button("Revoke", "revoke", "danger")}</form></td>{{end}}</tr>
{{end}}</tbody></table></div>
<p>Revoking removes the route. Connections that are open stay open.</p>{{else}}<p>None.</p>{{end}}
</section>`;
const requests = `<main class="doc">
<p class="cy-mark host">{{.Host}}</p>
${html(h(PageHead, { title: "Access requests" }))}
${failed("Failed")}
${requested}
${pending}
${access}
</main>`;

// The panel has all its themes loaded at once, so a theme's own tokens apply
// only under its data-brand. cy's apply everywhere, under the others'.
const scoped = (brand, css) => css
  .replace(/:root,\s*\[data-theme="dark"\]\s*\{/g,
    `[data-brand="${brand}"], [data-brand="${brand}"][data-theme="dark"], [data-brand="${brand}"] [data-theme="dark"]:not([data-brand]) {`)
  .replace(/:root\s*\{/g, `[data-brand="${brand}"] {`)
  .replace(/\[data-theme="light"\]\s*\{/g,
    `[data-brand="${brand}"][data-theme="light"], [data-brand="${brand}"] [data-theme="light"]:not([data-brand]) {`);

// What the panel's settings show about a theme, and its logo.
const brandTemplate = (theme) => {
  const { name, color } = JSON.parse(read(dirname(theme.tokens.at(-1)), "tokens.json"));
  const mode = (id) => color.themes.find((t) => t.id === id).name;
  return html(h("template", {
    className: "brand",
    "data-id": theme.id, "data-name": name, "data-wordmark": theme.wordmark,
    "data-dark": mode("dark"), "data-light": mode("light"),
    dangerouslySetInnerHTML: { __html: logo(theme) },
  }));
};

for (const theme of Object.values(JSON.parse(read(themesFile)))) {
  const { login: words, unavailable } = wording[theme.id] ?? plain;
  const tokens = theme.tokens.map((file) => read(file)).join("\n");
  const base = [tokens, ...faces(theme), read(cy, "components/bundle.css")];
  const css = [...base, local("pages.css")];
  // The splash is one line of mono, so it only takes that face.
  const mono = [...tokens.matchAll(/--font-mono: ([^,;]+)/g)].pop()[1];
  const pages = {
    login: page({ ...words, css, body: frame(theme, words, link(words.fluff), login) }),
    unavailable: page({
      ...unavailable,
      head: when(".Retry", '\n<meta http-equiv="refresh" content="10">'),
      css,
      body: frame(theme, unavailable, h("div"), log),
    }),
    requests: page({ title: "Access requests", css, body: requests }),
    splash: page({
      title: "cradle",
      css: [tokens, ...faces(theme).filter((f) => f.includes(`font-family: ${mono};`) && f.includes("font-weight: 400;")), local("splash.css")],
      body: html(h("p", null, `[ ${theme.claim ?? theme.wordmark} ]`)),
    }),
  };
  mkdirSync(join(out, theme.id, "panel"), { recursive: true });
  for (const [file, content] of Object.entries(pages)) writeFileSync(join(out, theme.id, `${file}.html`), content);
  // One brand.html and brand.css for each theme the panel offers. package.nix
  // adds the others' to the default theme's panel.html and panel.css.
  const brand = brandTemplate(theme);
  const own = theme.tokens.slice(1).map((file) => scoped(theme.id, read(file)));
  const brandCSS = [...own, ...faces(theme)].join("\n");
  writeFileSync(join(out, theme.id, "panel", "brand.html"), brand);
  writeFileSync(join(out, theme.id, "panel", "brand.css"), brandCSS);
  writeFileSync(join(out, theme.id, "panel", "panel.html"), read(panel, "panel.html")
    .replace("<html ", `<html data-brand="${theme.id}" `)
    .replace("<!-- brand -->", () => `${brand}\n<!-- themes -->`));
  copyFileSync(join(panel, "panel.js"), join(out, theme.id, "panel", "panel.js"));
  writeFileSync(join(out, theme.id, "panel", "panel.css"),
    [read(theme.tokens[0]), read(cy, "components/bundle.css"), read(panel, "panel.css"), brandCSS].join("\n"));
}
