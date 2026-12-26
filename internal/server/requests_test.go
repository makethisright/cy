package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/decision"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/token"
)

// requestServer is testServer, with routes for the network dev.
func requestServer(t *testing.T, routes ...string) *Server {
	t.Helper()
	s := testServer(t)
	s.RoutesChanged = func() error { return nil }
	add(t, s, conf.KindService, "vpn", "Unit=vpn.service", "Exit=wg0")
	add(t, s, conf.KindService, "api", "Unit=api.service")
	routeDev(t, s, routes...)
	return s
}

// routeDev replaces the routes of the network dev.
func routeDev(t *testing.T, s *Server, routes ...string) {
	t.Helper()
	setKey(t, s, conf.KindNetwork, "dev", "Route", routes...)
}

// setKey gives object kind/name values for key, without applying it.
func setKey(t *testing.T, s *Server, kind, name, key string, values ...string) {
	t.Helper()
	st, err := s.State.Load()
	if err != nil {
		t.Fatal(err)
	}
	o, err := st.Object(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	o.Set(key, values...)
	save(t, s, core.Change{Put: []conf.Object{o}})
}

func devRoutes(t *testing.T, s *Server) []string {
	t.Helper()
	st, err := s.State.Load()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, r := range routesOf(st.Config.Networks["dev"]) {
		out = append(out, r.Name+" "+r.Service)
	}
	return out
}

func mustAsk(t *testing.T, s *Server, box string, names ...string) api.Request {
	t.Helper()
	r, err := s.ask(box, names, "", "need it")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newToken(t *testing.T, s *Server, sc token.Scope) string {
	t.Helper()
	tok, err := s.Tokens.Create(sc, "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Secret
}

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
			s := requestServer(t, c.routes...)
			before := devRoutes(t, s)
			if c.reason == "" {
				c.reason = "need it"
			}
			r, err := s.ask("a", c.names, c.service, c.reason)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("%v, want %q", err, c.err)
				}
				if all, _ := s.State.Requests(); len(all) != 0 {
					t.Errorf("saved %+v", all)
				}
				return
			}
			if err != nil || r.Service != c.want || r.Status != api.Pending || len(r.Names) != 1 || r.Network != "dev" {
				t.Errorf("%+v, %v", r, err)
			}
			if after := devRoutes(t, s); !slices.Equal(before, after) {
				t.Errorf("asking changed the routes to %q", after)
			}
		})
	}
}

func TestDecide(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	h := s.Handler()
	r := mustAsk(t, s, "a", "new.com")
	var got api.Request
	mustCall(t, h, "POST", "/v1/requests/"+itoa(r.ID)+"/approve", nil, &got)
	if got.Status != api.Approved || got.By != byHost || got.URL != "https://x.test/__cradle/requests/1" {
		t.Errorf("%+v", got)
	}
	want := []string{"known.com direct", "new.com direct"}
	if routes := devRoutes(t, s); !slices.Equal(routes, want) {
		t.Errorf("routes %q", routes)
	}
	for _, verb := range []string{"approve", "deny"} {
		if err := refused(t, s, "POST", "/v1/requests/"+itoa(r.ID)+"/"+verb, nil); !strings.Contains(err, "already approved by the host") {
			t.Errorf("%s again: %s", verb, err)
		}
	}

	denied := mustAsk(t, s, "a", "bad.com")
	mustCall(t, h, "POST", "/v1/requests/"+itoa(denied.ID)+"/deny", nil, &got)
	if got.Status != api.Denied || !slices.Equal(devRoutes(t, s), want) {
		t.Errorf("%+v, routes %q", got, devRoutes(t, s))
	}

	// What changed since the request can't be approved, and stays pending.
	moved, routed := mustAsk(t, s, "b", "b.com"), mustAsk(t, s, "a", "late.com")
	add(t, s, conf.KindNetwork, "lab", "Route=known.com service:direct")
	setKey(t, s, conf.KindBox, "b", "Network", "lab")
	routeDev(t, s, "known.com service:direct", "late.com service:vpn")
	for id, want := range map[int64]string{moved.ID: "no longer in network dev", routed.ID: "already has a route for late.com"} {
		if err := refused(t, s, "POST", "/v1/requests/"+itoa(id)+"/approve", nil); !strings.Contains(err, want) {
			t.Errorf("%s, want %q", err, want)
		}
		if r, _ := s.State.Request(id); r.Status != api.Pending {
			t.Errorf("%+v", r)
		}
	}
	if routes := devRoutes(t, s); !slices.Contains(routes, "late.com vpn") {
		t.Errorf("a request moved a name: %q", routes)
	}
	if err := refused(t, s, "POST", "/v1/requests/99/approve", nil); !strings.Contains(err, "no such request") {
		t.Error(err)
	}
}

