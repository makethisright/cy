import { FitAddon } from "@xterm/addon-fit";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { useCallback, useEffect, useRef, useState } from "react";

const { Badge, Button } = window.Cy;

const PATH = "/__cradle/panel";
const HEIGHT_KEY = "cradle-panel-term-height";
const MIN_HEIGHT = 120;

function readHeight() {
  try {
    const n = Number(localStorage.getItem(HEIGHT_KEY));
    if (Number.isFinite(n) && n >= MIN_HEIGHT) return n;
  } catch {
    // Default height below.
  }
  return Math.round(window.innerHeight * 0.36);
}

// themeFromTokens builds an xterm theme from the active cy CSS tokens.
function themeFromTokens() {
  const css = getComputedStyle(document.documentElement);
  const v = (name) => css.getPropertyValue(name).trim();
  const dark = document.documentElement.getAttribute("data-theme") !== "light";
  const accent = v("--accent");
  return {
    background: v("--bg"),
    foreground: v("--ink"),
    cursor: v("--focus"),
    cursorAccent: v("--bg"),
    selectionBackground: accent.startsWith("#") && accent.length === 7 ? `${accent}44` : dark ? "#c8ff1a55" : "#1a1cf533",
    black: dark ? v("--surface-raised") : v("--ink"),
    red: v("--alert-text"),
    green: v("--brand-text") || v("--accent-text"),
    yellow: v("--caution-text"),
    blue: v("--cobalt-text") || v("--info-text"),
    magenta: dark ? "#d38cff" : "#7a2a9e",
    cyan: v("--info-text"),
    white: dark ? v("--ink-muted") : v("--line-strong"),
    brightBlack: dark ? v("--line-strong") : v("--ink-muted"),
    brightRed: dark ? "#ff8ab5" : v("--alert-text"),
    brightGreen: dark ? v("--brand") || v("--accent-text") : "#00852a",
    brightYellow: v("--accent-text"),
    brightBlue: dark ? "#b3b6ff" : v("--cobalt") || v("--info"),
    brightMagenta: dark ? "#e6b8ff" : "#93339c",
    brightCyan: dark ? "#8af1ff" : "#00809a",
    brightWhite: dark ? v("--ink") : v("--surface-raised"),
  };
}

// styleDocument is the document for xterm to make its elements with. The page's
// security policy blocks the text of <style> elements and style attributes, so
// these set the same styles through sheets and element.style, which it allows.
// It also returns a function that adds a sheet, and one that removes them all.
function styleDocument() {
  const sheets = new Set();
  const adopt = (change) => { document.adoptedStyleSheets = change([...document.adoptedStyleSheets]); };
  const addSheet = (css = "") => {
    const sheet = new CSSStyleSheet();
    sheet.replaceSync(css);
    sheets.add(sheet);
    adopt((all) => [...all, sheet]);
    return sheet;
  };
  const createElement = (tag, ...rest) => {
    // A blocked <style> would be reported, so a <template> stands in for it.
    const el = document.createElement(tag === "style" ? "template" : tag, ...rest);
    if (tag === "style") {
      const sheet = addSheet();
      Object.defineProperty(el, "textContent", { set: (css) => sheet.replaceSync(css) });
    } else {
      const setAttribute = el.setAttribute.bind(el);
      el.setAttribute = (name, value) => {
        if (name === "style") el.style.cssText = value;
        else setAttribute(name, value);
      };
    }
    return el;
  };
  const doc = new Proxy(document, {
    get(target, key) {
      if (key === "createElement") return createElement;
      const value = Reflect.get(target, key, target);
      return typeof value === "function" ? value.bind(target) : value;
    },
  });
  return [doc, addSheet, () => adopt((all) => all.filter((sheet) => !sheets.has(sheet)))];
}

// Keys a phone keyboard lacks, shown on touch screens only (ASCII labels).
const KEYS = [
  { label: "Esc", seq: "\u001b", title: "Escape" },
  { label: "Tab", seq: "\t", title: "Tab" },
  { label: "^C", seq: "\u0003", title: "Ctrl+C" },
  { label: "^D", seq: "\u0004", title: "Ctrl+D" },
  { label: "Up", seq: "\u001b[A", title: "Up" },
  { label: "Dn", seq: "\u001b[B", title: "Down" },
  { label: "Lt", seq: "\u001b[D", title: "Left" },
  { label: "Rt", seq: "\u001b[C", title: "Right" },
];

