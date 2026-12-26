import "./globals.js";
import "cy";
import { createContext, useContext, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { Controls, Handle, MarkerType, Position, ReactFlow, useConnection } from "@xyflow/react";
import "@xyflow/react/dist/base.css";
import "./panel.css";
import { NODE, boxesBehind, connected, edgeID, effects, fullName, matches, namesIn, ownName, place, problems, routeOf } from "./graph.js";

const { Addon, Badge, Button, Checkbox, Field, Icon, Input, InputGroup, Loader, Metric, Modal, Notice, Panel: Box, Select, StatusBar, Table, Tabs } = window.Cy;

const PATH = "/__cradle/panel";
const POLL = 5000;
const KINDS = [
  { kind: "endpoint", title: "Endpoints", icon: "external" },
  { kind: "box", title: "Boxes", icon: "terminal" },
  { kind: "network", title: "Networks", icon: "layers" },
  { kind: "service", title: "Services", icon: "settings" },
  { kind: "missing", title: "Hosts without a route", icon: "alert" },
];
const iconOf = (kind) => KINDS.find((k) => k.kind === kind).icon;

// The embedded fonts only include ASCII, so keep UI text ASCII-only.
const describe = (node) => [node.status, node.detail].filter(Boolean).join(" / ");

const ENDED = "Your session for this panel has ended. Reload the page to sign in.";

// post sends an action request. Handler errors include the HTTP status as error.code.
async function post(path, body) {
  const answer = await fetch(PATH + path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });
  if (answer.ok) return;
  if (answer.status === 401 || answer.status === 403) throw new Error(ENDED);
  const text = await answer.json().then((a) => a.error, () => null);
  throw text === null ? new Error("The daemon didn't respond.") : Object.assign(new Error(text), { code: answer.status });
}

// useGraph polls the tenant graph while the page is visible, and on reload. It
// keeps the previous graph on error and skips updates when the response is unchanged.
function useGraph(tenant) {
  const [state, setState] = useState({});
  const reload = useRef(null);
  useEffect(() => {
    let timer, last, request;
    const stop = () => {
      clearTimeout(timer);
      request?.abort();
    };
    const load = async () => {
      stop();
      if (document.hidden) return;
      const { signal } = request = new AbortController();
      let again = true;
      try {
        const answer = await fetch(`${PATH}/graph?${new URLSearchParams({ tenant })}`, { signal });
        if (answer.status === 401 || answer.status === 403) {
          again = false;
          throw new Error(ENDED);
        }
        const text = await answer.text();
        if (signal.aborted) return;
        if (!answer.ok) throw new Error(answer.status === 404 ? "Tenant not found or access denied." : "The daemon didn't respond.");
        const graph = text === last ? null : JSON.parse(text);
        setState((old) => ({ graph: graph ?? old.graph, at: new Date() }));
        last = text;
      } catch (error) {
        if (signal.aborted) return;
        setState((old) => ({ ...old, error: error.message }));
      }
      if (again) timer = setTimeout(load, POLL);
    };
    reload.current = load;
    setState({});
    load();
    document.addEventListener("visibilitychange", load);
    return () => {
      stop();
      document.removeEventListener("visibilitychange", load);
    };
  }, [tenant]);
  return { ...state, reload: () => reload.current() };
}

// View holds the graph, search and selection state, highlight set, and action/dialog callbacks.
const View = createContext(null);

const portText = (n) => (n.port ? `${n.name} :${n.port}${n.public ? " public" : ""}` : n.name);

function edgeLabel(edge) {
  if (edge.kind === "missing") return "no route";
  const names = (edge.names ?? []).map(portText);
  if (names.length === 0) return undefined;
  const first = names[0].length > 24 ? `${names[0].slice(0, 21)}...` : names[0]; // it has to fit between two nodes
  return names.length > 1 ? `${first} +${names.length - 1}` : first;
}

function GraphNode({ data: node }) {
  const { selected, lit, select } = useContext(View);
  const connecting = useConnection((c) => c.inProgress);
  const canRoute = node.actions?.includes("route");
  const state = [
    "node", `node--${node.kind}`, node.problems && "node--problem",
    selected === node.id && "node--selected", !lit.has(node.id) && "node--dim",
  ].filter(Boolean).join(" ");
  return (
    <>
      <Handle type="target" position={Position.Left} isConnectable={!!node.route} isConnectableStart={false} className={connecting && node.route ? "drop" : undefined} />
      <button type="button" className={state} aria-pressed={selected === node.id} onClick={() => select(node.id)}>
        <span className="node__kind cy-mark">
          <Icon name={iconOf(node.kind)} /> {node.kind}
          {node.problems ? <Badge tone="alert">Problem</Badge> : null}
        </span>
        <span className="node__name">{node.name}</span>
        <span className="node__detail">{describe(node)}</span>
      </button>
      <Handle type="source" position={Position.Right} isConnectable={canRoute} className={canRoute ? "handle" : undefined} title={canRoute ? "Drag to a service to add a route" : undefined} />
    </>
  );
}
const nodeTypes = { cradle: GraphNode };

function Flow() {
  const { graph, selected, lit, select, open } = useContext(View);
  const [nodes, setNodes] = useState([]);
  useEffect(() => {
    const at = place(graph);
    setNodes((old) => graph.nodes.map((node) => {
      const was = old.find((n) => n.id === node.id);
      return {
        id: node.id, type: "cradle", data: node, ...NODE, measured: was?.measured,
        moved: was?.moved, position: was?.moved ? was.position : at.get(node.id),
      };
    }));
  }, [graph]);
  const edges = graph.edges.map((edge) => {
    const id = edgeID(edge);
    return {
      id, source: edge.from, target: edge.to, label: edgeLabel(edge),
      className: [
        "edge", `edge--${edge.kind}`, edge.problems && "edge--problem",
        edge.names?.some((n) => n.name === "default") && "edge--default", edge.names?.some((n) => n.public) && "edge--public",
        selected === id && "edge--selected", !lit.has(id) && "edge--dim",
      ].filter(Boolean).join(" "),
      markerEnd: edge.kind === "member" ? undefined : { type: MarkerType.ArrowClosed, color: "var(--line-strong)" },
    };
  });
  if (nodes.length === 0) return null; // or it would fit an empty view
  return (
    <ReactFlow
      nodes={nodes} edges={edges} nodeTypes={nodeTypes}
      onNodesChange={(changes) => setNodes((old) => changes.applyTo(old))}
      onNodeDragStop={(_, dragged) => setNodes((old) => old.map((n) => (n.id === dragged.id ? { ...n, moved: true } : n)))}
      onEdgeClick={(_, edge) => select(edge.id)} onPaneClick={() => select(null)}
      onConnect={({ source, target }) => open(RouteDialog, { from: source, to: target })} isValidConnection={({ source, target }) => source !== target}
      connectionRadius={40} connectOnClick={false}
      nodesFocusable={false} edgesFocusable={false} elementsSelectable={false} deleteKeyCode={null}
      fitView fitViewOptions={{ padding: "40px", maxZoom: 1 }} minZoom={0.1} maxZoom={2}
    >
      <Controls showInteractive={false} />
    </ReactFlow>
  );
}

