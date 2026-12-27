package mcp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
)

func TestAsk(t *testing.T) {
	many := make([]string, maxNames+1)
	for i := range many {
		many[i] = fmt.Sprintf("a%d.com", i)
	}
	named := []string{"known.com service:direct"}
	for name, c := range map[string]struct {
		routes  []string
		names   []string
		service string
		reason  string // "": "need it"
		want    string // the service
		err     string
	}{
		"only exit":         {routes: named, names: []string{"New.com.", "new.com"}, want: "direct"},
		"given service":     {routes: named, names: []string{"new.com"}, service: "vpn", want: "vpn"},
		"service by name":   {routes: named, names: []string{"api.cyac.internal"}, want: "api"},
		"default and api":   {routes: []string{"default service:vpn"}, names: []string{"api.cyac.internal"}, want: "api"},
		"default, other":    {routes: []string{"default service:vpn"}, names: []string{"new.com"}, service: "direct", want: "direct"},
		"sealed":            {names: []string{"new.com"}, service: "direct", err: "sealed"},
		"sealed, no exit":   {names: []string{"new.com"}, err: "uses 0 exits"},
		"two exits":         {routes: append(named, "b.com service:vpn"), names: []string{"new.com"}, err: "uses 2 exits"},
		"default":           {routes: []string{"default service:vpn"}, names: []string{"new.com"}, err: "reachable already"},
		"routed":            {routes: named, names: []string{"new.com", "KNOWN.com"}, err: "already has a route for known.com"},
		"routed, elsewhere": {routes: named, names: []string{"known.com"}, service: "vpn", err: "already has a route"},
		"other's name":      {routes: named, names: []string{"api.cyac.internal"}, service: "vpn", err: "only leads to service api"},
		"mixed":             {routes: named, names: []string{"api.cyac.internal", "new.com", "vpn.cyac.internal"}, err: "only leads to"},
		"no service's name": {routes: named, names: []string{"direct.acme.cyac.internal"}, err: "invalid service"},
		"an exit's name":    {routes: named, names: []string{"vpn.cyac.internal"}, err: "can't lead to service vpn"},
		"no service":        {routes: named, names: []string{"new.com"}, service: "nope", err: "not usable"},
		"other tenant's":    {routes: named, names: []string{"new.com"}, service: "x.acme", err: "invalid service"},
		"a box's name":      {routes: named, names: []string{"b.cyac.internal"}, err: "service b"},
		"no names":          {routes: named, err: "1 to 20 names"},
		"many names":        {routes: named, names: many, err: "1 to 20 names"},
		"wildcard":          {routes: named, names: []string{"*.new.com"}, err: "not a full DNS name"},
		"address":           {routes: named, names: []string{"1.2.3.4"}, err: "not a full DNS name"},
		"setting":           {routes: named, names: []string{"a.com service:vpn"}, err: "not a full DNS name"},
		"blank reason":      {routes: named, names: []string{"new.com"}, reason: "  ", err: "needs a reason"},
		"long reason":       {routes: named, names: []string{"new.com"}, reason: strings.Repeat("ä", maxReason+1), err: "more than 1000"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDaemon(t, c.routes...)
			before := d.routes()
			if c.reason == "" {
				c.reason = "need it"
			}
			r, err := d.ask("a", c.names, c.service, c.reason)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("%v, want %q", err, c.err)
				}
				if all, _ := d.store.requests(); len(all) != 0 {
					t.Errorf("saved %+v", all)
				}
				return
			}
			if err != nil || r.Service != c.want || r.Status != api.Pending || len(r.Names) != 1 || r.Network != "dev" {
				t.Errorf("%+v, %v", r, err)
			}
			if after := d.routes(); !slices.Equal(before, after) {
				t.Errorf("asking changed the routes to %q", after)
			}
		})
	}
}

