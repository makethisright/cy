package panel

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

// Graph is the tenant view sent to the panel. Output is deterministic for the
// same objects and rules.
type Graph struct {
	Tenants  []string `json:"tenants"` // tenants the caller may view
	Tenant   string   `json:"tenant"`
	Nodes    []*Node  `json:"nodes"`
	Edges    []*Edge  `json:"edges"`
	Problems []string `json:"problems,omitempty"` // graph-wide errors
	// DefaultImage is the Image= of a new box without one.
	DefaultImage string `json:"defaultImage"`
	// Types and Secrets populate service creation forms. Secrets is nil when
	// secret management is unavailable.
	Types   []conf.ServiceType `json:"types,omitempty"`
	Secrets []api.Secret       `json:"secrets"`
	// Credentials are those of the tenant and its boxes, or nil if unavailable.
	Credentials []api.Credential `json:"credentials"`
	// Endpoints are the proxy endpoint names available for exposing ports.
	Endpoints []string `json:"endpoints,omitempty"`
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
	Route    string        `json:"route,omitempty"`    // for a service: the name of a route to it, unless another is given
	Direct   bool          `json:"direct,omitempty"`   // true for direct host-egress services
	Actions  []string      `json:"actions,omitempty"`  // actions available to the caller
	Problems []string      `json:"problems,omitempty"`
	// Credentials are those that a box's image declares. They are left out if the
	// box has no disk yet.
	Credentials []api.CredentialSlot `json:"credentials,omitzero"`
	// Metrics is the latest sample from a running box's guest agent.
	Metrics *api.Metrics `json:"metrics,omitempty"`
	// ImagePorts are ports declared by the box's image (latent until exposed).
	ImagePorts map[string]int `json:"imagePorts,omitempty"`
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

// Name is a route's DNS name or conf.DefaultRoute, or an exposed port's name.
type Name struct {
	Name   string `json:"name"`
	Port   int    `json:"port,omitempty"` // Port, URL, and Public apply only to exposed ports
	URL    string `json:"url,omitempty"`
	Public bool   `json:"public,omitempty"`
}

// graph builds the Graph for tenant (excluding Tenants). Runtime query failures
// are recorded in Problems.
func (p *Plugin) graph(tenant string) (*Graph, error) {
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	g := &Graph{Tenant: tenant, DefaultImage: conf.DefaultImage, Nodes: []*Node{}, Edges: []*Edge{}, Endpoints: p.endpoints()}
	boxes, err := p.boxes.List(tenant)
	if err != nil {
		slog.Error("the admin panel: listing the boxes", "error", err)
		g.Problems = append(g.Problems, "The daemon couldn't read box states.")
	}
	units, err := p.services.ServiceUnits(tenant)
	if err != nil {
		slog.Error("the admin panel: asking systemd", "error", err)
		g.Problems = append(g.Problems, "The daemon couldn't read service unit states.")
	}
	if p.secrets != nil {
		if g.Secrets, err = p.secrets.List(tenant); err != nil {
			slog.Error("the admin panel: listing the secrets", "error", err)
			g.Problems = append(g.Problems, "The daemon couldn't list secrets.")
		} else {
			g.Types = p.types
		}
	}
	if p.creds != nil {
		if g.Credentials, err = p.creds.List(tenant); err != nil {
			slog.Error("the admin panel: listing the credentials", "error", err)
			g.Problems = append(g.Problems, "The daemon couldn't list credentials.")
		}
	}
	urls := map[core.Rule]string{} // without To and Public
	for _, b := range boxes {
		var rt api.Route
		if ok, err := b.Extension("route", &rt); err == nil && ok {
			for host, name := range rt.PortNames {
				urls[portOf(rt.Endpoints[host], b.Name, name)] = rt.URLs[host]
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
			if img := p.boxes.Image(o.Name); img != nil {
				for k, v := range img.LabelGroup("expose") {
					if port, err := strconv.Atoi(v); err == nil && port >= 1 && port <= 65535 {
						if n.ImagePorts == nil {
							n.ImagePorts = map[string]int{}
						}
						n.ImagePorts[k] = port
					}
				}
			}
			n.Actions = append(n.Actions, actionEdit, actionRemove)
			if p.creds != nil {
				if n.Credentials, err = p.creds.Slots(o.Name); err != nil {
					slog.Error("the admin panel: the credentials of a box", "box", o.Name, "error", err)
					n.Problems = append(n.Problems, "The daemon couldn't read which credentials it gets.")
				}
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
	// Nodes referenced only by edges don't have a backing object.
	for _, n := range g.Nodes {
		switch {
		case n.Settings != nil || !conf.ValidKind(n.Kind):
		case n.Kind == conf.KindService && n.Name == conf.DirectService:
			n.Detail, n.Direct = "internet", true
		default:
			n.Problems = append(n.Problems, "Object does not exist.")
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
	var bm api.BoxMetrics
	hasMetrics, _ := b.Extension("metrics", &bm)
	if hasMetrics {
		n.Metrics = bm.Metrics
	}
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
	if hasMetrics && bm.Unresponsive {
		n.Problems = append(n.Problems, "Box doesn't respond.")
	}
}

// describeService populates service details, unit states, and missing-route
// nodes. units is nil if systemd couldn't be queried.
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
			n.Problems = append(n.Problems, fmt.Sprintf("%s is not running (%s).", u.Name, u.State))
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
		n.Problems = append(n.Problems, "No route to "+host+".")
		missing := &Node{ID: kindMissing + ":" + s.Name + ":" + host, Kind: kindMissing, Name: host, Status: "no route"}
		g.Nodes = append(g.Nodes, missing)
		g.edge(edgeMissing, n, missing)
	}
}

// settings returns o's settings with secret values redacted.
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
