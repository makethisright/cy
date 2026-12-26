package panel

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

// Graph is a tenant as the page shows it. The same objects and rules always make
// the same one.
type Graph struct {
	Tenants  []string `json:"tenants"` // that the visitor may see
	Tenant   string   `json:"tenant"`
	Nodes    []*Node  `json:"nodes"`
	Edges    []*Edge  `json:"edges"`
	Problems []string `json:"problems,omitempty"` // why the graph lacks something
	// Types and Secrets are what a new service can have. Secrets is nil if the
	// visitor can't make one.
	Types   []conf.ServiceType `json:"types,omitempty"`
	Secrets []api.Secret       `json:"secrets"`
}

// The kinds of a Node are those of a core.Ref, and:
const kindMissing = "missing" // a host that a service has no route to

// Node is an object, an endpoint, or a missing host.
type Node struct {
	ID       string        `json:"id"`
	Kind     string        `json:"kind"`
	Name     string        `json:"name"`             // within the tenant
	Detail   string        `json:"detail,omitempty"` // what it is, such as inject for a service
	Status   string        `json:"status,omitempty"`
	Settings []api.Setting `json:"settings,omitempty"` // for Env only the variables' names
	Units    []api.Setting `json:"units,omitempty"`    // of a service: each unit's name and state
	Route    string        `json:"route,omitempty"`    // of a service: the name that a route to it has unless it says
	Direct   bool          `json:"direct,omitempty"`   // a service that is the host's own way out
	Actions  []string      `json:"actions,omitempty"`  // that the visitor can take
	Problems []string      `json:"problems,omitempty"`
}

// The kinds of an Edge.
const (
	edgePort    = "port"    // from an endpoint to a box
	edgeMember  = "member"  // from a box to its network
	edgeRoute   = "route"   // from a network or service to a service
	edgeMissing = "missing" // from a service to a missing host
)

