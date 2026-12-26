import "./globals.js";
import "cy";
import { createContext, useContext, useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { Controls, Handle, MarkerType, Position, ReactFlow } from "@xyflow/react";
import "@xyflow/react/dist/base.css";
import "./panel.css";
import { NODE, connected, edgeID, matches, place, problems } from "./graph.js";

const { Badge, Button, Field, Loader, Notice, Select, Tabs } = window.Cy;

const PATH = "/__cradle/panel";
const POLL = 5000;
const KINDS = [
  ["endpoint", "Endpoints"], ["box", "Boxes"], ["network", "Networks"], ["service", "Services"], ["missing", "Hosts without a route"],
];

// useGraph asks for the graph of tenant while the page is visible. It keeps the
// last one if that fails, and the same object if nothing changed.
function useGraph(tenant) {
  const [state, setState] = useState({});
  useEffect(() => {
    const abort = new AbortController();
    let timer, last;
    const load = async () => {
      clearTimeout(timer);
      if (document.hidden) return;
      try {
        const answer = await fetch(`${PATH}/graph?${new URLSearchParams({ tenant })}`, { signal: abort.signal });
        if (answer.status === 401 || answer.status === 403) throw new Error("You aren't signed in for this panel any more. Reload the page to sign in.");
        const text = await answer.text();
        if (!answer.ok) throw new Error(answer.status === 404 ? "There is no such tenant, or you can't see it." : "The daemon didn't answer.");
        if (text !== last) setState({ graph: JSON.parse(text) });
        else setState((old) => (old.error ? { graph: old.graph } : old));
        last = text;
      } catch (error) {
        if (abort.signal.aborted) return;
        setState((old) => ({ ...old, error: error.message }));
      }
      clearTimeout(timer);
      timer = setTimeout(load, POLL);
    };
    setState({});
    load();
    document.addEventListener("visibilitychange", load);
    return () => {
      abort.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", load);
    };
  }, [tenant]);
  return state;
}

// View has the graph, what is selected in it, and what to show less of.
const View = createContext(null);

const nameText = (name) => (name === "default" ? "everything else" : name);

const portText = (n) => (n.port ? `${n.name} :${n.port}${n.public ? " public" : ""}` : n.name);

function edgeLabel(edge) {
  if (edge.kind === "missing") return "no route";
  const names = (edge.names ?? []).map(portText);
  if (names.length === 0) return undefined;
  const first = names[0].length > 24 ? `${names[0].slice(0, 23)}…` : names[0]; // it has to fit between two nodes
  return names.length > 1 ? `${first} +${names.length - 1}` : first;
}

function GraphNode({ data: node }) {
  const { selected, lit, select } = useContext(View);
  const state = [
    "node", `node--${node.kind}`, node.problems && "node--problem",
    selected === node.id && "node--selected", !lit.has(node.id) && "node--dim",
  ].filter(Boolean).join(" ");
  return (
    <>
      <Handle type="target" position={Position.Left} isConnectable={false} />
      <button type="button" className={state} aria-pressed={selected === node.id} onClick={() => select(node.id)}>
        <span className="node__kind">{node.kind}{node.problems && node.kind !== "missing" ? <b>problem</b> : null}</span>
        <span className="node__name">{node.name}</span>
        <span className="node__detail">{[node.status, node.detail].filter(Boolean).join(" · ")}</span>
      </button>
      <Handle type="source" position={Position.Right} isConnectable={false} />
    </>
  );
}
const nodeTypes = { cradle: GraphNode };

function Flow() {
  const { graph, selected, lit, select } = useContext(View);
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
      nodesConnectable={false} nodesFocusable={false} edgesFocusable={false} elementsSelectable={false} deleteKeyCode={null}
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

const Names = ({ edge }) => (
  <ul className="names">
    {(edge.names ?? []).map((n) => (
      <li key={n.name}>
        <code>{n.url ? <a href={n.url} target="_blank" rel="noreferrer">{n.url}</a> : nameText(n.name)}</code>
        {n.port ? ` ${n.name}, port ${n.port}` : null} {n.public ? <Badge tone="caution">Public</Badge> : null}
      </li>
    ))}
  </ul>
);

function List() {
  const { graph, found, name } = useContext(View);
  return (
    <div className="list">
      {KINDS.map(([kind, title]) => {
        const nodes = graph.nodes.filter((n) => n.kind === kind && found.has(n.id));
        return nodes.length === 0 ? null : (
          <section key={kind} aria-label={title}>
            <h2>{title}</h2>
            <ul className="cards">
              {nodes.map((node) => (
                <li key={node.id}>
                  <p className="cards__head">
                    <Link id={node.id}>{node.name}</Link>
                    {node.problems && kind !== "missing" ? <Badge tone="alert">Problem</Badge> : null}
                    <span>{[node.status, node.detail].filter(Boolean).join(" · ")}</span>
                  </p>
                  {node.problems?.map((text) => <p key={text} className="words">{text}</p>)}
                  {graph.edges.filter((e) => e.from === node.id).map((edge) => (
                    <p key={edge.to}>
                      <Link id={edgeID(edge)}>{{ member: "in", missing: "no route to" }[edge.kind] ?? "to"} {name(edge.to)}</Link>
                      {edge.names ? <> <code>{edge.names.map(portText).join(", ")}</code></> : null}
                      {edge.problems ? <> <Badge tone="alert">Problem</Badge> {edge.problems.join(" ")}</> : null}
                    </p>
                  ))}
                </li>
              ))}
            </ul>
          </section>
        );
      })}
      {found.size === 0 ? <p>Nothing matches.</p> : null}
    </div>
  );
}

const Rows = ({ title, rows }) => (rows?.length ? (
  <section>
    <h3>{title}</h3>
    <dl className="rows">{rows.map(({ key, value }, i) => <div key={i}><dt>{key}</dt><dd>{value}</dd></div>)}</dl>
  </section>
) : null);

const Edges = ({ title, edges, end }) => {
  const { name } = useContext(View);
  return edges.length ? (
    <section>
      <h3>{title}</h3>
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
  const head = useRef(null);
  useEffect(() => head.current?.focus(), [selected]);
  if (!node && !edge) return null;
  return (
    <aside className="details" aria-label="Details">
      <header>
        <h2 ref={head} tabIndex={-1}>{node ? node.name : `${name(edge.from)} to ${name(edge.to)}`}</h2>
        <Button size="s" onClick={() => select(null)}>Close</Button>
      </header>
      <p>{node ? [node.kind, node.status, node.detail].filter(Boolean).join(" · ") : null}</p>
      {(node ?? edge).problems?.map((text) => <Notice key={text} tone="alert" label="Problem"><span className="words">{text}</span></Notice>)}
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
    </aside>
  );
}

const Problems = ({ all }) => {
  const { select } = useContext(View);
  return all.length === 0 ? null : (
    <details className="problems" open>
      <summary>{all.length} {all.length === 1 ? "problem" : "problems"}</summary>
      <ul>
        {all.map(({ id, label, text }, i) => (
          <li key={i}>{id ? <button type="button" className="link" onClick={() => select(id)}>{label}</button> : null} <span className="words">{text}</span></li>
        ))}
      </ul>
    </details>
  );
};

function Panel() {
  const [tenant, setTenant] = useState(() => new URLSearchParams(location.search).get("tenant") ?? "");
  const [view, setView] = useState(() => (matchMedia("(max-width: 800px)").matches ? "list" : "graph"));
  const [search, setSearch] = useState("");
  const [selected, select] = useState(null);
  const { graph, error } = useGraph(tenant);

  const shown = useMemo(() => {
    if (!graph) return null;
    const names = new Map(graph.nodes.map((n) => [n.id, n.name]));
    const found = matches(graph, search);
    const exists = names.has(selected) || graph.edges.some((e) => edgeID(e) === selected);
    // Without a selection, an edge is lit if both of its ends are.
    const lit = exists ? connected(graph, selected)
      : new Set([...found, ...graph.edges.filter((e) => found.has(e.from) && found.has(e.to)).map(edgeID)]);
    return { graph, found, lit, selected: exists ? selected : null, select, name: (id) => names.get(id) };
  }, [graph, search, selected]);

  const show = (next) => {
    history.replaceState(null, "", `?${new URLSearchParams({ tenant: next })}`);
    select(null);
    setTenant(next);
  };
  return (
    <>
      <header className="cy-topbar bar">
        <h1>cradle</h1>
        {graph?.tenants.length > 1 ? (
          <Select aria-label="Tenant" block={false} value={graph.tenant} onChange={show} options={graph.tenants.map((t) => ({ value: t, label: t }))} />
        ) : <span className="cy-mark">{graph?.tenant}</span>}
        <Tabs label="View" indexed={false} value={view} onChange={setView} items={[{ value: "graph", label: "Graph" }, { value: "list", label: "List" }]} />
        <Field label="Search" type="search" value={search} onChange={(e) => setSearch(e.target.value)} />
      </header>
      {error ? <div className="failed" role="alert"><Notice tone="caution" label={graph ? "Out of date" : "Failed"}>{error}</Notice></div> : null}
      {shown ? (
        <View.Provider value={shown}>
          <Problems all={problems(graph)} />
          <div className="split">
            <main>
              {graph.nodes.length === 0 ? <p className="empty">This tenant has no networks, services or boxes yet.</p>
                : view === "graph" ? <Flow key={graph.tenant} /> : <List />}
            </main>
            <Details />
          </div>
        </View.Provider>
      ) : error ? null : <div className="empty"><Loader label="Loading" /></div>}
    </>
  );
}

createRoot(document.getElementById("panel")).render(<Panel />);