func TestDecide(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	r := d.mustAsk("a", "new.com")
	var got api.Request
	d.must("POST", "/v1/requests/"+itoa(r.ID)+"/approve", nil, &got)
	if got.Status != api.Approved || got.By != byHost || got.URL != "https://x.test/__cradle/requests/1" {
		t.Errorf("%+v", got)
	}
	want := []string{"known.com direct", "new.com direct"}
	if routes := d.routes(); !slices.Equal(routes, want) {
		t.Errorf("routes %q", routes)
	}
	for _, verb := range []string{"approve", "deny"} {
		if err := d.refused("POST", "/v1/requests/"+itoa(r.ID)+"/"+verb, nil); !strings.Contains(err, "already approved by the host") {
			t.Errorf("%s again: %s", verb, err)
		}
	}

	denied := d.mustAsk("a", "bad.com")
	d.must("POST", "/v1/requests/"+itoa(denied.ID)+"/deny", nil, &got)
	if got.Status != api.Denied || !slices.Equal(d.routes(), want) {
		t.Errorf("%+v, routes %q", got, d.routes())
	}

	// What changed since the request can't be approved, and stays pending.
	moved, routed := d.mustAsk("b", "b.com"), d.mustAsk("a", "late.com")
	d.put(conf.KindNetwork, "lab", "Route=known.com service:direct")
	d.put(conf.KindBox, "b", "Image=i", "Network=lab")
	d.put(conf.KindNetwork, "dev", "Route=known.com service:direct", "Route=late.com service:vpn")
	for id, want := range map[int64]string{moved.ID: "no longer in network dev", routed.ID: "already has a route for late.com"} {
		if err := d.refused("POST", "/v1/requests/"+itoa(id)+"/approve", nil); !strings.Contains(err, want) {
			t.Errorf("%s, want %q", err, want)
		}
		if r, _ := d.store.request(id); r.Status != api.Pending {
			t.Errorf("%+v", r)
		}
	}
	if routes := d.routes(); !slices.Contains(routes, "late.com vpn") {
		t.Errorf("a request moved a name: %q", routes)
	}
	if err := d.refused("POST", "/v1/requests/99/approve", nil); !strings.Contains(err, "no such request") {
		t.Error(err)
	}
}

// An approval that is saved but can't be applied is still an approval.
func TestDecideUnapplied(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	r := d.mustAsk("a", "new.com")
	d.objects.Zones = "/dev/null/zones"
	if _, err := d.decide(r.ID, true, "me"); err == nil || !strings.Contains(err.Error(), "saved, but not applied") {
		t.Errorf("%v", err)
	}
	if r, _ := d.store.request(r.ID); r.Status != api.Approved || !slices.Contains(d.routes(), "new.com direct") {
		t.Errorf("%+v, routes %q", r, d.routes())
	}
}

// approvers has who the visitor of the page is, in each tenant that they can
// approve for.
type approvers map[string]string

func (approvers) RegisterPage(string, string) {}

func (a approvers) Allowed(*http.Request, string) (map[string]string, error) { return a, nil }

func (approvers) URL(path string) string { return "https://x.test" + path }

// visitPage has by send a request to the page.
func visitPage(d *daemon, by approvers, method, path string, form url.Values) *httptest.ResponseRecorder {
	d.approvers = by
	pages := http.NewServeMux()
	d.Routes(http.NewServeMux(), pages)
	r := httptest.NewRequest(method, "https://x.test"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, r)
	return w
}

