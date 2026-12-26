// Package panel is the plugin for the admin panel: a page that shows a tenant's
// objects and rules as a graph, with what is wrong with them. See
// docs/specs/admin-panel.md.
package panel

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Path is where the page is on the root domain.
const Path = "/__cradle/panel"

// The page is built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts it into html.
//
//go:embed html/panel.html html/panel.js html/panel.css
var files embed.FS

// Admins says who may use the panel.
type Admins interface {
	// Admin returns who sent r, by each tenant that they have the grant for.
	Admin(r *http.Request) (map[string]string, error)
}

// Plugin is a core.Plugin.
type Plugin struct {
	objects  core.Objects
	firewall core.Firewall
	services core.Services
	boxes    core.Boxes
	admins   Admins
	secrets  Secrets
	types    []conf.ServiceType
}

// New returns the plugin. admins use the panel; nil: there is none. types are of
// the services that it makes. Without secrets, it makes none.
func New(objects core.Objects, firewall core.Firewall, services core.Services, boxes core.Boxes, admins Admins, secrets Secrets, types ...conf.ServiceType) *Plugin {
	return &Plugin{objects, firewall, services, boxes, admins, secrets, types}
}

func (p *Plugin) Routes(_, pages *http.ServeMux) {
	if p.admins == nil {
		return
	}
	pages.HandleFunc("GET "+Path, p.admin(func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		serveFile(w, r, "panel.html")
	}))
	// These two are the same for everyone, and have nothing of any tenant.
	for _, name := range []string{"panel.js", "panel.css"} {
		pages.HandleFunc("GET "+Path+"/"+name, func(w http.ResponseWriter, r *http.Request) { serveFile(w, r, name) })
	}
	pages.HandleFunc("GET "+Path+"/graph", p.admin(p.showGraph))
	pages.HandleFunc("POST "+Path+"/routes", p.action(p.setRoutes))
	pages.HandleFunc("POST "+Path+"/boxes/{name}/{action}", p.action(p.runBox))
	pages.HandleFunc("POST "+Path+"/services/{name}/restart", p.action(p.restartService))
	if p.secrets == nil {
		return
	}
	pages.HandleFunc("POST "+Path+"/services", p.action(p.addService))
	pages.HandleFunc("POST "+Path+"/services/{name}", p.action(p.changeService))
	pages.HandleFunc("POST "+Path+"/services/{name}/remove", p.action(p.removeService))
	pages.HandleFunc("POST "+Path+"/secrets", p.action(p.addSecret))
	pages.HandleFunc("POST "+Path+"/secrets/{name}", p.action(p.replaceSecret))
	pages.HandleFunc("POST "+Path+"/secrets/{name}/remove", p.action(p.removeSecret))
}

func (p *Plugin) Run(context.Context) error { return nil }

// admin has fn answer those who have the grant for a tenant. by has who the
// visitor is in each.
func (p *Plugin) admin(fn func(w http.ResponseWriter, r *http.Request, by map[string]string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		by, err := p.admins.Admin(r)
		switch {
		case err != nil:
			slog.Error("the admin panel", "error", err)
			http.Error(w, "the daemon failed", http.StatusInternalServerError)
		case len(by) == 0:
			http.Error(w, "you can't use the admin panel", http.StatusForbidden)
		default:
			fn(w, r, by)
		}
	}
}

// showGraph answers with the graph of ?tenant=, or else of the visitor's first.
func (p *Plugin) showGraph(w http.ResponseWriter, r *http.Request, by map[string]string) {
	tenants := slices.Sorted(maps.Keys(by))
	tenant := r.URL.Query().Get("tenant")
	if tenant == "" {
		tenant = tenants[0]
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if by[tenant] == "" {
		httpapi.Reply(w, nil, httpapi.Error{Code: http.StatusNotFound, Err: errors.New("no such tenant")})
		return
	}
	g, err := p.graph(tenant)
	if err != nil {
		slog.Error("the admin panel", "error", err)
		httpapi.Reply(w, nil, httpapi.Error{Code: http.StatusInternalServerError, Err: errors.New("the daemon failed")})
		return
	}
	g.Tenants = tenants
	httpapi.Reply(w, g, nil)
}

// csp lets the page use the script and the stylesheet of its own host, and
// nothing inline, because approvals and the login are on that host too.
const csp = "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; img-src data:; font-src data:; " +
	"form-action 'none'; frame-ancestors 'none'; base-uri 'none'"

func serveFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := files.ReadFile("html/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

var _ core.Plugin = (*Plugin)(nil)