// An approval that is saved but can't be applied is still an approval.
func TestDecideUnapplied(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	r := mustAsk(t, s, "a", "new.com")
	f := fakeSystemctl(s)
	f.fail = "daemon-reload"
	if _, err := s.decide(r.ID, true, "me", ""); err == nil || !strings.Contains(err.Error(), "saved, but not applied") {
		t.Errorf("%v", err)
	}
	if r, _ := s.State.Request(r.ID); r.Status != api.Approved || !slices.Contains(devRoutes(t, s), "new.com direct") {
		t.Errorf("%+v, routes %q", r, devRoutes(t, s))
	}
}

func TestAccessPage(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	addAcme(t, s)
	ctx := context.Background()
	mine := []string{newToken(t, s, token.Scope{Tenant: conf.DefaultTenant, Approve: true})}
	acme := []string{newToken(t, s, token.Scope{Tenant: "acme", Approve: true})}
	first := mustAsk(t, s, "a", "one.com")
	other := mustAsk(t, s, "b", "two.com")

	// Neither another tenant's approver, nor a token for hosts, nor an
	// expired one.
	old, err := s.Tokens.Create(token.Scope{Tenant: conf.DefaultTenant, Approve: true}, "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tokens.Expire(old.ID, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, tokens := range [][]string{acme, {newToken(t, s, token.Scope{Tenant: conf.DefaultTenant})}, {old.Secret}, {token.Hash(mine[0])}, {""}, nil} {
		if _, err := s.Page(ctx, tokens, first.ID); !errors.Is(err, proxy.ErrNoRequest) {
			t.Errorf("%q sees it: %v", tokens, err)
		}
		if err := s.Decide(ctx, tokens, first.ID, true); !errors.Is(err, proxy.ErrNoRequest) {
			t.Errorf("%q approves it: %v", tokens, err)
		}
		if p, err := s.Page(ctx, tokens, 0); err != nil || len(p.Pending)+len(p.Access) != 0 {
			t.Errorf("%q sees %+v, %v", tokens, p, err)
		}
	}

	if err := s.Decide(ctx, mine, first.ID, true); err != nil {
		t.Fatal(err)
	}
	p, err := s.Page(ctx, mine, other.ID)
	if err != nil || p.Request == nil || p.Request.ID != other.ID || len(p.Pending) != 0 || !slices.Equal(p.Boxes, []string{"a", "b"}) {
		t.Fatalf("%+v, %v", p, err)
	}
	if len(p.Access) != 2 || p.Access[0].Name != "one.com" || p.Access[0].By != "token #1" || p.Access[0].Box != "a" || p.Access[1].Name != "known.com" || !p.Access[1].Approved.IsZero() {
		t.Errorf("access %+v", p.Access)
	}

	// Only approved routes can be revoked, and by the tenant's approver.
	one := api.Access{Network: "dev", Service: "direct", Name: "one.com"}
	if s.Revoke(ctx, acme, one) == nil || s.Revoke(ctx, mine, api.Access{Network: "dev", Service: "direct", Name: "known.com"}) == nil {
		t.Error("revoked")
	}
	if err := s.Revoke(ctx, mine, one); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Page(ctx, mine, 0); len(p.Access) != 1 || len(p.Pending) != 1 || !slices.Equal(devRoutes(t, s), []string{"known.com direct"}) {
		t.Errorf("%+v, routes %q", p, devRoutes(t, s))
	}
	if s.Revoke(ctx, mine, one) == nil {
		t.Error("revoked twice")
	}
}