func TestAccessPage(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	d.addAcme()
	mine, acme := approvers{"default": "me"}, approvers{"acme": "them"}
	first := d.mustAsk("a", "one.com")
	other := d.mustAsk("b", "two.com")
	path := RequestsPath + "/" + itoa(first.ID)
	approve := url.Values{"do": {"approve"}, "id": {itoa(first.ID)}}

	// Nobody but the tenant's approver can see or decide it.
	if w := visitPage(d, nil, "GET", RequestsPath, nil); w.Code != http.StatusForbidden {
		t.Errorf("a stranger gets %d", w.Code)
	}
	if w := visitPage(d, acme, "GET", path, nil); w.Code != http.StatusNotFound {
		t.Errorf("another tenant's approver gets %d", w.Code)
	}
	if p, err := d.accessPage(acme, 0); err != nil || len(p.Pending)+len(p.Access) != 0 {
		t.Errorf("another tenant's approver sees %+v, %v", p, err)
	}
	visitPage(d, acme, "POST", RequestsPath, approve)
	if r, _ := d.store.request(first.ID); r.Status != api.Pending {
		t.Errorf("another tenant's approver decided: %+v", r)
	}

	if w := visitPage(d, mine, "POST", path, approve); w.Code != http.StatusSeeOther || w.Header().Get("Location") != path {
		t.Fatalf("%d to %q: %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	p, err := d.accessPage(mine, other.ID)
	if err != nil || p.Request == nil || p.Request.ID != other.ID || len(p.Pending) != 0 || !slices.Equal(p.Boxes, []string{"a", "b"}) {
		t.Fatalf("%+v, %v", p, err)
	}
	if len(p.Access) != 2 || p.Access[0].Name != "one.com" || p.Access[0].By != "me" || p.Access[0].Box != "a" || p.Access[1].Name != "known.com" || !p.Access[1].Approved.IsZero() {
		t.Errorf("access %+v", p.Access)
	}

	// Only approved routes can be revoked, and by the tenant's approver.
	revoke := func(by approvers, name string) int {
		return visitPage(d, by, "POST", RequestsPath, url.Values{"do": {"revoke"}, "network": {"dev"}, "service": {"direct"}, "name": {name}}).Code
	}
	if a, b := revoke(acme, "one.com"), revoke(mine, "known.com"); a != http.StatusConflict || b != http.StatusConflict {
		t.Errorf("revoked: %d, %d", a, b)
	}
	if code := revoke(mine, "one.com"); code != http.StatusSeeOther {
		t.Errorf("revoke: %d", code)
	}
	if p, _ := d.accessPage(mine, 0); len(p.Access) != 1 || len(p.Pending) != 1 || !slices.Equal(d.routes(), []string{"known.com direct"}) {
		t.Errorf("%+v, routes %q", p, d.routes())
	}
	if code := revoke(mine, "one.com"); code != http.StatusConflict {
		t.Errorf("revoked twice: %d", code)
	}

	// Why a change failed is on the page.
	if w := visitPage(d, mine, "POST", path, approve); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already approved by me") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := visitPage(d, mine, "POST", RequestsPath, url.Values{"do": {"x"}}); w.Code != http.StatusConflict {
		t.Errorf("unknown action: %d", w.Code)
	}
}

func TestAccessPageHTML(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	me := approvers{"default": "me"}
	if _, err := d.decide(d.mustAsk("a", "old.com").ID, true, "token:1"); err != nil {
		t.Fatal(err)
	}
	r, err := d.ask("a", []string{"new.com"}, "", `<script>alert("x")</script>`)
	if err != nil {
		t.Fatal(err)
	}
	path := RequestsPath + "/" + itoa(r.ID)

	w := visitPage(d, me, "GET", path, nil)
	body := w.Body.String()
	for _, want := range []string{"new.com", "&lt;script&gt;", `value="approve"`, `value="deny"`, "old.com", "token:1", "set on the host"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page has no %q", want)
		}
	}
	if w.Code != 200 || strings.Contains(body, "<script") || strings.Count(body, `value="revoke"`) != 1 {
		t.Errorf("%d %s", w.Code, body)
	}
	if h := w.Header(); h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v", h)
	}
	if body := visitPage(d, me, "GET", RequestsPath, nil).Body.String(); !strings.Contains(body, `href="https://x.test`+path+`"`) || strings.Contains(body, `value="approve"`) {
		t.Errorf("the list: %s", body)
	}
	for _, p := range []string{"/99", "/x", "/-1", "/" + itoa(r.ID) + "/x"} {
		if w := visitPage(d, me, "GET", RequestsPath+p, nil); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

// Approvals for a name in the request come first, from every network.
func TestAccessOrder(t *testing.T) {
	d := newDaemon(t, "known.com service:direct")
	d.put(conf.KindNetwork, "lab", "Route=known.com service:direct")
	d.put(conf.KindBox, "c", "Image=i", "Network=lab")
	for _, names := range [][]string{{"a.com"}, {"same.com"}} {
		if _, err := d.decide(d.mustAsk("a", names...).ID, true, "me"); err != nil {
			t.Fatal(err)
		}
	}
	r := d.mustAsk("c", "same.com")
	p, err := d.accessPage(approvers{"default": "me"}, r.ID)
	var names []string
	for _, a := range p.Access {
		names = append(names, a.Network+" "+a.Name)
	}
	if want := []string{"dev same.com", "dev a.com", "dev known.com", "lab known.com"}; err != nil || !slices.Equal(names, want) {
		t.Errorf("%q, %v, want %q", names, err, want)
	}
}