// TerminalPanel is a docked, resizable xterm.js shell for a running box.
export function TerminalPanel({ box, label, onClose }) {
  const hostRef = useRef(null);
  const termRef = useRef(null);
  const sendRef = useRef(() => {});
  const startRef = useRef(() => {});
  const [status, setStatus] = useState({ kind: "connecting" });
  const [height, setHeight] = useState(readHeight);

  useEffect(() => {
    const host = hostRef.current;
    const css = getComputedStyle(document.documentElement);
    const [doc, addSheet, removeStyles] = styleDocument();
    const term = new Terminal({
      documentOverride: doc,
      fontFamily: css.getPropertyValue("--font-mono").trim() || "monospace",
      fontSize: 13,
      lineHeight: 1.15,
      cursorBlink: true,
      cursorStyle: "block",
      scrollback: 5000,
      allowProposedApi: false,
      theme: themeFromTokens(),
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(host);
    // xterm 6.0.0 makes the cells and the scrollbar's style with the global
    // document despite documentOverride.
    const cells = term._core?._renderService?._renderer?.value?._rowFactory;
    if (cells) cells._document = doc;
    for (const el of host.querySelectorAll("style")) addSheet(el.textContent);
    termRef.current = term;
    // Ctrl+` belongs to the page (it hides the panel), not the shell.
    term.attachCustomKeyEventHandler((e) => !(e.ctrlKey && e.key === "`"));

    let ws = null;
    let disposed = false;
    let size = { cols: 0, rows: 0 };

    const send = (msg) => {
      if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify(msg));
    };
    sendRef.current = send;

    const refit = () => {
      if (!host.clientWidth || !host.clientHeight) return;
      try {
        fit.fit();
      } catch {
        return;
      }
      if (term.cols !== size.cols || term.rows !== size.rows) {
        size = { cols: term.cols, rows: term.rows };
        send({ type: "resize", ...size });
      }
    };

    const open = () => {
      refit();
      size = { cols: term.cols, rows: term.rows };
      send({ type: "open", ...size });
    };

    const connect = () => {
      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      const sock = new WebSocket(`${proto}//${window.location.host}${PATH}/boxes/${encodeURIComponent(box)}/shell`);
      ws = sock;
      sock.onopen = open;
      sock.onmessage = (ev) => {
        let msg;
        try {
          msg = JSON.parse(ev.data);
        } catch {
          return;
        }
        switch (msg.type) {
          case "ready":
            term.reset();
            setStatus({ kind: "live", pid: msg.pid });
            return;
          case "output":
            term.write(msg.data);
            return;
          case "exit":
            term.write(`\r\n\u001b[2m[process exited with code ${msg.code}]\u001b[0m\r\n`);
            setStatus({ kind: "exited", code: msg.code });
            return;
          case "error":
            setStatus({ kind: "error", message: msg.message });
            return;
        }
      };
      sock.onclose = () => {
        if (disposed || ws !== sock) return;
        ws = null;
        setStatus((s) => (s.kind === "exited" || s.kind === "error" ? s : { kind: "error", message: "Connection closed." }));
      };
    };

    // start opens a shell, with a new connection if the last one is gone.
    const start = () => {
      setStatus({ kind: "connecting" });
      if (ws?.readyState === WebSocket.OPEN) open();
      else connect();
    };
    startRef.current = start;

    const restyle = () => {
      const css = getComputedStyle(document.documentElement);
      term.options.fontFamily = css.getPropertyValue("--font-mono").trim() || "monospace";
      term.options.theme = themeFromTokens();
      void document.fonts?.ready.then(() => !disposed && refit());
    };
    window.addEventListener("themechange", restyle);

    const onData = term.onData((data) => send({ type: "input", data }));
    const ro = new ResizeObserver(() => refit());
    ro.observe(host);
    void document.fonts?.ready.then(() => !disposed && refit());
    start();
    term.focus();

    return () => {
      disposed = true;
      window.removeEventListener("themechange", restyle);
      ro.disconnect();
      onData.dispose();
      ws?.close();
      term.dispose();
      removeStyles();
      termRef.current = null;
      sendRef.current = () => {};
      startRef.current = () => {};
    };
  }, [box]);

  const restart = useCallback(() => {
    startRef.current();
    termRef.current?.focus();
  }, []);

  const onDragStart = (e) => {
    e.preventDefault();
    const startY = e.clientY;
    const startH = e.currentTarget.parentElement.offsetHeight; // can be less than height in a small window
    const max = Math.max(MIN_HEIGHT, window.innerHeight - 160);
    let next = startH;
    const move = (ev) => {
      next = Math.min(max, Math.max(MIN_HEIGHT, startH + (startY - ev.clientY)));
      setHeight(next);
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      try {
        localStorage.setItem(HEIGHT_KEY, String(Math.round(next)));
      } catch {
        // Height resets on reload.
      }
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
  };

  const badge =
    status.kind === "live" ? <Badge tone="accent" dot>LIVE</Badge>
      : status.kind === "exited" ? <Badge tone="caution">EXIT {status.code}</Badge>
      : status.kind === "error" ? <Badge tone="alert">ERROR</Badge>
      : <Badge dot>LINKING</Badge>;

  return (
    <section className="tty" style={{ height }} aria-label={`Shell for ${label}`}>
      <div className="tty__grip" role="separator" aria-orientation="horizontal" aria-label="Resize terminal" onPointerDown={onDragStart} />
      <header className="tty__head">
        <span className="tty__code">TTY</span>
        {badge}
        <span className="tty__cwd" title={label}>
          {label}
          {status.kind === "live" ? ` / pid ${status.pid}` : ""}
        </span>
        <span className="tty__actions">
          {status.kind === "exited" || status.kind === "error" ? (
            <Button size="xs" variant="ghost" onClick={restart}>New shell</Button>
          ) : (
            <Button size="xs" variant="ghost" onClick={() => sendRef.current({ type: "kill" })} disabled={status.kind !== "live"} title="End the shell">Kill</Button>
          )}
          <Button size="xs" variant="ghost" onClick={onClose} title="Close shell (Ctrl+`)">Close</Button>
        </span>
      </header>
      {status.kind === "error" ? <div className="tty__error">{status.message}</div> : null}
      <div className="tty__screen" ref={hostRef} onClick={() => termRef.current?.focus()} />
      <div className="tty__keys" aria-label="Terminal keys">
        {KEYS.map((k) => (
          <button
            key={k.label} type="button" className="tty__key" title={k.title}
            onPointerDown={(e) => e.preventDefault()}
            onClick={() => sendRef.current({ type: "input", data: k.seq })}
          >
            {k.label}
          </button>
        ))}
      </div>
    </section>
  );
}
