// Package panel implements the admin panel plugin, which renders a tenant's
// objects, routes, and problems as a graph. See docs/specs/admin-panel.md.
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

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Path is the URL path of the admin panel on the root domain.
const Path = "/__cradle/panel"

// The page is built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts it into html.
//
//go:embed html/panel.html html/panel.js html/panel.css
var files embed.FS

// Admins authenticates requests to the admin panel and lists configured proxy
// endpoints.
type Admins interface {
	// RegisterPage registers a page-grant action and its post-login home path.
	RegisterPage(action, home string)
	// Allowed returns the caller identity for each tenant they hold a live grant for action.
	Allowed(r *http.Request, action string) (map[string]string, error)
	// Endpoints returns the configured endpoint names in priority order.
	Endpoints() []string
}

// Plugin is a core.Plugin.
type Plugin struct {
	objects  core.Objects
	firewall core.Firewall
	services core.Services
	boxes    core.Boxes
	admins   Admins
	secrets  Secrets
	creds    Credentials
	types    []conf.ServiceType
}

// New returns a panel Plugin. If admins is nil, no routes are registered. If
// secrets is nil, the panel can't change services or secrets. If creds is nil,
// it has no credentials.
func New(objects core.Objects, firewall core.Firewall, services core.Services, boxes core.Boxes, admins Admins, secrets Secrets, creds Credentials, types ...conf.ServiceType) *Plugin {
	if admins != nil {
		admins.RegisterPage(api.Admin, Path)
	}
	return &Plugin{objects, firewall, services, boxes, admins, secrets, creds, types}
}

func (p *Plugin) Routes(_, pages *http.ServeMux) {
	if p.admins == nil {
		return
	}
	pages.HandleFunc("GET "+Path, p.admin(func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		serveFile(w, r, "panel.html")
	}))
	// Static assets are tenant-independent and shared by all users.
	for _, name := range []string{"panel.js", "panel.css"} {
		pages.HandleFunc("GET "+Path+"/"+name, func(w http.ResponseWriter, r *http.Request) { serveFile(w, r, name) })
	}
	pages.HandleFunc("GET "+Path+"/graph", p.admin(p.showGraph))
	pages.HandleFunc("POST "+Path+"/routes", p.action(p.setRoutes))
	pages.HandleFunc("POST "+Path+"/boxes", p.action(p.addBox))
	pages.HandleFunc("POST "+Path+"/boxes/{name}", p.action(p.changeBox))
	pages.HandleFunc("POST "+Path+"/boxes/{name}/remove", p.action(p.removeBox))
	pages.HandleFunc("POST "+Path+"/boxes/{name}/ports", p.action(p.exposePort))
	pages.HandleFunc("POST "+Path+"/boxes/{name}/ports/remove", p.action(p.unexposePort))
	pages.HandleFunc("POST "+Path+"/boxes/{name}/{action}", p.action(p.runBox))
	pages.HandleFunc("GET "+Path+"/boxes/{name}/shell", p.admin(p.boxShell))
	pages.HandleFunc("POST "+Path+"/services/{name}/restart", p.action(p.restartService))
	if p.creds != nil {
		pages.HandleFunc("POST "+Path+"/credentials", p.action(p.setCredential))
		pages.HandleFunc("POST "+Path+"/credentials/remove", p.action(p.removeCredential))
	}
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

// admin wraps fn to require at least one tenant admin grant, passing the caller
// identity per tenant.
func (p *Plugin) admin(fn func(w http.ResponseWriter, r *http.Request, by map[string]string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		by, err := p.admins.Allowed(r, api.Admin)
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

// showGraph returns the graph for ?tenant=, or the caller's first tenant if omitted.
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

// csp allows only same-origin scripts and styles (no inline code) because login
// and approvals share this origin.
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
