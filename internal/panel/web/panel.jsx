import "./globals.js";
import "cy";
import { createContext, useContext, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { Controls, Handle, MarkerType, Position, ReactFlow, useConnection } from "@xyflow/react";
import "@xyflow/react/dist/base.css";
import "./panel.css";
import { NODE, boxesBehind, connected, edgeID, effects, matches, namesIn, place, problems, routeOf } from "./graph.js";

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

// View has the graph, what is selected in it, what to show less of, and what
// starts an action.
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
  const { graph, selected, lit, select, editRoute } = useContext(View);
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
      onConnect={({ source, target }) => editRoute(source, { to: target })} isValidConnection={({ source, target }) => source !== target}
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
  const { editRoute } = useContext(View);
  return (
    <ul className="names">
      {(edge.names ?? []).map((n) => (
        <li key={n.name}>
          <code>{n.url ? <a href={n.url} target="_blank" rel="noreferrer">{n.url}</a> : nameText(n.name)}</code>
          {n.port ? ` ${n.name}, port ${n.port}` : null} {n.public ? <Badge tone="caution">Public</Badge> : null}
          {edge.kind === "route" ? <Button size="xs" variant="ghost" aria-label={`Remove ${n.name}`} onClick={() => editRoute(edge.from, { remove: n.name })}>Remove</Button> : null}
        </li>
      ))}
    </ul>
  );
};

// Actions are the buttons for what can be done to node.
function Actions({ node }) {
  const { run, editRoute } = useContext(View);
  const [kind, name] = node.id.split(":");
  const path = kind === "box" ? "boxes" : "services";
  return node.actions ? (
    <div className="actions">
      {node.actions.map((action) => (action === "route"
        ? <Button key={action} size="s" onClick={() => editRoute(node.id, {})}>Add route</Button>
        : <Button key={action} size="s" onClick={() => run(`/${path}/${name}/${action}`, `${node.name}: ${action} was requested.`)}>{action}</Button>))}
    </div>
  ) : null;
}