const Link = ({ id, children }) => {
  const { select } = useContext(View);
  return <button type="button" className="link" onClick={() => select(id)}>{children}</button>;
};

const Names = ({ edge }) => {
  const { open } = useContext(View);
  return (
    <ul className="names">
      {(edge.names ?? []).map((n) => (
        <li key={n.name}>
          <code>{n.url ? <a href={n.url} target="_blank" rel="noreferrer">{n.url}</a> : n.name}</code>
          {n.port ? ` ${n.name}, port ${n.port}` : null} {n.public ? <Badge tone="caution">Public</Badge> : null}
          {edge.kind === "route" ? <Button size="xs" className="remove" aria-label={`Remove ${n.name}`} onClick={() => open(RouteDialog, { from: edge.from, remove: n.name })}>Remove</Button> : null}
        </li>
      ))}
    </ul>
  );
};

// Actions renders the available action buttons for a node.
function Actions({ node }) {
  const { run, open } = useContext(View);
  const [kind, name] = node.id.split(":");
  const box = kind === "box";
  const path = box ? "boxes" : "services";
  const dialogs = {
    route: () => open(RouteDialog, { from: node.id }),
    edit: () => open(box ? BoxDialog : ServiceDialog, { node }),
    remove: () => open(box ? RemoveBox : RemoveService, { node, remove: true }),
  };
  return node.actions ? (
    <div className="actions">
      {node.actions.map((action) => (
        <Button key={action} size="s" className={action === "remove" ? "remove" : undefined} onClick={dialogs[action] ?? (() => run(`/${path}/${name}/${action}`, `${node.name}: ${action} requested.`))}>
          {action === "route" ? "Add route" : action}
        </Button>
      ))}
    </div>
  ) : null;
}

// Dialog confirms a change and calls send. On 400 errors it stays open and
// shows the error; otherwise saved receives the error or returned message.
function Dialog({ title, code, button = "Save", danger, disabled, send, close, saved, children }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState();
  const save = async (event) => {
    event.preventDefault();
    setBusy(true);
    try {
      saved(null, await send());
    } catch (failure) {
      if (failure.code !== 400) return saved(failure); // change may be saved, or graph is stale
      setError(failure.message);
      setBusy(false);
    }
  };
  return (
    <Modal
      open onClose={close} size="m" tone={danger ? "danger" : "default"} title={title} code={code}
      footer={(
        <>
          <Button onClick={close} data-autofocus={button === "Remove" ? "" : undefined}>Cancel</Button>
          <Button type="submit" form="dialog" variant={danger ? "danger" : "primary"} disabled={busy || disabled}>{button}</Button>
        </>
      )}
    >
      <form id="dialog" className="form" onSubmit={save}>
        {children}
        {error ? <Notice tone="alert" label="Refused">{error}</Notice> : null}
      </form>
    </Modal>
  );
}