// Approvals for a name in the request come first, from every network.
func TestAccessOrder(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	add(t, s, conf.KindNetwork, "lab", "Route=known.com service:direct")
	add(t, s, conf.KindBox, "c", "Image=i", "Network=lab")
	for _, names := range [][]string{{"a.com"}, {"same.com"}} {
		if _, err := s.decide(mustAsk(t, s, "a", names...).ID, true, "me", ""); err != nil {
			t.Fatal(err)
		}
	}
	r := mustAsk(t, s, "c", "same.com")
	p, err := s.Page(context.Background(), []string{newToken(t, s, token.Scope{Tenant: conf.DefaultTenant, Approve: true})}, r.ID)
	var names []string
	for _, a := range p.Access {
		names = append(names, a.Network+" "+a.Name)
	}
	if want := []string{"dev same.com", "dev a.com", "dev known.com", "lab known.com"}; err != nil || !slices.Equal(names, want) {
		t.Errorf("%q, %v, want %q", names, err, want)
	}
}

type fakeDecider struct {
	ans  decision.Answer
	err  error
	hold chan struct{} // if set, Decide waits for it
	got  []string      // model, rules and question of each call
}

func (f *fakeDecider) Decide(_ context.Context, model, rules string, q any) (decision.Answer, error) {
	data, _ := json.Marshal(q)
	f.got = append(f.got, model, rules, string(data))
	if f.hold != nil {
		<-f.hold
	}
	return f.ans, f.err
}

func TestJudge(t *testing.T) {
	policy := api.Policy{Model: "m", Prompt: "rules"}
	for name, c := range map[string]struct {
		decider fakeDecider
		status  string
		by      string
		note    string
	}{
		"approve": {fakeDecider{ans: decision.Answer{Decision: decision.Approve, Reason: "fine"}}, api.Approved, "model m", "fine"},
		"deny":    {fakeDecider{ans: decision.Answer{Decision: decision.Deny, Reason: "no"}}, api.Denied, "model m", "no"},
		"ask":     {fakeDecider{ans: decision.Answer{Decision: decision.Ask, Reason: "unsure"}}, api.Pending, "", "unsure"},
		"long":    {fakeDecider{ans: decision.Answer{Decision: decision.Ask, Reason: strings.Repeat("ä", maxReason+1)}}, api.Pending, "", strings.Repeat("ä", maxReason) + "…"},
		"error":   {fakeDecider{err: errors.New("secret detail")}, api.Pending, "", "The decision model didn't answer."},
	} {
		t.Run(name, func(t *testing.T) {
			s := requestServer(t, "known.com service:direct")
			s.Decider = &c.decider
			mustCall(t, s.Handler(), "PUT", "/v1/policies/default", policy, nil)
			r := mustAsk(t, s, "a", "new.com")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, err := s.await(ctx, r.ID, true)
			if err != nil || ctx.Err() != nil || r.Status != c.status || r.By != c.by || r.Note != c.note {
				t.Errorf("%+v, %v", r, err)
			}
			if got := slices.Contains(devRoutes(t, s), "new.com direct"); got != (c.status == api.Approved) {
				t.Errorf("routes %q", devRoutes(t, s))
			}
			want := `{"box":"a","network":"dev","boxes":["a","b"],"names":["new.com"],"service":"direct","reason":"need it","routes":[{"name":"known.com","service":"direct"}]}`
			if !slices.Equal(c.decider.got, []string{"m", "rules", want}) {
				t.Errorf("asked %q", c.decider.got)
			}
		})
	}
}