// RouteDialog adds routes from a network or service, or removes one. It keeps
// the graph that it was opened with, because the daemon checks what the visitor
// saw.
function RouteDialog({ graph, from, to: target, remove, close, saved }) {
  const services = graph.nodes.filter((n) => n.kind === "service" && n.route && n.id !== from);
  const [to, setTo] = useState(target ?? services[0]?.id);
  const [text, setText] = useState(null); // null: the service's own name
  const [sure, setSure] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState();
  const client = graph.nodes.find((n) => n.id === from);
  const service = services.find((n) => n.id === to);
  const typed = text ?? service?.route ?? "";
  const names = remove ? [remove] : service ? namesIn(typed) : [];
  const changes = names
    .map((name) => ({ name, was: routeOf(graph, from, name), to: remove ? "" : service?.name ?? "" }))
    .filter((c) => c.was !== c.to);
  const boxes = boxesBehind(graph, from);
  const { breaks, cut, restart } = effects(graph, from, changes);
  const risky = changes.some((c) => c.name === "default" && c.was);
  const save = async (event) => {
    event.preventDefault();
    setBusy(true);
    try {
      await post("/routes", { from, changes });
      saved(null, restart.length ? `The change is saved. Restart ${restart.join(", ")}, so that it applies there too.` : "");
    } catch (failure) {
      // The daemon refused it, or else it is saved, or the graph is an old one.
      if (failure.code !== 400) return saved(failure);
      setError(failure.message);
      setBusy(false);
    }
  };
  const effect = ({ name, was, to: next }) => {
    if (next) return was ? `moves from ${was} to ${next}` : `leads to ${next}`;
    if (name === "default") return "Everything without a route of its own can no longer be reached.";
    const fallback = name.endsWith(".cyac.internal") ? "" : routeOf(graph, from, "default"); // those need a route of their own
    return fallback ? `goes through ${fallback} instead, by the default route` : "can no longer be reached";
  };
  return (
    <Modal
      open onClose={close} size="m" tone={remove || risky ? "danger" : "default"} title={remove ? "Remove route" : "Add route"} code={`From ${client.kind} ${client.name}`}
      footer={(
        <>
          <Button onClick={close} data-autofocus={remove ? "" : undefined}>Cancel</Button>
          <Button type="submit" form="route" variant={remove || risky ? "danger" : "primary"} disabled={busy || changes.length === 0 || (risky && !sure)}>{remove ? "Remove" : "Save"}</Button>
        </>
      )}
    >
      <form id="route" className="form" onSubmit={save}>
        {remove ? null : (
          <>
            <Select label="To service" value={to} onChange={(id) => { setTo(id); setSure(false); }} options={services.map((n) => ({ value: n.id, label: n.name, code: n.detail }))} />
            <Field
              label="Names" value={typed} onChange={(e) => { setText(e.target.value); setSure(false); }} data-autofocus="" spellCheck={false} autoCapitalize="none"
              hint="DNS names with spaces between them, or default for everything without a route of its own."
            />
          </>
        )}
        {changes.length ? (
          <ul>{changes.map((c) => <li key={c.name}>{c.name === "default" && !c.to ? null : <><code>{nameText(c.name)}</code>{" "}</>}{effect(c)}</li>)}</ul>
        ) : <p>{names.length ? "These routes exist already." : "Enter a name."}</p>}
        <p>{boxes.length ? <>This applies to {boxes.length === 1 ? "box" : "boxes"} <code>{boxes.join(", ")}</code>.</> : "No box uses this yet."}{breaks || cut ? null : " Open connections stay open."}</p>
        {breaks ? <Notice tone="caution">This restarts the tenant's router. Open connections of all its boxes break.</Notice> : null}
        {cut && !breaks ? <Notice tone="caution">This was the last route of the network. Open connections of its boxes break.</Notice> : null}
        {restart.length ? <Notice tone="caution"><code>{restart.join(", ")}</code> {restart.length === 1 ? "follows" : "follow"} this only after a restart.</Notice> : null}
        {risky ? <Checkbox label="Change where all other traffic goes" checked={sure} onChange={setSure} /> : null}
        {error ? <Notice tone="alert" label="Refused">{error}</Notice> : null}
      </form>
    </Modal>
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
  const [route, setRoute] = useState(null); // what the RouteDialog is for
  const [note, setNote] = useState(null); // how the last action went
  const removed = useRef(false);
  const finish = (failure, text) => {
    removed.current = !!route?.remove;
    setRoute(null);
    setNote(failure ? { tone: "alert", label: { 409: "Not saved", 500: "Not applied" }[failure.code] ?? "Failed", text: failure.message } : text && { tone: "info", label: "Done", text });
    reload();
  };
  useEffect(() => {
    if (route || !removed.current) return;
    removed.current = false;
    document.querySelector(".details")?.focus(); // the button that had it is gone
  }, [route]);
  const run = (path, text) => post(path).then(() => finish(null, text), finish);

  const shown = useMemo(() => {
    if (!graph) return null;
    const names = new Map(graph.nodes.map((n) => [n.id, n.name]));
    const found = matches(graph, search);
    const exists = names.has(selected) || graph.edges.some((e) => edgeID(e) === selected);
    // Without a selection, an edge is lit if both of its ends are.
    const lit = exists ? connected(graph, selected)
      : new Set([...found, ...graph.edges.filter((e) => found.has(e.from) && found.has(e.to)).map(edgeID)]);
    return { graph, found, lit, selected: exists ? selected : null, select, name: (id) => names.get(id), run, editRoute: (from, rest) => setRoute({ graph, from, ...rest }) };
  }, [graph, search, selected]);

  const main = useRef(null);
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
        <Tabs label="View" indexed={false} value={view} onChange={setView} items={[{ value: "graph", label: "Graph" }, { value: "list", label: "List" }]} />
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
      {route ? <RouteDialog {...route} close={() => setRoute(null)} saved={finish} /> : null}
      {shown ? (
        <View.Provider value={shown}>
          <Problems all={all} />
          <div className="split">
            <main className={view === "graph" ? "graph" : undefined} ref={main} tabIndex={-1}>
              <div role="tabpanel" aria-label={view === "graph" ? "Graph" : "List"}>
                {graph.nodes.length === 0 ? <p className="empty">This tenant has no networks, services or boxes yet.</p>
                  : view === "graph" ? <Flow key={graph.tenant} /> : <List />}
              </div>
            </main>
            <Details />
          </div>
          <Bar graph={graph} at={at} problems={all.length} />
        </View.Provider>
      ) : error ? null : <div className="empty"><Loader label="Loading" /></div>}
    </>
  );
}

// The theme's mark and name, which nix/pages.nix puts into the page.
const brand = document.getElementById("brand")?.innerHTML ?? "cradle";

createRoot(document.getElementById("panel")).render(<Panel />);
