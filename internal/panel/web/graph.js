// Graph layout, filtering, and route-impact helpers for internal/panel/graph.go data.
import { Graph, layout } from "@dagrejs/dagre";

export const NODE = { width: 220, height: 108 };

export const edgeID = (edge) => `${edge.from} > ${edge.to}`;

// place returns deterministic node positions keyed by node id.
export function place({ nodes, edges }) {
  const g = new Graph();
  g.setGraph({ rankdir: "LR", nodesep: 28, ranksep: 150 });
  g.setDefaultEdgeLabel(() => ({}));
  for (const node of nodes) g.setNode(node.id, { ...NODE });
  for (const edge of edges) g.setEdge(edge.from, edge.to);
  layout(g);
  return new Map(nodes.map(({ id }) => {
    const { x, y } = g.node(id);
    return [id, { x: x - NODE.width / 2, y: y - NODE.height / 2 }];
  }));
}

// connected returns the ids of a node or edge and all upstream and downstream
// nodes and edges.
export function connected({ edges }, id) {
  const found = new Set([id]);
  const follow = (start, near, far) => {
    const seen = new Set([start]);
    for (const at of seen) {
      found.add(at);
      for (const edge of edges) {
        if (edge[near] !== at) continue;
        found.add(edgeID(edge));
        seen.add(edge[far]);
      }
    }
  };
  const edge = edges.find((e) => edgeID(e) === id);
  follow(edge ? edge.to : id, "from", "to");
  follow(edge ? edge.from : id, "to", "from");
  return found;
}

// boxesBehind returns box names affected by a route from id (boxes in the
// network, or in all networks reaching the service).
export function boxesBehind({ nodes, edges }, id) {
  const seen = new Set([id]);
  for (const at of seen) for (const edge of edges) if (edge.to === at) seen.add(edge.from);
  return nodes.filter((node) => node.kind === "box" && seen.has(node.id)).map((node) => node.name);
}

// routeOf returns the service that the route with that name leads to, or "".
// from is the id of the network or service that has the route.
export function routeOf({ nodes, edges }, from, name) {
  const edge = edges.find((e) => e.kind === "route" && e.from === from && e.names.some((n) => n.name === name));
  return edge ? nodes.find((node) => node.id === edge.to).name : "";
}

// effects computes side effects of route changes. from in each change is the id of
// the network or service that has the route.
//   breaks   router restarts because the first route to a direct exit was added
//            or the last one was removed
//   cut      networks losing their last route (and their router link)
//   restart  running boxes on networks gaining their first route, which need a
//            restart to pick up their gateway and resolver
export function effects({ nodes, edges }, changes) {
  const id = (name) => nodes.find((n) => n.kind === "service" && n.name === name)?.id;
  // count returns the number of matching routes before and after changes.
  const count = (match) => {
    const before = edges.filter((e) => e.kind === "route" && match(e.from, e.to)).reduce((n, e) => n + e.names.length, 0);
    return [before, changes.reduce((n, c) => n + (c.to && match(c.from, id(c.to)) ? 1 : 0) - (c.was && match(c.from, id(c.was)) ? 1 : 0), before)];
  };
  const networks = nodes.filter((n) => n.kind === "network").map(({ id, name }) => {
    const [before, after] = count((from) => from === id);
    const boxes = edges.filter((e) => e.kind === "member" && e.to === id).map((e) => nodes.find((n) => n.id === e.from));
    return { name, boxes, first: !before && after, last: before && !after };
  });
  return {
    breaks: nodes.some((n) => {
      const [before, after] = count((_, to) => to === n.id);
      return n.direct && !before !== !after;
    }),
    cut: networks.filter((n) => n.last && n.boxes.length > 0).map((n) => n.name),
    restart: networks.filter((n) => n.first).flatMap((n) => n.boxes).filter((n) => n.actions?.includes("restart")).map((n) => n.name),
  };
}

// fullName formats an object or secret name for tenant, matching conf.FullName.
export const fullName = (name, tenant) => (tenant === "default" ? name : `${name}.${tenant}`);

// ownName strips the tenant suffix.
export const ownName = (full) => full.split(".")[0];

// namesIn parses user-entered DNS names into normalized route names.
export const namesIn = (text) => [...new Set(text.toLowerCase().split(/[\s,]+/).map((name) => name.replace(/\.$/, "")).filter(Boolean))];

// matches returns ids of nodes matching all search terms in their fields or
// edge names.
export function matches({ nodes, edges }, search) {
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  const text = (node) => [
    node.kind, node.name, node.detail, node.status, ...(node.problems ?? []),
    ...(node.settings ?? []).map((s) => `${s.key}=${s.value}`),
    ...edges.filter((e) => e.from === node.id || e.to === node.id).flatMap((e) => (e.names ?? []).map((n) => n.name)),
  ].join(" ").toLowerCase();
  return new Set(nodes.filter((node) => words.every((word) => text(node).includes(word))).map((node) => node.id));
}

// problems lists every problem with the id of the node or edge that has it.
export const problems = ({ nodes, edges, problems: general = [] }) => [
  ...general.map((text) => ({ text })),
  ...nodes.flatMap((node) => (node.problems ?? []).map((text) => ({ id: node.id, label: `${node.kind} ${node.name}`, text }))),
  ...edges.flatMap((edge) => (edge.problems ?? []).map((text) => ({ id: edgeID(edge), label: `port of ${nodes.find((n) => n.id === edge.to).name}`, text }))),
];
