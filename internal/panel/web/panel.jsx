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

// The fonts have only ASCII, so what the page itself says does too.
const describe = (node) => [node.status, node.detail].filter(Boolean).join(" / ");

const ENDED = "You aren't signed in for this panel any more. Reload the page to sign in.";

// post does an action. An error that the panel's handler returned has the status
// as its code.
async function post(path, body) {
  const answer = await fetch(PATH + path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });
  if (answer.ok) return;
  if (answer.status === 401 || answer.status === 403) throw new Error(ENDED);
  const text = await answer.json().then((a) => a.error, () => null);
  throw text === null ? new Error("The daemon didn't answer.") : Object.assign(new Error(text), { code: answer.status });
}

// useGraph asks for the graph of tenant while the page is visible, and when
// reload is called. It keeps the last one if that fails, and the same object if
// nothing changed.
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
        if (!answer.ok) throw new Error(answer.status === 404 ? "There is no such tenant, or you can't see it." : "The daemon didn't answer.");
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

// View has the graph, what is searched for and selected in it, what to show less of,
// and what starts an action or opens a dialog.
const View = createContext(null);

const nameText = (name) => (name === "default" ? "everything else" : name);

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
          <code>{n.url ? <a href={n.url} target="_blank" rel="noreferrer">{n.url}</a> : nameText(n.name)}</code>
          {n.port ? ` ${n.name}, port ${n.port}` : null} {n.public ? <Badge tone="caution">Public</Badge> : null}
          {edge.kind === "route" ? <Button size="xs" variant="ghost" aria-label={`Remove ${n.name}`} onClick={() => open(RouteDialog, { from: edge.from, remove: n.name })}>Remove</Button> : null}
        </li>
      ))}
    </ul>
  );
};

// Actions are the buttons for what can be done to node.
function Actions({ node }) {
  const { run, open } = useContext(View);
  const [kind, name] = node.id.split(":");
  const path = kind === "box" ? "boxes" : "services";
  const dialogs = {
    route: () => open(RouteDialog, { from: node.id }),
    edit: () => open(ServiceDialog, { node }),
    remove: () => open(RemoveService, { node, remove: true }),
  };
  return node.actions ? (
    <div className="actions">
      {node.actions.map((action) => (
        <Button key={action} size="s" onClick={dialogs[action] ?? (() => run(`/${path}/${name}/${action}`, `${node.name}: ${action} was requested.`))}>
          {action === "route" ? "Add route" : action}
        </Button>
      ))}
    </div>
  ) : null;
}

