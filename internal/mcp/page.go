package mcp

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/pages"
)

//go:embed html/requests.html
var pageFiles embed.FS

var requestsPage = template.Must(template.ParseFS(pageFiles, "html/requests.html"))

// RequestsPath is the page for approving the access that boxes request (see
// docs/specs/access-requests.md), and <RequestsPath>/<id> the one for a single
// request.
const RequestsPath = "/__cradle/requests"

// Approvers says who may use the page, and where it is.
type Approvers interface {
	// RegisterPage registers a page-grant action and its post-login home path.
	RegisterPage(action, home string)
	// Allowed returns who sent r, by each tenant that they have a live grant for action.
	Allowed(r *http.Request, action string) (map[string]string, error)
	// URL is where visitors find a path of the pages, or empty if nowhere.
	URL(path string) string
}

type pageData struct {
	Action string
	Access api.AccessPage
}

// visit is a request to the page. id is 0 for the one without a request, and by
// has who the visitor is in each tenant that they can approve for.
type visit struct {
	*http.Request
	id int64
	by map[string]string
}

func (p *Plugin) page(fn func(http.ResponseWriter, visit)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := visit{Request: r}
		var err error
		if id := r.PathValue("id"); id != "" {
			if v.id, err = strconv.ParseInt(id, 10, 64); err != nil || v.id < 1 {
				http.NotFound(w, r)
				return
			}
		}
		if v.by, err = p.approvers.Allowed(r, api.Approve); err != nil {
			pageFailed(w, err)
			return
		}
		if len(v.by) == 0 {
			http.Error(w, "you can't approve requests", http.StatusForbidden)
			return
		}
		fn(w, v)
	}
}

func pageFailed(w http.ResponseWriter, err error) {
	slog.Error("the page of access requests", "error", err)
	http.Error(w, "the daemon failed", http.StatusInternalServerError)
}

func (p *Plugin) showPage(w http.ResponseWriter, v visit) { p.writePage(w, v, nil) }

// writePage shows the page, with failed, if set, as why the last change didn't
// work.
func (p *Plugin) writePage(w http.ResponseWriter, v visit, failed error) {
	access, err := p.accessPage(v.by, v.id)
	switch {
	case errors.Is(err, errNoRequest):
		http.NotFound(w, v.Request)
		return
	case err != nil:
		pageFailed(w, err)
		return
	}
	code, msg := http.StatusOK, ""
	if failed != nil {
		code, msg = http.StatusConflict, failed.Error()
	}
	host := (&url.URL{Host: v.Host}).Hostname()
	pages.Write(w, code, requestsPage, pages.Page{Host: host, Error: msg, Data: pageData{Action: v.URL.Path, Access: access}})
}

// changePage approves, denies or revokes, and goes back to the page.
func (p *Plugin) changePage(w http.ResponseWriter, v visit) {
	v.Body = http.MaxBytesReader(w, v.Body, 4<<10)
	if err := v.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if err := p.changeAccess(v); err != nil {
		p.writePage(w, v, err)
		return
	}
	http.Redirect(w, v.Request, v.URL.Path, http.StatusSeeOther)
}

func (p *Plugin) changeAccess(v visit) error {
	f := v.PostForm
	switch do := f.Get("do"); do {
	case "approve", "deny":
		id, err := strconv.ParseInt(f.Get("id"), 10, 64)
		if err != nil {
			return errNoRequest
		}
		r, err := p.store.request(id)
		if err != nil {
			return err
		}
		who := v.by[conf.TenantOf(r.Box)]
		if who == "" {
			return errNoRequest
		}
		_, err = p.decide(id, do == "approve", who)
		return err
	case "revoke":
		return p.revoke(v.by, api.Access{Network: f.Get("network"), Service: f.Get("service"), Name: f.Get("name")})
	default:
		return fmt.Errorf("unknown action %q", do)
	}
}

// accessPage is what the page shows a visitor for request id, or for 0 without
// one.
func (p *Plugin) accessPage(by map[string]string, id int64) (api.AccessPage, error) {
	var out api.AccessPage
	st, err := p.objects.Load()
	if err != nil {
		return out, err
	}
	c := st.Config
	requests, err := p.store.requests()
	if err != nil {
		return out, err
	}
	for _, r := range requests {
		if by[conf.TenantOf(r.Box)] == "" {
			continue
		}
		if r = p.withURL(r); r.ID == id {
			out.Request, out.Boxes = &r, boxesOf(c, r.Network)
		} else if r.Status == api.Pending {
			out.Pending = append(out.Pending, r)
		}
	}
	if id != 0 && out.Request == nil {
		return out, errNoRequest
	}

	approvals, err := p.store.approvals()
	if err != nil {
		return out, err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if by[conf.TenantOf(name)] == "" {
			continue
		}
		for _, r := range c.Networks[name].Routes {
			a := api.Access{Network: name, Service: r.Service, Name: cmp.Or(r.Name, conf.DefaultRoute)}
			if i := slices.IndexFunc(approvals, func(v api.Access) bool { return sameRoute(v, a) }); i >= 0 {
				a = approvals[i]
			}
			out.Access = append(out.Access, a)
		}
	}
	rank := func(a api.Access) int {
		switch {
		case a.Approved.IsZero():
			return 2
		case out.Request != nil && slices.Contains(out.Request.Names, a.Name):
			return 0
		}
		return 1
	}
	slices.SortStableFunc(out.Access, func(a, b api.Access) int { return rank(a) - rank(b) })
	return out, nil
}

func sameRoute(a, b api.Access) bool {
	return a.Network == b.Network && a.Service == b.Service && a.Name == b.Name
}

// revoke removes a route that an approved request added.
func (p *Plugin) revoke(by map[string]string, route api.Access) error {
	tenant := conf.TenantOf(route.Network)
	who := by[tenant]
	err := core.UpdateRules(p.firewall, tenant, func(rules []core.Rule) (add, remove []core.Rule, err error) {
		approvals, err := p.store.approvals()
		if err != nil {
			return nil, nil, err
		}
		rule := routeRule(route.Network, route.Name, route.Service)
		if who == "" || !slices.Contains(rules, rule) || !slices.ContainsFunc(approvals, func(a api.Access) bool { return sameRoute(a, route) }) {
			return nil, nil, fmt.Errorf("network %s has no approved route for %s", route.Network, route.Name)
		}
		return nil, []core.Rule{rule}, nil
	})
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("access revoked", "network", route.Network, "service", route.Service, "name", route.Name, "by", who)
	}
	return err
}

func (p *Plugin) withURL(r api.Request) api.Request {
	if r.ID != 0 && p.approvers != nil {
		r.URL = p.approvers.URL(RequestsPath + "/" + strconv.FormatInt(r.ID, 10))
	}
	return r
}
