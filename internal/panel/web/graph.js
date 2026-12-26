// What the page works out from a graph of internal/panel/graph.go.
import { Graph, layout } from "@dagrejs/dagre";

export const NODE = { width: 220, height: 92 };

export const edgeID = (edge) => `${edge.from} > ${edge.to}`;

// place is the position of each node by its id. The same graph always gets the
// same one.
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

// connected has the ids of a node or edge, of all that it reaches, and of all
// that reaches it.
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

// boxesBehind has the names of the boxes that a route from id is for: those of a
// network, or of all networks that reach a service.
export function boxesBehind({ nodes, edges }, id) {
  const seen = new Set([id]);
  for (const at of seen) for (const edge of edges) if (edge.to === at) seen.add(edge.from);
  return nodes.filter((node) => node.kind === "box" && seen.has(node.id)).map((node) => node.name);
}

// routeOf is the name of the service that from leads to by name, or "".
export function routeOf({ nodes, edges }, from, name) {
  const edge = edges.find((e) => e.kind === "route" && e.from === from && e.names.some((n) => n.name === name));
  return edge ? nodes.find((node) => node.id === edge.to).name : "";
}

// effects are what changes of routes do besides that. Each is from the node with
// the id from:
//   breaks   the router restarts, because the first route to a way out through the
//            host was added, or the last one removed
//   cut      the networks that lose their last route, and their link with it
//   restart  the running boxes of networks with their first route: they get their
//            gateway and resolver when they start
export function effects({ nodes, edges }, changes) {
  const id = (name) => nodes.find((n) => n.kind === "service" && n.name === name)?.id;
  // count has the number of routes that match before and after changes.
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

// fullName is that of an object or secret of tenant, as conf.FullName makes it.
export const fullName = (name, tenant) => (tenant === "default" ? name : `${name}.${tenant}`);

// ownName is the name in the tenant.
export const ownName = (full) => full.split(".")[0];

// namesIn are the DNS names that someone typed, as a route has them.
export const namesIn = (text) => [...new Set(text.toLowerCase().split(/[\s,]+/).map((name) => name.replace(/\.$/, "")).filter(Boolean))];

// matches has the ids of the nodes that a search finds: by their own text, or by
// a name on one of their edges.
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