// Effects shows how route changes affect open connections and running boxes.
const Effects = ({ of: { breaks, cut, restart } }) => (
  <>
    {breaks ? <Notice tone="caution">This restarts the tenant's router and breaks open connections for all its boxes.</Notice> : null}
    {cut.length && !breaks ? <Notice tone="caution">This removes the last route for network <code>{cut.join(", ")}</code> and breaks open connections for its boxes.</Notice> : null}
    {restart.length ? <Notice tone="caution"><code>{restart.join(", ")}</code> must restart to apply this change.</Notice> : null}
  </>
);
const restartText = ({ restart }) => (restart.length ? ` Restart ${restart.join(", ")} to apply this change.` : "");

// RouteDialog adds or removes routes for a network or service, keeping the
// graph snapshot it opened with for conflict checks.
function RouteDialog({ graph, from, to: target, remove, ...dialog }) {
  const services = graph.nodes.filter((n) => n.kind === "service" && n.route && n.id !== from);
  const [to, setTo] = useState(target ?? services[0]?.id);
  const [text, setText] = useState(null); // null: the service's own name
  const [sure, setSure] = useState(false);
  const client = graph.nodes.find((n) => n.id === from);
  const service = services.find((n) => n.id === to);
  const typed = text ?? service?.route ?? "";
  const names = remove ? [remove] : service ? namesIn(typed) : [];
  const changes = names
    .map((name) => ({ name, was: routeOf(graph, from, name), to: remove ? "" : service?.name ?? "" }))
    .filter((c) => c.was !== c.to);
  const boxes = boxesBehind(graph, from);
  const does = effects(graph, changes.map((c) => ({ ...c, from })));
  const risky = changes.some((c) => c.name === "default" && c.was);
  const send = async () => {
    await post("/routes", { from, changes });
    return does.restart.length ? `Saved.${restartText(does)}` : "";
  };
  const effect = ({ name, was, to: next }) => {
    if (next) return was ? `moves from ${was} to ${next}` : `leads to ${next}`;
    if (name === "default") return "Everything without a route of its own can no longer be reached.";
    const fallback = name.endsWith(`.${ZONE}`) ? "" : routeOf(graph, from, "default"); // those need a route of their own
    return fallback ? `goes through ${fallback} instead, by the default route` : "can no longer be reached";
  };
  return (
    <Dialog
      {...dialog} send={send} title={remove ? "Remove route" : "Add route"} code={`From ${client.kind} ${client.name}`}
      button={remove ? "Remove" : "Save"} danger={remove || risky} disabled={changes.length === 0 || (risky && !sure)}
    >
      {remove ? null : (
        <>
          <Select label="To service" value={to} onChange={(id) => { setTo(id); setSure(false); }} options={services.map(serviceOption)} />
          <Field
            label="Names" value={typed} onChange={(e) => { setText(e.target.value); setSure(false); }} data-autofocus="" {...plain}
            hint="DNS names with spaces between them, or default for everything without a route of its own."
          />
        </>
      )}
      {changes.length ? (
        <ul>{changes.map((c) => <li key={c.name}>{c.name === "default" && !c.to ? null : <><code>{c.name}</code>{" "}</>}{effect(c)}</li>)}</ul>
      ) : <p>{names.length ? "These routes exist already." : "Enter a name."}</p>}
      <p>{boxes.length ? <>This applies to {boxes.length === 1 ? "box" : "boxes"} <code>{boxes.join(", ")}</code>.</> : "No box uses this yet."}{does.breaks || does.cut.length ? null : " Open connections stay open."}</p>
      <Effects of={does} />
      {risky ? <Checkbox label="Change where all other traffic goes" checked={sure} onChange={setSure} /> : null}
    </Dialog>
  );
}

const ZONE = "cyac.internal";
const plain = { spellCheck: false, autoCapitalize: "none", autoComplete: "off" };
const serviceOption = (n) => ({ value: n.id, label: n.name, code: n.detail });

// SecretValue accepts a single line because password inputs silently strip newlines.
function SecretValue({ value, onChange, instead = " Use cradle secret set.", ...rest }) {
  const [lines, setLines] = useState(false);
  return (
    <Field
      label="Value" type="password" value={value} hint="Single line. Not shown again." {...plain} {...rest} onChange={(e) => { setLines(false); onChange(e.target.value); }}
      onPaste={(e) => {
        const more = e.clipboardData.getData("text").trim().includes("\n");
        setLines(more);
        if (more) e.preventDefault();
      }}
      error={lines ? `Multi-line values aren't supported here.${instead}` : undefined}
    />
  );
}

const NEW = "new";
const sentence = (text) => text && `${text[0].toUpperCase()}${text.slice(1)}.`;

// ServiceDialog creates a prefab service (Type=) or edits an existing node's
// settings, building fields from the service type.
function ServiceDialog({ graph, node, ...dialog }) {
  const { tenant, types, secrets } = graph;
  const [name, setName] = useState(node?.name ?? "");
  const [settings, setSettings] = useState(() => Object.fromEntries((node?.settings ?? []).map((s) => [s.key, s.value])));
  const [added, setAdded] = useState({}); // the new secret of each setting with NEW
  const type = types.find((t) => t.name === settings.Type) ?? types[0];
  // An empty tenant has no direct in its graph.
  const exits = graph.nodes.length ? graph.nodes.filter((n) => n.route === "default") : [{ id: "direct", name: "direct", detail: "internet" }];
  const [via, setVia] = useState((exits.find((n) => n.name === "direct") ?? exits[0]).id);
  const networks = graph.nodes.filter((n) => n.kind === "network" && n.actions);
  const [used, setUsed] = useState([]); // the networks that can use it

  const files = type.settings.filter((s) => s.file);
  const valueOf = ({ key, file, required }) => settings[key] ?? (file && required && !node ? NEW : "");
  const free = (own) => (secrets.some((s) => ownName(s.name) === own) ? "" : own);
  const secretOf = ({ key }) => ({ name: free(files.length > 1 ? `${name}-${key.toLowerCase()}` : name), value: "", ...added[key] });
  const fresh = files.filter((s) => valueOf(s) === NEW).map(secretOf);
  const set = (key, value) => setSettings((old) => ({ ...old, [key]: value }));
  const setSecret = (key, part) => setAdded((old) => ({ ...old, [key]: { ...old[key], ...part } }));

  const service = fullName(name, tenant);
  const host = `${name}.${ZONE}`;
  const exit = exits.find((n) => n.id === via).name;
  const chosen = networks.filter((n) => used.includes(n.id));
  const does = effects(graph, node ? [] : [
    { from: `service:${service}`, was: "", to: exit },
    ...chosen.map((n) => ({ from: n.id, was: "", to: name })),
  ]);
  const boxes = [...new Set(chosen.flatMap((n) => boxesBehind(graph, n.id)))];
  const send = async () => {
    const body = {
      settings: Object.fromEntries(type.settings.map((s) => [s.key, valueOf(s) === NEW && s.file ? `secret:${secretOf(s).name}` : valueOf(s).trim()])),
      secrets: Object.fromEntries(fresh.map((s) => [s.name, s.value])),
    };
    if (node) {
      await post(`/services/${service}`, body);
      return `Updated ${name}.`;
    }
    await post("/services", { ...body, tenant, name, type: type.name, via: exit, networks: chosen.map((n) => n.name) });
    return `Added ${name}.${chosen.length ? ` Boxes can reach it at http://${host}.` : ""}${restartText(does)}`;
  };
  const complete = name && type.settings.every((s) => !s.required || valueOf(s)) && fresh.every((s) => s.name && s.value);
  return (
    <Dialog {...dialog} send={send} title={node ? "Edit service" : "New service"} code={node ? `Service ${name}` : `Tenant ${tenant}`} disabled={!complete}>
      {types.length > 1 && !node ? <Select label="Type" value={type.name} onChange={(t) => set("Type", t)} options={types.map((t) => ({ value: t.name, label: t.name }))} /> : null}
      <p><code>{type.name}</code> is {type.about}.</p>
      {node ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" hint="Lowercase letters, digits, and dashes." />}
      {type.settings.map((s) => {
        const props = { label: s.key.replace(/([a-z])([A-Z])/g, "$1 $2"), value: valueOf(s), hint: sentence(s.usage), code: s.required ? "Required" : undefined };
        if (!s.file) return <Field key={s.key} {...props} {...plain} onChange={(e) => set(s.key, e.target.value)} />;
        return (
          <fieldset key={s.key}>
            <Select
              {...props} onChange={(v) => set(s.key, v)}
              options={[
                { value: NEW, label: "New secret" }, ...(s.required ? [] : [{ value: "", label: "None" }]),
                ...secrets.map(({ name }) => ({ value: `secret:${ownName(name)}`, label: ownName(name), code: "secret" })),
              ]}
            />
            {valueOf(s) === NEW ? (
              <>
                <Field label="Secret name" value={secretOf(s).name} onChange={(e) => setSecret(s.key, { name: e.target.value })} {...plain} />
                <SecretValue value={secretOf(s).value} onChange={(value) => setSecret(s.key, { value })} />
              </>
            ) : null}
          </fieldset>
        );
      })}
      {node ? <p>Saving restarts the service if it is running.</p> : (
        <>
          <Select label="Reaches its hosts through" value={via} onChange={setVia} options={exits.map(serviceOption)} />
          <fieldset>
            <legend className="cy-mark">Networks that can use it</legend>
            {networks.map((n) => (
              <Checkbox key={n.id} label={n.name} checked={used.includes(n.id)} onChange={(on) => setUsed((old) => (on ? [...old, n.id] : old.filter((id) => id !== n.id)))} />
            ))}
            {networks.length ? null : <p>This tenant has no networks yet.</p>}
          </fieldset>
          <p>{boxes.length ? <>{boxes.length === 1 ? "Box" : "Boxes"} <code>{boxes.join(", ")}</code> can reach it at <code>http://{host}</code>.</> : "No box can reach it yet."}</p>
          <Effects of={does} />
        </>
      )}
    </Dialog>
  );
}

function RemoveService({ graph, node, remove, ...dialog }) {
  const name = (id) => graph.nodes.find((n) => n.id === id).name;
  const routes = graph.edges.filter((e) => e.kind === "route");
  const clients = routes.filter((e) => e.to === node.id);
  const own = routes.filter((e) => e.from === node.id);
  const send = async () => {
    await post(`/services/${node.id.split(":")[1]}/remove`);
    return `Removed ${node.name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove service" code={`Service ${node.name}`} button="Remove" danger disabled={clients.length > 0}>
      {clients.length ? <p>Remove routes to this service first (from <code>{clients.map((e) => name(e.from)).join(", ")}</code>).</p> : <p>This stops the service and deletes its settings. Its secrets are kept.</p>}
      {clients.length ? null : <Effects of={effects(graph, own.flatMap((e) => e.names.map(() => ({ from: e.from, was: name(e.to), to: "" }))))} />}
    </Dialog>
  );
}

const BOX_FIELDS = [
  { key: "CPU", label: "CPUs", hint: "Default 1." },
  { key: "Memory", label: "Memory", hint: "Such as 512M or 4G. A number without a unit is in MiB. Default 1G." },
  { key: "DiskSize", label: "Disk", hint: "Default 50G. A disk can grow, but not shrink." },
];
const MORE_BOX_FIELDS = [
  { key: "Exec", label: "Command", hint: "Replaces the image's command." },
  { key: "User", label: "User", hint: "The user that the command runs as." },
  { key: "WorkingDirectory", label: "Working directory", hint: "The directory that the command runs in." },
  { key: "Volume", label: "Volumes", multiline: true, rows: 3, hint: "Paths in the box to keep when the image changes, one per line." },
  { key: "DataSize", label: "Data disk", hint: "The size of the disk for volumes. Default: the same as Disk." },
  { key: "MemoryMin", label: "Minimum memory", hint: "Memory that the host never takes back. Default: a quarter." },
];

const linesOf = (text) => text.split("\n").map((line) => line.trim()).filter(Boolean);

// BoxDialog creates a box or edits node. It sends only the settings that were
// edited, and gets the names of variables without their values. Names with
// spaces come as "(not shown)", and can't be edited.
function BoxDialog({ graph, node, ...dialog }) {
  const { tenant } = graph;
  const networks = graph.nodes.filter((n) => n.kind === "network" && n.actions).map((n) => n.name);
  const [was] = useState(() => {
    const all = (key) => (node?.settings ?? []).filter((s) => s.key === key).map((s) => s.value).join("\n");
    const keys = ["Network", "Root", "Autostart", "Image", ...[...BOX_FIELDS, ...MORE_BOX_FIELDS].map((f) => f.key)];
    return Object.fromEntries(keys.map((key) => [key, all(key)]));
  });
  const [name, setName] = useState(node?.name ?? "");
  const [form, setForm] = useState({ ...was, Network: was.Network || (networks[0] ?? "") });
  const [had] = useState(() => [...new Set((node?.settings ?? []).filter((s) => s.key === "Env").map((s) => s.value))].filter((name) => !name.includes(" ")));
  const [env, setEnv] = useState(() => had.map((name) => ({ id: name, name, kept: true, value: "" })));
  const [start, setStart] = useState(true);

  const set = (key, value) => setForm((old) => ({ ...old, [key]: value }));
  const setVariable = (id, part) => setEnv((old) => old.map((v) => (v.id === id ? { ...v, ...part } : v)));
  const changed = Object.keys(form).filter((key) => linesOf(form[key]).join("\n") !== was[key]);
  const autostart = ["yes", "true", "1"].includes(form.Autostart);
  const running = !!node?.actions.includes("stop");
  const names = env.map((v) => v.name.trim());
  const twice = names.find((name, i) => name && names.indexOf(name) < i);
  const newEnv = Object.fromEntries([
    ...had.filter((name) => !names.includes(name)).map((name) => [name, null]),
    ...env.filter((v) => !v.kept || v.value).map((v) => [v.name.trim(), v.value]),
  ]);
  const envEdited = Object.keys(newEnv).length > 0;
  const replaces = node && form.Image.trim() && form.Root !== "keep" && (changed.includes("Image") || changed.includes("Root"));
  const restart = running && (envEdited || changed.some((key) => key !== "Autostart"));

  const send = async () => {
    const body = { settings: Object.fromEntries(changed.map((key) => [key, linesOf(form[key])])), env: newEnv };
    if (node) {
      await post(`/boxes/${fullName(name, tenant)}`, body);
      return `Updated ${name}.${restart ? ` Restart ${name} to apply this change.` : ""}`;
    }
    await post("/boxes", { ...body, tenant, name, start });
    return `Added ${name}.${start ? " It is starting." : ""}`;
  };
  const field = ({ key, ...rest }) => (
    <Field key={key} {...rest} {...plain} value={form[key]} onChange={(e) => set(key, e.target.value)} />
  );
  const options = [...new Set([...networks, form.Network])].filter(Boolean);
  const complete = name && form.Network && (!node || changed.length > 0 || envEdited) && names.every(Boolean) && !twice;
  return (
    <Dialog {...dialog} send={send} title={node ? "Edit box" : "New box"} code={node ? `Box ${name}` : `Tenant ${tenant}`} disabled={!complete}>
      {node ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" hint="Lowercase letters, digits, and dashes." />}
      {options.length ? <Select label="Network" value={form.Network} onChange={(v) => set("Network", v)} options={options.map((n) => ({ value: n, label: n }))} />
        : <Notice tone="caution">This tenant has no networks yet. Create one with <code>cradle network new {fullName("dev", tenant)}</code>.</Notice>}
      {field({ key: "Image", label: "Image", hint: node ? "From a registry." : `From a registry. Default: ${graph.defaultImage}, unless a removed box with this name left its disk.` })}
      {BOX_FIELDS.map(field)}
      <fieldset>
        <legend className="cy-mark">Environment variables</legend>
        {env.map((v) => (
          <div key={v.id} className="variable">
            {v.kept ? <code>{v.name}</code> : <Field label="Variable" value={v.name} onChange={(e) => setVariable(v.id, { name: e.target.value })} {...plain} />}
            <SecretValue value={v.value} onChange={(value) => setVariable(v.id, { value })} instead="" hint={undefined} aria-label={`Value of ${v.name || "the new variable"}`} placeholder={v.kept ? "Unchanged" : undefined} />
            <Button size="xs" className="remove" aria-label={`Remove ${v.name || "the new variable"}`} onClick={() => setEnv((old) => old.filter((o) => o.id !== v.id))}>Remove</Button>
          </div>
        ))}
        {twice ? <p><code>{twice}</code> is there twice.</p> : null}
        <div className="actions"><Button size="s" onClick={() => setEnv((old) => [...old, { id: crypto.randomUUID(), name: "", value: "" }])}>Add variable</Button></div>
      </fieldset>
      <Checkbox label="Start with the host" checked={autostart} onChange={(on) => set("Autostart", on ? "yes" : "")} />
      {node ? null : <Checkbox label="Start now" checked={start} onChange={setStart} />}
      <details>
        <summary className="cy-mark">More settings</summary>
        <div className="form">
          {MORE_BOX_FIELDS.map(field)}
          <Select
            label="When the image changes" value={form.Root} onChange={(v) => set("Root", v)}
            options={[{ value: "", label: "As the image specifies" }, { value: "replace", label: "Replace the root disk" }, { value: "keep", label: "Keep the root disk" }]}
          />
        </div>
      </details>
      {replaces ? (
        <Notice tone="caution">If the root disk isn't from this image, the next start replaces it{form.Root ? "" : ", unless the image specifies to keep it"}. The box then loses all files outside its volumes.</Notice>
      ) : null}
      {restart ? <Notice tone="caution"><code>{name}</code> must restart to apply this change.</Notice> : null}
    </Dialog>
  );
}

function RemoveBox({ graph, node, remove, ...dialog }) {
  const [purge, setPurge] = useState(false);
  const stopped = !node.actions.includes("stop");
  const ports = graph.edges.some((e) => e.kind === "port" && e.to === node.id);
  const send = async () => {
    await post(`/boxes/${node.id.split(":")[1]}/remove`, { purge });
    return `Removed ${node.name}.${purge ? "" : " Its disks are kept."}`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove box" code={`Box ${node.name}`} button="Remove" danger disabled={!stopped}>
      {stopped ? (
        <>
          <p>This deletes the box's settings{ports ? " and stops serving its ports" : ""}.{purge ? "" : " Its disks, credentials and the grants for the whole box are kept, and a new box with this name gets them."}</p>
          <Checkbox label="Also destroy its disks, credentials and grants" checked={purge} onChange={setPurge} />
          {purge ? <Notice tone="alert">All files in the box are lost. This can't be undone.</Notice> : null}
        </>
      ) : <p>Stop this box first.</p>}
    </Dialog>
  );
}

// SecretDialog adds a secret, or replaces the value of secret.
function SecretDialog({ graph, secret, ...dialog }) {
  const [name, setName] = useState(secret ? ownName(secret.name) : "");
  const [value, setValue] = useState("");
  const services = secret?.services ?? [];
  const send = async () => {
    if (secret) await post(`/secrets/${secret.name}`, { value });
    else await post("/secrets", { tenant: graph.tenant, name, value });
    return `${secret ? "Replaced" : "Added"} secret ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title={secret ? "Replace secret" : "New secret"} code={secret ? `Secret ${name}` : `Tenant ${graph.tenant}`} disabled={!name || !value}>
      {secret ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" hint="Lowercase letters, digits, and dashes." />}
      <SecretValue value={value} onChange={setValue} data-autofocus={secret ? "" : undefined} />
      {services.length ? <p>This restarts <code>{services.map(ownName).join(", ")}</code>, if running.</p> : null}
    </Dialog>
  );
}

function RemoveSecret({ graph, secret, remove, ...dialog }) {
  const name = ownName(secret.name);
  const send = async () => {
    await post(`/secrets/${secret.name}/remove`);
    return `Removed secret ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove secret" code={`Secret ${name}`} button="Remove" danger>
      <p>Deletes this secret. No service uses it.</p>
    </Dialog>
  );
}

const ALL = "";

// canChange reports whether the credentials of a box can be changed.
const canChange = (box) => box.status !== "can't be used";

// CredentialDialog sets a credential of a box, or of all boxes of the tenant.
// box is a short name or ALL. If name and box are given, only the value is asked for.
function CredentialDialog({ graph, name: fixed, box: fixedBox, replace = false, gone, ...dialog }) {
  const boxes = graph.nodes.filter((n) => n.kind === "box" && n.settings && canChange(n)).map((n) => n.name);
  const known = [...new Set(graph.nodes.flatMap((n) => (n.credentials ?? []).map((slot) => slot.name)))];
  const [name, setName] = useState(fixed ?? "");
  const [box, setBox] = useState(fixedBox ?? ALL);
  const [value, setValue] = useState("");
  const send = async () => {
    // Keys in PEM format need the last line break, which is easily lost when copying.
    const text = value.includes("\n") && !value.endsWith("\n") ? `${value}\n` : value;
    await post("/credentials", { tenant: graph.tenant, box, name, value: text, replace });
    return `${replace ? "Replaced" : "Set"} credential ${name}.`;
  };
  return (
    <Dialog {...dialog} send={send} title={replace ? "Replace credential" : "New credential"} code={fixed ? `Credential ${name}` : `Tenant ${graph.tenant}`} disabled={!name || !value}>
      {fixed ? null : (
        <Field
          label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required"
          hint={known.length ? `The images of this tenant's boxes use ${known.join(", ")}.` : "The name in the image's label."}
        />
      )}
      {fixedBox === undefined ? (
        <Select label="For" value={box} onChange={setBox} options={[{ value: ALL, label: "All boxes" }, ...boxes.map((b) => ({ value: b, label: b, code: "box" }))]} />
      ) : <p>For {box === ALL ? "all boxes of this tenant" : <>box <code>{box}</code></>}.</p>}
      <Field label="Value" multiline rows={4} value={value} onChange={(e) => setValue(e.target.value)} {...plain} data-autofocus={fixed ? "" : undefined} hint="Can have several lines. Not shown again." />
      <p>{box === ALL ? "Boxes without their own get it if their image declares it. Running boxes get it right away." : "The box gets it if its image declares it, right away if it is running."}</p>
    </Dialog>
  );
}

function RemoveCredential({ graph, name, box, remove, ...dialog }) {
  const send = async () => {
    await post("/credentials/remove", { tenant: graph.tenant, box, name });
    return `Removed credential ${name}.`;
  };
  const fallback = box !== ALL && graph.credentials.some((c) => !c.box && c.name === name);
  return (
    <Dialog {...dialog} send={send} title="Remove credential" code={`Credential ${name}`} button="Remove" danger>
      <p>{box === ALL ? "Boxes without their own can no longer use it." : fallback ? <>Box <code>{box}</code> gets the one for all boxes instead.</> : <>Box <code>{box}</code> can no longer use it.</>}</p>
    </Dialog>
  );
}

const CredentialActions = ({ name, box }) => {
  const { open } = useContext(View);
  const label = `${name} ${box === ALL ? "for all boxes" : `for ${box}`}`;
  return (
    <div className="actions">
      <Button size="xs" aria-label={`Replace ${label}`} onClick={() => open(CredentialDialog, { name, box, replace: true })}>Replace</Button>
      <Button size="xs" className="remove" aria-label={`Remove ${label}`} onClick={() => open(RemoveCredential, { name, box, remove: true })}>Remove</Button>
    </div>
  );
};

// Slots lists the credentials that the image of a box declares.
function Slots({ node }) {
  const { graph, open } = useContext(View);
  if (!graph.credentials || !node.settings) return null;
  const from = { box: "Set for this box", tenant: "Set for all boxes" };
  return (
    <section>
      <h3 className="cy-mark">Credentials</h3>
      {node.credentials?.length ? (
        <Table
          label="Credentials" columns={[{ key: "name", label: "Name" }, { key: "actions", label: "Actions" }]}
          rows={node.credentials.map((slot) => ({
            name: <><code>{slot.name}</code><div>{from[slot.from] ?? "Not set"}</div>{slot.about ? <div className="words">{slot.about}</div> : null}</>,
            actions: !canChange(node) ? null : slot.from === "box" ? <CredentialActions name={slot.name} box={node.name} />
              : <Button size="xs" aria-label={`${slot.from ? "Override" : "Set"} ${slot.name} for ${node.name}`} onClick={() => open(CredentialDialog, { name: slot.name, box: node.name, gone: true })}>{slot.from ? "Override" : "Set"}</Button>,
          }))}
        />
      ) : <p>{node.credentials ? "The image of this box declares none." : "Unknown. The box shows which ones its image declares after its first start."}</p>}
    </section>
  );
}

function Credentials() {
  const { graph, search, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const boxes = graph.nodes.filter((n) => n.kind === "box" && n.settings);
  const rows = graph.credentials.map(({ name, box, modified }) => {
    const id = box && `box:${box}`;
    const users = boxes.filter((n) => (id ? n.id === id : true) && n.credentials?.some((slot) => slot.name === name && slot.from === (id ? "box" : "tenant")));
    return { name, id, box: box ? ownName(box) : ALL, modified, users, at: boxes.find((n) => n.id === id) };
  }).filter((c) => words.every((word) => [c.name, c.box || "all boxes", ...c.users.map((n) => n.name)].join(" ").toLowerCase().includes(word)));
  return (
    <section>
      <h2 className="cy-mark">Credentials of boxes</h2>
      <p>A box gets a credential as a file in <code>/run/cyac/credentials</code> if its image declares it. Values are never shown.</p>
      <div className="actions"><Button size="s" onClick={() => open(CredentialDialog, {})}>New credential</Button></div>
      {rows.length ? (
        <Table
          label="Credentials of boxes" columns={[{ key: "name", label: "Name", width: "30%", code: true }, { key: "box", label: "For" }, { key: "set", label: "Set" }, { key: "users", label: "Used by" }, { key: "actions", label: "Actions" }]}
          rows={rows.map((c) => ({
            name: c.name, set: new Date(c.modified).toLocaleString("en-GB"),
            box: !c.id ? "All boxes" : c.at ? <Link id={c.id}>{c.box}</Link> : `${c.box} (removed)`,
            users: c.users.length ? c.users.map((n) => <div key={n.id}><Link id={n.id}>{n.name}</Link></div>) : "nothing",
            actions: !c.id || c.at && canChange(c.at) ? <CredentialActions name={c.name} box={c.box} /> : null,
          }))}
        />
      ) : <p>{graph.credentials.length ? "Nothing matches." : "This tenant has no credentials yet."}</p>}
    </section>
  );
}

// SecretsView has the secrets of services and the credentials of boxes.
function SecretsView() {
  const { graph } = useContext(View);
  return <div className="list">{graph.secrets ? <Secrets /> : null}{graph.credentials ? <Credentials /> : null}</div>;
}

function Secrets() {
  const { graph, search, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const found = graph.secrets.filter((s) => words.every((word) => [s.name, ...(s.services ?? [])].join(" ").includes(word)));
  return (
    <section>
      <h2 className="cy-mark">Secrets of services</h2>
      <p>Secrets are available only to services. Values are never shown.</p>
      <div className="actions"><Button size="s" onClick={() => open(SecretDialog, {})}>New secret</Button></div>
      {found.length ? (
        <Table
          label="Secrets" columns={[{ key: "name", label: "Name", width: "30%", code: true }, { key: "set", label: "Set" }, { key: "services", label: "Used by" }, { key: "actions", label: "Actions" }]}
          rows={found.map((secret) => {
            const name = ownName(secret.name);
            return {
              name, set: new Date(secret.modified).toLocaleString("en-GB"),
              services: secret.services?.map((s) => <div key={s}><Link id={`service:${s}`}>{ownName(s)}</Link></div>) ?? "nothing",
              actions: (
                <div className="actions">
                  <Button size="xs" aria-label={`Replace ${name}`} onClick={() => open(SecretDialog, { secret })}>Replace</Button>
                  {secret.services ? null : <Button size="xs" className="remove" aria-label={`Remove ${name}`} onClick={() => open(RemoveSecret, { secret, remove: true })}>Remove</Button>}
                </div>
              ),
            };
          })}
        />
      ) : <p>{graph.secrets.length ? "Nothing matches." : "This tenant has no secrets yet."}</p>}
    </section>
  );
}

// Routes lists the exposed ports, and the routes of networks and services.
function Routes() {
  const { graph, search, name, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const rows = (kind) => graph.edges.filter((e) => e.kind === kind).flatMap((edge) => (edge.names ?? []).map((n) => ({ edge, n })))
    .filter(({ edge, n }) => {
      const text = [name(edge.from), name(edge.to), n.name, n.port, n.url, n.public && "public"].join(" ").toLowerCase();
      return words.every((word) => text.includes(word));
    });
  const ports = rows("port");
  const routes = rows("route");
  const none = (kind, text) => <p>{graph.edges.some((e) => e.kind === kind) ? "Nothing matches." : text}</p>;
  return (
    <div className="list">
      <section>
        <h2 className="cy-mark"><Icon name="external" /> Exposed ports</h2>
        {ports.length ? (
          <Table
            label="Exposed ports" columns={[{ key: "url", label: "URL", width: "45%" }, { key: "box", label: "Box" }, { key: "port", label: "Port" }, { key: "endpoint", label: "Endpoint" }]}
            rows={ports.map(({ edge, n }) => ({
              url: <>{n.url ? <code><a href={n.url} target="_blank" rel="noreferrer">{n.url}</a></code> : "not served"} {n.public ? <Badge tone="caution">Public</Badge> : null}{n.url ? null : <Problem texts={edge.problems?.filter((text) => text.startsWith(`Port ${n.name} `))} />}</>,
              box: <Link id={edge.to}>{name(edge.to)}</Link>, port: <code>{n.name} :{n.port}</code>, endpoint: <Link id={edge.from}>{name(edge.from)}</Link>,
            }))}
          />
        ) : none("port", "No box has an exposed port.")}
      </section>
      <section>
        <h2 className="cy-mark"><Icon name="layers" /> Routes</h2>
        <p><code>default</code> is for all traffic without a route of its own.</p>
        {routes.length ? (
          <Table
            label="Routes" columns={[{ key: "from", label: "From" }, { key: "name", label: "Name", width: "40%" }, { key: "to", label: "To service" }, { key: "actions", label: "Actions" }]}
            rows={routes.map(({ edge, n }) => ({
              from: <><Link id={edge.from}>{name(edge.from)}</Link> {edge.from.split(":")[0]}</>, name: <code>{n.name}</code>, to: <Link id={edge.to}>{name(edge.to)}</Link>,
              actions: <Button size="xs" className="remove" aria-label={`Remove ${n.name} from ${name(edge.from)}`} onClick={() => open(RouteDialog, { from: edge.from, remove: n.name })}>Remove</Button>,
            }))}
          />
        ) : none("route", "This tenant has no routes.")}
      </section>
    </div>
  );
}

const Problem = ({ texts }) => texts?.map((text) => (
  <span key={text} className="problem"><Badge tone="alert">Problem</Badge> <span className="words">{text}</span></span>
));

function List() {
  const { graph, found, name } = useContext(View);
  const leadsTo = (node) => graph.edges.filter((e) => e.from === node.id).map((edge) => (
    <div key={edge.to}>
      <Link id={edgeID(edge)}>{{ member: "in", missing: "no route to" }[edge.kind] ?? "to"} {name(edge.to)}</Link>
      {edge.names ? <> <code>{edge.names.map(portText).join(", ")}</code></> : null}
      <Problem texts={edge.problems} />
    </div>
  ));
  return (
    <div className="list">
      {KINDS.map(({ kind, title, icon }) => {
        const nodes = graph.nodes.filter((n) => n.kind === kind && found.has(n.id));
        return nodes.length === 0 ? null : (
          <section key={kind}>
            <h2 className="cy-mark"><Icon name={icon} /> {title}</h2>
            <Table
              label={title}
              columns={[{ key: "name", label: "Name", width: "20%" }, { key: "state", label: "State", width: "40%" }, { key: "to", label: "Leads to" }]}
              rows={nodes.map((node) => ({
                name: <Link id={node.id}>{node.name}</Link>,
                state: <>{describe(node)}<Problem texts={node.problems} /></>,
                to: leadsTo(node),
              }))}
            />
          </section>
        );
      })}
      {found.size === 0 ? <p>Nothing matches.</p> : null}
    </div>
  );
}

const Rows = ({ title, rows }) => (rows?.length ? (
  <section>
    <h3 className="cy-mark">{title}</h3>
    <Table
      label={title} columns={[{ key: "key", label: "Name", code: true }, { key: "value", label: "Value", code: true }]}
      rows={rows.map(({ key, value }) => ({ key, value }))}
    />
  </section>
) : null);

const Edges = ({ title, edges, end }) => {
  const { name } = useContext(View);
  return edges.length ? (
    <section>
      <h3 className="cy-mark">{title}</h3>
      {edges.map((edge) => (
        <div key={edgeID(edge)}><Link id={edgeID(edge)}>{name(edge[end])}</Link><Names edge={edge} /></div>
      ))}
    </section>
  ) : null;
};

// Details shows the selected node or edge.
function Details() {
  const { graph, selected, select, name } = useContext(View);
  const node = graph.nodes.find((n) => n.id === selected);
  const edge = graph.edges.find((e) => edgeID(e) === selected);
  const top = useRef(null);
  const opener = useRef(null); // element to restore focus to on close
  useEffect(() => {
    const at = document.activeElement;
    if (!top.current) {
      opener.current = null;
      return;
    }
    if (at !== document.body && !top.current.contains(at)) opener.current = at;
    top.current.focus();
  }, [selected]);
  const close = () => {
    opener.current?.focus();
    select(null);
  };
  if (!node && !edge) return null;
  const { problems } = node ?? edge;
  return (
    <aside className="details" aria-label="Details" ref={top} tabIndex={-1}>
      <Box
        bar tone={problems ? "alert" : "neutral"} status={problems ? "Problem" : node?.status ?? ""} code={node?.kind ?? edge.kind}
        title={node ? node.name : `${name(edge.from)} to ${name(edge.to)}`} onClose={close}
      >
        {node ? <p>{describe(node)}</p> : null}
        {problems?.map((text) => <p key={text} className="words">{text}</p>)}
        {node ? <Actions node={node} /> : null}
        {node ? (
          <>
            <Rows title="Units" rows={node.units} />
            <Edges title="Leads to" edges={graph.edges.filter((e) => e.from === node.id)} end="to" />
            {node.kind === "box" ? <Slots node={node} /> : null}
            {node.kind === "box" ? graph.edges.filter((e) => e.kind === "member" && e.from === node.id).map(({ to }) => (
              <Edges key={to} title={`Routes of network ${name(to)}`} edges={graph.edges.filter((e) => e.kind === "route" && e.from === to)} end="to" />
            )) : null}
            <Edges title="Reached from" edges={graph.edges.filter((e) => e.to === node.id)} end="from" />
            <Rows title="Settings" rows={node.settings} />
          </>
        ) : (
          <>
            <p><Link id={edge.from}>{name(edge.from)}</Link> {edge.kind === "member" ? "is in" : "to"} <Link id={edge.to}>{name(edge.to)}</Link></p>
            <Names edge={edge} />
          </>
        )}
      </Box>
    </aside>
  );
}

const Problems = ({ all }) => (all.length === 0 ? null : (
  <details className="problems" open>
    <summary className="cy-mark"><Icon name="alert" /> {count(all.length)} {all.length === 1 ? "problem" : "problems"}</summary>
    <Table
      label="Problems" columns={[{ key: "where", label: "Where", width: "25%" }, { key: "text", label: "Problem" }]}
      rows={all.map(({ id, label, text }) => ({ where: id ? <Link id={id}>{label}</Link> : "daemon", text: <span className="words">{text}</span> }))}
    />
  </details>
));

const count = (n) => String(n).padStart(2, "0");

const VIEWS = [{ value: "graph", label: "Graph" }, { value: "list", label: "List" }, { value: "routes", label: "Routes" }, { value: "secrets", label: "Secrets" }];

// Bar shows problem counts and running box/service totals.
function Bar({ graph, at, problems }) {
  const running = (kind) => {
    const all = graph.nodes.filter((n) => n.kind === kind && n.status);
    return `${count(all.filter((n) => n.status === "running").length)}/${count(all.length)}`;
  };
  return (
    <StatusBar
      label="Status"
      left={[
        <Metric label="Problems" value={count(problems)} tone={problems ? "alert" : undefined} />,
        <Metric label="Boxes running" value={running("box")} />,
        <Metric label="Services running" value={running("service")} />,
      ]}
      right={[<Metric label="Updated" value={at.toLocaleTimeString("en-GB")} />]}
    />
  );
}

function Panel() {
  const [tenant, setTenant] = useState(() => new URLSearchParams(location.search).get("tenant") ?? "");
  const [view, setView] = useState(() => (matchMedia("(max-width: 800px)").matches ? "list" : "graph"));
  const [search, setSearch] = useState("");
  const [selected, select] = useState(null);
  const { graph, at, error, reload } = useGraph(tenant);
  const [dialog, setDialog] = useState(null); // active dialog component (Is) and props
  const [note, setNote] = useState(null); // status banner for the last action
  const removed = useRef(false);
  const main = useRef(null);
  const finish = (failure, text) => {
    removed.current = !!(dialog?.remove || dialog?.gone);
    setDialog(null);
    setNote(failure ? { tone: "alert", label: { 409: "Not saved", 500: "Not applied" }[failure.code] ?? "Failed", text: failure.message } : text && { tone: "info", label: "Done", text });
    reload();
  };
  useEffect(() => {
    if (dialog || !removed.current) return;
    removed.current = false;
    (document.querySelector(".details") ?? main.current)?.focus(); // previous trigger button was removed
  }, [dialog]);
  const run = (path, text) => post(path).then(() => finish(null, text), finish);

  const shown = useMemo(() => {
    if (!graph) return null;
    const names = new Map(graph.nodes.map((n) => [n.id, n.name]));
    const found = matches(graph, search);
    const exists = names.has(selected) || graph.edges.some((e) => edgeID(e) === selected);
    // Without a selection, an edge is lit if both of its ends are.
    const lit = exists ? connected(graph, selected)
      : new Set([...found, ...graph.edges.filter((e) => found.has(e.from) && found.has(e.to)).map(edgeID)]);
    return { graph, search, found, lit, selected: exists ? selected : null, select, name: (id) => names.get(id), run, open: (Is, props) => setDialog({ Is, graph, ...props }) };
  }, [graph, search, selected]);

  useEffect(() => {
    if (!shown || !selected || shown.selected) return;
    select(null); // it no longer exists
    if (document.activeElement === document.body) main.current?.focus();
  }, [shown, selected]);

  const all = graph ? problems(graph) : [];
  const find = (text) => {
    select(null); // so that the graph shows what the search finds
    setSearch(text);
  };
  const show = (next) => {
    history.replaceState(null, "", `?${new URLSearchParams({ tenant: next })}`);
    select(null);
    setNote(null);
    setTenant(next);
  };
  return (
    <>
      <header className="cy-topbar bar">
        <h1><a className="cy-topbar__name" href={PATH} dangerouslySetInnerHTML={{ __html: brand }} /></h1>
        {graph?.tenants.length > 1 ? (
          <Select aria-label="Tenant" block={false} value={graph.tenant} onChange={show} options={graph.tenants.map((t) => ({ value: t, label: t }))} />
        ) : null}
        <Tabs label="View" indexed={false} value={view} onChange={setView} items={VIEWS.filter((v) => v.value !== "secrets" || graph?.secrets || graph?.credentials)} />
        {graph ? <Button size="s" onClick={() => shown.open(BoxDialog, {})}>New box</Button> : null}
        {graph?.types ? <Button size="s" onClick={() => shown.open(ServiceDialog, {})}>New service</Button> : null}
        <InputGroup>
          <Addon><Icon name="search" /></Addon>
          <Input type="search" aria-label="Search" placeholder="Search" value={search} onChange={(e) => find(e.target.value)} />
        </InputGroup>
      </header>
      {error ? <div className="failed" role="alert"><Notice tone="caution" label={graph ? "Out of date" : "Failed"}>{error}</Notice></div> : null}
      {note ? (
        <div className="failed" role="status">
          <Notice tone={note.tone} label={note.label}><p>{note.text}</p><Button size="xs" variant="ghost" onClick={() => setNote(null)}>Close</Button></Notice>
        </div>
      ) : null}
      {shown ? (
        <View.Provider value={shown}>
          <Problems all={all} />
          <div className="split">
            <main className={view === "graph" ? "graph" : undefined} ref={main} tabIndex={-1}>
              <div role="tabpanel" aria-label={VIEWS.find((v) => v.value === view).label}>
                {view === "secrets" ? <SecretsView />
                  : graph.nodes.length === 0 ? <p className="empty">This tenant has no networks, services or boxes yet.</p>
                  : view === "graph" ? <Flow key={graph.tenant} /> : view === "routes" ? <Routes /> : <List />}
              </div>
            </main>
            <Details />
          </div>
          <Bar graph={graph} at={at} problems={all.length} />
          {dialog ? <dialog.Is {...dialog} close={() => setDialog(null)} saved={finish} /> : null}
        </View.Provider>
      ) : error ? null : <div className="empty"><Loader label="Loading" /></div>}
    </>
  );
}

// Theme logo HTML injected by nix/pages.nix.
const brand = document.getElementById("brand")?.innerHTML ?? "cradle";

createRoot(document.getElementById("panel")).render(<Panel />);