// Dialog asks before something changes, and then calls send. If the daemon
// refuses it, the dialog stays open and says why. Otherwise saved gets the error,
// or the text that send returned.
function Dialog({ title, code, button = "Save", danger, disabled, send, close, saved, children }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState();
  const save = async (event) => {
    event.preventDefault();
    setBusy(true);
    try {
      saved(null, await send());
    } catch (failure) {
      if (failure.code !== 400) return saved(failure); // it may be saved, or the graph is an old one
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

// Effects says what changes of routes do to open connections and boxes.
const Effects = ({ of: { breaks, cut, restart } }) => (
  <>
    {breaks ? <Notice tone="caution">This restarts the tenant's router. Open connections of all its boxes break.</Notice> : null}
    {cut.length && !breaks ? <Notice tone="caution">This was the last route of network <code>{cut.join(", ")}</code>. Open connections of its boxes break.</Notice> : null}
    {restart.length ? <Notice tone="caution"><code>{restart.join(", ")}</code> {restart.length === 1 ? "follows" : "follow"} this only after a restart.</Notice> : null}
  </>
);
const restartText = ({ restart }) => (restart.length ? ` Restart ${restart.join(", ")}, so that it applies there too.` : "");

// RouteDialog adds routes from a network or service, or removes one. It keeps
// the graph that it was opened with, because the daemon checks what the visitor
// saw.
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
    return does.restart.length ? `The change is saved.${restartText(does)}` : "";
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
        <ul>{changes.map((c) => <li key={c.name}>{c.name === "default" && !c.to ? null : <><code>{nameText(c.name)}</code>{" "}</>}{effect(c)}</li>)}</ul>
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

// SecretValue is one line, because that is all that fits into such an input. It
// would drop the line breaks of a longer text without a word.
function SecretValue({ value, onChange, ...rest }) {
  const [lines, setLines] = useState(false);
  return (
    <Field
      label="Value" type="password" value={value} {...plain} {...rest} onChange={(e) => { setLines(false); onChange(e.target.value); }}
      onPaste={(e) => {
        const more = e.clipboardData.getData("text").trim().includes("\n");
        setLines(more);
        if (more) e.preventDefault();
      }}
      hint="One line. It isn't shown again." error={lines ? "This has more than one line. Use cradle secret set for it." : undefined}
    />
  );
}

const NEW = "new";
const sentence = (text) => text && `${text[0].toUpperCase()}${text.slice(1)}.`;

// ServiceDialog makes a service with Type=, or changes the settings of node. What
// it asks for comes from the type.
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
      return `${name} has the new settings.`;
    }
    await post("/services", { ...body, tenant, name, type: type.name, via: exit, networks: chosen.map((n) => n.name) });
    return `${name} is added.${chosen.length ? ` Boxes reach it at http://${host}.` : ""}${restartText(does)}`;
  };
  const complete = name && type.settings.every((s) => !s.required || valueOf(s)) && fresh.every((s) => s.name && s.value);
  return (
    <Dialog {...dialog} send={send} title={node ? "Edit service" : "New service"} code={node ? `Service ${name}` : `Tenant ${tenant}`} disabled={!complete}>
      {types.length > 1 && !node ? <Select label="Type" value={type.name} onChange={(t) => set("Type", t)} options={types.map((t) => ({ value: t.name, label: t.name }))} /> : null}
      <p><code>{type.name}</code> is {type.about}.</p>
      {node ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" hint="Lower-case letters, digits and dashes." />}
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
      {node ? <p>If the service runs, it restarts.</p> : (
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
    return `${node.name} is removed.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove service" code={`Service ${node.name}`} button="Remove" danger disabled={clients.length > 0}>
      {clients.length ? <p>Remove the routes to it first, from <code>{clients.map((e) => name(e.from)).join(", ")}</code>.</p> : <p>It stops, and its settings are deleted. Its secrets stay.</p>}
      {clients.length ? null : <Effects of={effects(graph, own.flatMap((e) => e.names.map(() => ({ from: e.from, was: name(e.to), to: "" }))))} />}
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
    return `Secret ${name} is ${secret ? "replaced" : "added"}.`;
  };
  return (
    <Dialog {...dialog} send={send} title={secret ? "Replace secret" : "New secret"} code={secret ? `Secret ${name}` : `Tenant ${graph.tenant}`} disabled={!name || !value}>
      {secret ? null : <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} data-autofocus="" {...plain} code="Required" hint="Lower-case letters, digits and dashes." />}
      <SecretValue value={value} onChange={setValue} data-autofocus={secret ? "" : undefined} />
      {services.length ? <p>This restarts <code>{services.map(ownName).join(", ")}</code>, if running.</p> : null}
    </Dialog>
  );
}

function RemoveSecret({ graph, secret, remove, ...dialog }) {
  const name = ownName(secret.name);
  const send = async () => {
    await post(`/secrets/${secret.name}/remove`);
    return `Secret ${name} is removed.`;
  };
  return (
    <Dialog {...dialog} send={send} title="Remove secret" code={`Secret ${name}`} button="Remove" danger>
      <p>The daemon deletes its value. No service uses it.</p>
    </Dialog>
  );
}

function Secrets() {
  const { graph, search, open } = useContext(View);
  const words = search.toLowerCase().split(/\s+/);
  const found = graph.secrets.filter((s) => words.every((word) => [s.name, ...(s.services ?? [])].join(" ").includes(word)));
  return (
    <div className="list">
      <section>
        <h2 className="cy-mark">Secrets</h2>
        <p>Only services use these, and their values are never shown.</p>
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
                    {secret.services ? null : <Button size="xs" variant="ghost" aria-label={`Remove ${name}`} onClick={() => open(RemoveSecret, { secret, remove: true })}>Remove</Button>}
                  </div>
                ),
              };
            })}
          />
        ) : <p>{graph.secrets.length ? "Nothing matches." : "This tenant has no secrets yet."}</p>}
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

// Details is about the selected node or edge.
function Details() {
  const { graph, selected, select, name } = useContext(View);
  const node = graph.nodes.find((n) => n.id === selected);
  const edge = graph.edges.find((e) => edgeID(e) === selected);
  const top = useRef(null);
  const opener = useRef(null); // gets the focus back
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

const VIEWS = [{ value: "graph", label: "Graph" }, { value: "list", label: "List" }, { value: "secrets", label: "Secrets" }];

// Bar counts what runs.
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
  const [dialog, setDialog] = useState(null); // its component as Is, and its props
  const [note, setNote] = useState(null); // how the last action went
  const removed = useRef(false);
  const main = useRef(null);
  const finish = (failure, text) => {
    removed.current = !!dialog?.remove;
    setDialog(null);
    setNote(failure ? { tone: "alert", label: { 409: "Not saved", 500: "Not applied" }[failure.code] ?? "Failed", text: failure.message } : text && { tone: "info", label: "Done", text });
    reload();
  };
  useEffect(() => {
    if (dialog || !removed.current) return;
    removed.current = false;
    (document.querySelector(".details") ?? main.current)?.focus(); // the button that had it is gone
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
        <Tabs label="View" indexed={false} value={view} onChange={setView} items={VIEWS.filter((v) => v.value !== "secrets" || graph?.secrets)} />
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
                {view === "secrets" ? graph.secrets && <Secrets />
                  : graph.nodes.length === 0 ? <p className="empty">This tenant has no networks, services or boxes yet.</p>
                  : view === "graph" ? <Flow key={graph.tenant} /> : <List />}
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

// The theme's mark and name, which nix/pages.nix puts into the page.
const brand = document.getElementById("brand")?.innerHTML ?? "cradle";

createRoot(document.getElementById("panel")).render(<Panel />);
