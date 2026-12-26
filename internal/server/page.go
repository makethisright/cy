package server

import (
	"cmp"
	"errors"
	"fmt"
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
	"github.com/makethisright/cradle/internal/state"
)

// RequestsPath is the page for approving the access that boxes request (see
// docs/specs/access-requests.md), and <RequestsPath>/<id> the one for a single
// request.
const RequestsPath = "/__cradle/requests"

// Approvers says who may use the page, and where it is.
type Approvers interface {
	// Approver returns who sent r, by each tenant that they can approve for.
	Approver(r *http.Request) (map[string]string, error)
	// URL is where visitors find a path of the pages, or empty if nowhere.
	URL(path string) string
}

// Pages is the page. It needs Approvers. Whatever serves it must refuse requests
// that another origin started.
func (s *Server) Pages() http.Handler {
	mux := http.NewServeMux()
	for _, path := range []string{RequestsPath, RequestsPath + "/{id}"} {
		mux.HandleFunc("GET "+path, s.page(s.showPage))
		mux.HandleFunc("POST "+path, s.page(s.changePage))
	}
	return mux
}

// visit is a request to the page. id is 0 for the one without a request, and by
// has who the visitor is in each tenant that they can approve for.
type visit struct {
	*http.Request
	id int64
	by map[string]string
}

func (s *Server) page(fn func(http.ResponseWriter, visit)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := visit{Request: r}
		var err error
		if id := r.PathValue("id"); id != "" {
			if v.id, err = strconv.ParseInt(id, 10, 64); err != nil || v.id < 1 {
				http.NotFound(w, r)
				return
			}
		}
		if v.by, err = s.Approvers.Approver(r); err != nil {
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

func (s *Server) showPage(w http.ResponseWriter, v visit) { s.writePage(w, v, nil) }

// writePage shows the page, with failed, if set, as why the last change didn't
// work.
func (s *Server) writePage(w http.ResponseWriter, v visit, failed error) {
	p, err := s.accessPage(v.by, v.id)
	switch {
	case errors.Is(err, state.ErrNoRequest):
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
	pages.Write(w, code, pages.Requests, pages.Page{Action: v.URL.Path, Host: host, Error: msg, Access: p})
}

// changePage approves, denies or revokes, and goes back to the page.
func (s *Server) changePage(w http.ResponseWriter, v visit) {
	v.Body = http.MaxBytesReader(w, v.Body, 4<<10)
	if err := v.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if err := s.changeAccess(v); err != nil {
		s.writePage(w, v, err)
		return
	}
	http.Redirect(w, v.Request, v.URL.Path, http.StatusSeeOther)
}

func (s *Server) changeAccess(v visit) error {
	f := v.PostForm
	switch do := f.Get("do"); do {
	case "approve", "deny":
		id, err := strconv.ParseInt(f.Get("id"), 10, 64)
		if err != nil {
			return state.ErrNoRequest
		}
		r, err := s.State.Request(id)
		if err != nil {
			return err
		}
		who := v.by[conf.TenantOf(r.Box)]
		if who == "" {
			return state.ErrNoRequest
		}
		_, err = s.decide(id, do == "approve", who, "")
		return err
	case "revoke":
		return s.revoke(v.by, api.Access{Network: f.Get("network"), Service: f.Get("service"), Name: f.Get("name")})
	default:
		return fmt.Errorf("unknown action %q", do)
	}
}

// accessPage is what the page shows a visitor for request id, or for 0 without
// one.
func (s *Server) accessPage(by map[string]string, id int64) (api.AccessPage, error) {
	var p api.AccessPage
	st, err := s.Objects.Load()
	if err != nil {
		return p, err
	}
	c := st.Config
	requests, err := s.State.Requests()
	if err != nil {
		return p, err
	}
	for _, r := range requests {
		if by[conf.TenantOf(r.Box)] == "" {
			continue
		}
		if r = s.withURL(r); r.ID == id {
			p.Request, p.Boxes = &r, boxesOf(c, r.Network)
		} else if r.Status == api.Pending {
			p.Pending = append(p.Pending, r)
		}
	}
	if id != 0 && p.Request == nil {
		return p, state.ErrNoRequest
	}

	approvals, err := s.State.Approvals()
	if err != nil {
		return p, err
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
			p.Access = append(p.Access, a)
		}
	}
	rank := func(a api.Access) int {
		switch {
		case a.Approved.IsZero():
			return 2
		case p.Request != nil && slices.Contains(p.Request.Names, a.Name):
			return 0
		}
		return 1
	}
	slices.SortStableFunc(p.Access, func(a, b api.Access) int { return rank(a) - rank(b) })
	return p, nil
}

func sameRoute(a, b api.Access) bool {
	return a.Network == b.Network && a.Service == b.Service && a.Name == b.Name
}

// revoke removes a route that an approved request added.
func (s *Server) revoke(by map[string]string, route api.Access) error {
	tenant := conf.TenantOf(route.Network)
	who := by[tenant]
	err := core.UpdateRules(s.Firewall, tenant, func([]core.Rule) (add, remove []core.Rule, err error) {
		approvals, err := s.State.Approvals()
		if err != nil {
			return nil, nil, err
		}
		if who == "" || !slices.ContainsFunc(approvals, func(a api.Access) bool { return sameRoute(a, route) }) {
			return nil, nil, fmt.Errorf("network %s has no approved route for %s", route.Network, route.Name)
		}
		return nil, []core.Rule{routeRule(route.Network, route.Name, route.Service)}, nil
	})
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("access revoked", "network", route.Network, "service", route.Service, "name", route.Name, "by", who)
	}
	return err
}

func (s *Server) withURL(r api.Request) api.Request {
	if r.ID != 0 && s.Approvers != nil {
		r.URL = s.Approvers.URL(RequestsPath + "/" + strconv.FormatInt(r.ID, 10))
	}
	return r
}
