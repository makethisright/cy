package panel

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// The actions of a Node.
const (
	actionRoute   = "route" // edit outbound routes
	actionStart   = "start"
	actionStop    = "stop"
	actionRestart = "restart"
	actionEdit    = "edit"
	actionRemove  = "remove"
)

var errNotFound = httpapi.Error{Code: http.StatusNotFound, Err: errors.New("no such tenant, or you can't change it")}

// Routes is the request body for changing outbound routes of a network or
// service.
type Routes struct {
	From    string        `json:"from"` // the ID of its Node
	Changes []RouteChange `json:"changes"`
}

// RouteChange moves the route for Name from service Was to service To. Both are
// names in the tenant. An empty Was adds the route, and an empty To removes it.
type RouteChange struct {
	Name string `json:"name"`
	Was  string `json:"was"` // what the visitor saw
	To   string `json:"to"`
}

// action wraps a POST handler with auth, body limit, and JSON error handling.
func (p *Plugin) action(fn func(r *http.Request, by map[string]string) error) http.HandlerFunc {
	return p.admin(func(w http.ResponseWriter, r *http.Request, by map[string]string) {
		r.Body = http.MaxBytesReader(w, r.Body, 512<<10) // a secret of 64 KiB can be more as JSON
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		httpapi.Reply(w, nil, fn(r, by))
	})
}

// setRoutes applies route changes atomically, failing with 409 if any route
// changed since the client loaded the graph.
func (p *Plugin) setRoutes(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[Routes](r.Body)
	if err != nil {
		return err
	}
	kind, name, _ := strings.Cut(req.From, ":")
	from := core.Ref{Kind: kind, Name: name}
	tenant := conf.TenantOf(name)
	switch {
	case by[tenant] == "":
		return errNotFound
	case kind != conf.KindNetwork && kind != conf.KindService:
		return errors.New("only a network or a service has routes")
	case len(req.Changes) == 0:
		return errors.New("enter a name")
	}
	seen := map[string]bool{}
	for i := range req.Changes {
		c := &req.Changes[i]
		if name, ok := conf.DNSName(c.Name); ok || name == conf.DefaultRoute {
			c.Name = name
		}
		if seen[c.Name] || c.Was == c.To {
			return fmt.Errorf("want one change for %s", c.Name)
		}
		seen[c.Name] = true
	}
	service := func(name string) core.Ref {
		return core.Ref{Kind: conf.KindService, Name: conf.FullName(name, tenant)}
	}
	err = core.UpdateRules(p.firewall, tenant, func(rules []core.Rule) (add, remove []core.Rule, err error) {
		for _, c := range req.Changes {
			rule := core.Rule{From: from, Name: c.Name}
			i := slices.IndexFunc(rules, rule.Replaces)
			if i < 0 && c.Was != "" || i >= 0 && (c.Was == "" || rules[i].To != service(c.Was)) {
				return nil, nil, httpapi.Error{Code: http.StatusConflict, Err: fmt.Errorf("route for %s changed; nothing was saved", c.Name)}
			}
			if i >= 0 {
				remove = append(remove, rules[i])
			}
			if c.To != "" {
				rule.To = service(c.To)
				add = append(add, rule)
			}
		}
		return add, remove, nil
	})
	done(err, "routes changed", "by", by[tenant], "from", from, "changes", req.Changes)
	return err
}

func (p *Plugin) runBox(r *http.Request, by map[string]string) error {
	box, action := r.PathValue("name"), r.PathValue("action")
	do := map[string]func(string, bool) error{actionStart: p.boxes.Start, actionStop: p.boxes.Stop, actionRestart: p.boxes.Restart}[action]
	who := by[conf.TenantOf(box)]
	if who == "" || do == nil {
		return errNotFound
	}
	err := do(box, false)
	done(err, "box "+action, "by", who, "box", box)
	return err
}

func (p *Plugin) restartService(r *http.Request, by map[string]string) error {
	service := r.PathValue("name")
	who := by[conf.TenantOf(service)]
	if who == "" {
		return errNotFound
	}
	err := p.services.RestartService(service, false, false)
	done(err, "service restart", "by", who, "service", service)
	return err
}

// done logs a completed or partially applied panel action.
func done(err error, what string, args ...any) {
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("admin panel: "+what, append(args, "error", err)...)
	}
}