// A person can decide while the model still works, and that stays.
func TestJudgeLate(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	f := &fakeDecider{ans: decision.Answer{Decision: decision.Approve}, hold: make(chan struct{})}
	s.Decider = f
	mustCall(t, s.Handler(), "PUT", "/v1/policies/default", api.Policy{Model: "m", Prompt: "rules"}, nil)
	r := mustAsk(t, s, "a", "new.com")
	if _, err := s.decide(r.ID, false, "me", ""); err != nil {
		t.Fatal(err)
	}
	close(f.hold)
	for judging := true; judging; {
		s.waitMu.Lock()
		judging = s.judging[r.ID]
		s.waitMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if r, _ := s.State.Request(r.ID); r.Status != api.Denied || r.By != "me" || len(devRoutes(t, s)) != 1 {
		t.Errorf("%+v, routes %q", r, devRoutes(t, s))
	}
}

func TestPolicyAPI(t *testing.T) {
	s := requestServer(t)
	p := api.Policy{Model: "m", Prompt: "rules"}
	if err := refused(t, s, "PUT", "/v1/policies/default", p); !strings.Contains(err, "--model-key-file") {
		t.Error(err)
	}
	s.Decider = &fakeDecider{}
	for path, in := range map[string]api.Policy{"nope": p, "default": {Model: "m"}} {
		refused(t, s, "PUT", "/v1/policies/"+path, in)
	}
	refused(t, s, "GET", "/v1/policies/default", nil)
	mustCall(t, s.Handler(), "PUT", "/v1/policies/default", p, nil)
	var got api.Policy
	mustCall(t, s.Handler(), "GET", "/v1/policies/default", nil, &got)
	if got != p {
		t.Errorf("%+v", got)
	}
	mustCall(t, s.Handler(), "DELETE", "/v1/policies/default", nil, nil)
	refused(t, s, "GET", "/v1/policies/default", nil)
}

func TestApproverToken(t *testing.T) {
	s := requestServer(t)
	h := s.Handler()
	var tok api.Token
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Tenant: conf.DefaultTenant, Approve: true}, &tok)
	if !tok.Approve || len(tok.Hosts) != 0 || tok.Login != proxy.ApproverURL("x.test", tok.Secret) {
		t.Errorf("%+v", tok)
	}
	var of []api.Token
	mustCall(t, h, "GET", "/v1/tokens?box=a", nil, &of)
	if len(of) != 0 {
		t.Errorf("opens box a: %+v", of)
	}
	for _, in := range []api.NewToken{{Box: "a", Approve: true}, {Tenant: "nope", Approve: true}, {Tenant: conf.DefaultTenant, Edges: []string{"edge"}, Approve: true}} {
		if call(t, h, "POST", "/v1/tokens", in, nil) == http.StatusOK {
			t.Errorf("made %+v", in)
		}
	}
}

// A person follows an approver token's login link, opens the link that the
// agent showed, and approves, all through the proxy.
func TestApproveInBrowser(t *testing.T) {
	s := requestServer(t, "known.com service:direct")
	dir, err := os.MkdirTemp("", "cradle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var tok api.Token
	mustCall(t, s.Handler(), "POST", "/v1/tokens", api.NewToken{Tenant: conf.DefaultTenant, Approve: true}, &tok)
	r := s.withURL(mustAsk(t, s, "a", "new.com"))

	table := &proxy.Table{Source: s.State, Tokens: s.Tokens, Domain: s.Domain, Edge: proxy.LocalEdge}
	go proxy.ServeBroker(ln, table, nil, s)
	broker := &proxy.UnixBroker{Socket: ln.Addr().String()}
	px := &proxy.Server{Domain: s.Domain, Backend: broker, Access: broker}
	if err := errors.Join(table.Reload(), px.Refresh()); err != nil {
		t.Fatal(err)
	}
	var cookies []*http.Cookie
	open := func(method, link, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, link, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Dest", "document")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		px.ServeHTTP(w, req)
		return w
	}

	w := open("GET", tok.Login, "")
	cookies = w.Result().Cookies()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/__cradle/requests" {
		t.Fatalf("login: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := open("GET", r.URL, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "new.com") {
		t.Fatalf("page: %d %s", w.Code, w.Body)
	}
	if w := open("POST", r.URL, "do=approve&id="+itoa(r.ID)); w.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	if routes := devRoutes(t, s); !slices.Contains(routes, "new.com direct") {
		t.Errorf("routes %q", routes)
	}
	if w := open("POST", r.URL, "do=revoke&network=dev&service=direct&name=new.com"); w.Code != http.StatusSeeOther || len(devRoutes(t, s)) != 1 {
		t.Errorf("revoke: %d %s", w.Code, w.Body)
	}
}