// Edge has all that leads from one node to another.
type Edge struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	Kind     string   `json:"kind"`
	Names    []Name   `json:"names,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// Name is that of a core.Rule: a DNS name or conf.DefaultRoute, or a port's.
type Name struct {
	Name   string `json:"name"`
	Port   int    `json:"port,omitempty"` // the rest is for a port
	URL    string `json:"url,omitempty"`
	Public bool   `json:"public,omitempty"`
}

// graph is that of tenant, without Tenants. If it can't learn what runs, it says
// so in Problems.
func (p *Plugin) graph(tenant string) (*Graph, error) {
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	g := &Graph{Tenant: tenant, Nodes: []*Node{}, Edges: []*Edge{}}
	boxes, err := p.boxes.List(tenant)
	if err != nil {
		slog.Error("the admin panel: listing the boxes", "error", err)
		g.Problems = append(g.Problems, "The daemon can't tell the state of the boxes.")
	}
	units, err := p.services.ServiceUnits(tenant)
	if err != nil {
		slog.Error("the admin panel: asking systemd", "error", err)
		g.Problems = append(g.Problems, "The daemon can't tell whether the services run.")
	}
	if p.secrets != nil {
		if g.Secrets, err = p.secrets.List(tenant); err != nil {
			slog.Error("the admin panel: listing the secrets", "error", err)
			g.Problems = append(g.Problems, "The daemon can't list the secrets.")
		} else {
			g.Types = p.types
		}
	}
	urls := map[core.Rule]string{} // without To and Public
	for _, b := range boxes {
		if b.Route != nil {
			for host, name := range b.Route.PortNames {
				urls[portOf(b.Route.Endpoints[host], b.Name, name)] = b.Route.URLs[host]
			}
		}
	}

	for _, o := range st.Objects {
		if conf.TenantOf(o.Name) != tenant {
			continue
		}
		n := g.node(core.Ref{Kind: o.Kind, Name: o.Name})
		n.Settings = settings(o)
		if err := st.Problem(o.Kind, o.Name); err != nil {
			if p, ok := errors.AsType[conf.Problem](err); ok {
				err = p.Err // without the object
			}
			n.Problems = append(n.Problems, err.Error())
			n.Status = "can't be used"
		}
		switch o.Kind {
		case conf.KindNetwork:
			n.Actions = []string{actionRoute}
			describeNetwork(n, st.Config.Networks[o.Name])
		case conf.KindService:
			n.Route, n.Direct = o.RouteName(), o.IsDirect()
			if !n.Direct {
				n.Actions = []string{actionRoute}
			}
		case conf.KindBox:
			if i := slices.IndexFunc(boxes, func(b api.Box) bool { return b.Name == o.Name }); i >= 0 {
				describeBox(n, boxes[i])
			}
			for _, network := range o.Get("Network") {
				g.edge(edgeMember, n, g.node(core.Ref{Kind: conf.KindNetwork, Name: conf.FullName(network, tenant)}))
			}
		}
	}
	if len(g.Nodes) > 0 { // every tenant has it, and a route can lead there
		direct := conf.Object{Kind: conf.KindService, Name: conf.FullName(conf.DirectService, tenant)}
		g.node(core.Ref{Kind: direct.Kind, Name: direct.Name}).Route = direct.RouteName()
	}
	attached := map[string]bool{} // the services that something leads to
	for _, r := range st.Rules {
		if r.Tenant() != tenant {
			continue
		}
		to := r.To
		to.Port = 0
		if r.From.Kind != core.KindEndpoint {
			attached[to.Name] = true
			e := g.edge(edgeRoute, g.node(r.From), g.node(to))
			e.Names = append(e.Names, Name{Name: r.Name})
			continue
		}
		e := g.edge(edgePort, g.node(r.From), g.node(to))
		url := urls[portOf(r.From.Name, r.To.Name, r.Name)]
		e.Names = append(e.Names, Name{Name: r.Name, Port: r.To.Port, URL: url, Public: r.Public})
		if url == "" && st.Config.Boxes[to.Name] != nil && boxes != nil {
			e.Problems = append(e.Problems, fmt.Sprintf("Port %s isn't served, because the daemon has no endpoint %s.", r.Name, r.From.Name))
		}
	}
	for _, n := range slices.Clone(g.Nodes) {
		if n.Kind != conf.KindService {
			continue
		}
		name := conf.FullName(n.Name, tenant)
		if s := st.Config.Services[name]; s != nil {
			g.describeService(n, s, units[name], attached[name])
		}
		if o, err := st.Object(n.Kind, name); err == nil && g.Secrets != nil && p.isPrefab(o) {
			n.Actions = append(n.Actions, actionEdit, actionRemove)
		}
	}
	// What only an edge leads to has no object.
	for _, n := range g.Nodes {
		switch {
		case n.Settings != nil || !conf.ValidKind(n.Kind):
		case n.Kind == conf.KindService && n.Name == conf.DirectService:
			n.Detail, n.Direct = "internet", true
		default:
			n.Problems = append(n.Problems, "It doesn't exist.")
		}
	}
	return g, nil
}

// node returns the node of ref, and adds it if there is none.
func (g *Graph) node(ref core.Ref) *Node {
	id := ref.String()
	if i := slices.IndexFunc(g.Nodes, func(n *Node) bool { return n.ID == id }); i >= 0 {
		return g.Nodes[i]
	}
	n := &Node{ID: id, Kind: ref.Kind, Name: ref.Name}
	if conf.ValidKind(ref.Kind) {
		n.Name = conf.NameOf(ref.Name)
	}
	g.Nodes = append(g.Nodes, n)
	return n
}

// edge returns the edge between two nodes, and adds it if there is none.
func (g *Graph) edge(kind string, from, to *Node) *Edge {
	if i := slices.IndexFunc(g.Edges, func(e *Edge) bool { return e.From == from.ID && e.To == to.ID }); i >= 0 {
		return g.Edges[i]
	}
	e := &Edge{From: from.ID, To: to.ID, Kind: kind}
	g.Edges = append(g.Edges, e)
	return e
}

func describeNetwork(n *Node, c *conf.Network) {
	switch {
	case c == nil:
	case c.Sealed():
		n.Detail = "sealed"
	default:
		n.Detail = "egress " + c.Egress
	}
}

func describeBox(n *Node, b api.Box) {
	n.Detail = b.IP
	n.Status = b.State.Phase
	if b.State.Op != "" {
		n.Status += ": " + b.State.Op
	}
	n.Actions = []string{actionRestart, actionStop}
	if b.State.Phase == api.Stopped {
		n.Actions = []string{actionStart}
	}
	if b.State.Error != "" {
		n.Problems = append(n.Problems, b.State.Error)
	}
	if b.Unresponsive {
		n.Problems = append(n.Problems, "It doesn't respond.")
	}
}

// describeService also adds the hosts that s has no route to. units are nil if
// their state isn't known.
func (g *Graph) describeService(n *Node, s *conf.Service, units []core.Unit, attached bool) {
	switch {
	case s.Direct:
		n.Detail = "internet"
	case s.Exit != "":
		n.Detail = "exit " + s.Exit
	case s.Type != "":
		n.Detail = s.Type
	default:
		n.Detail = strings.Join(s.Units, " ")
	}
	if len(s.Units) > 0 || s.Type != "" {
		n.Actions = append(n.Actions, actionRestart)
	}
	down := 0
	for _, u := range units {
		n.Units = append(n.Units, api.Setting{Key: u.Name, Value: u.State})
		if u.State == "active" || u.State == "reloading" {
			continue
		}
		down++
		if attached {
			n.Problems = append(n.Problems, fmt.Sprintf("%s doesn't run: it is %s.", u.Name, u.State))
		}
	}
	switch {
	case len(units) == 0:
	case down == 0:
		n.Status = "running"
	case down < len(units):
		n.Status = "partly running"
	default:
		n.Status = "not running"
	}
	for _, host := range s.Unreachable() {
		n.Problems = append(n.Problems, "It has no route to "+host+".")
		missing := &Node{ID: kindMissing + ":" + s.Name + ":" + host, Kind: kindMissing, Name: host, Status: "no route"}
		g.Nodes = append(g.Nodes, missing)
		g.edge(edgeMissing, n, missing)
	}
}

// settings are o's as the page shows them.
func settings(o conf.Object) []api.Setting {
	out := []api.Setting{}
	for _, s := range o.Settings {
		out = append(out, api.Setting(s.WithoutSecret()))
	}
	return out
}

// portOf identifies an exposed port by its endpoint, box and name.
func portOf(endpoint, box, name string) core.Rule {
	return core.Expose(endpoint, box, name, 0, false)
}
