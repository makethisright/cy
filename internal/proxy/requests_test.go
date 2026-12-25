package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/token"
)

// fakeAccess has request 7 for whoever has the token "yes", and records what
// it is told to change.
type fakeAccess struct {
	calls []string
	fail  error
}

func (f *fakeAccess) Page(_ context.Context, tokens []string, id int64) (api.AccessPage, error) {
	if !slices.Contains(tokens, "yes") || id != 0 && id != 7 {
		return api.AccessPage{}, ErrNoRequest
	}
	r := api.Request{
		ID: 7, Box: "web", Network: "dev", Service: "direct", Names: []string{"a.example.com"},
		Reason: `<script>alert("x")</script>`, Status: api.Pending, Created: time.Now(), URL: RequestURL("boxes.example.com", 7),
	}
	p := api.AccessPage{Access: []api.Access{
		{Network: "dev", Service: "direct", Name: "old.example.com", Box: "web", By: "token #1", Approved: time.Unix(1e9, 0)},
		{Network: "dev", Service: "direct", Name: "default"},
	}}
	if id == 7 {
		p.Request, p.Boxes = &r, []string{"web", "neighbour"}
	} else {
		p.Pending = []api.Request{r}
	}
	return p, nil
}

func (f *fakeAccess) Decide(_ context.Context, tokens []string, id int64, approve bool) error {
	f.calls = append(f.calls, fmt.Sprint("decide ", id, approve, tokens))
	return f.fail
}

func (f *fakeAccess) Revoke(_ context.Context, tokens []string, a api.Access) error {
	f.calls = append(f.calls, fmt.Sprint("revoke ", a.Network, a.Service, a.Name, tokens))
	return f.fail
}

// approveServer has the tokens of testGrants and "yes", which approves. It
// reaches f through a broker, as the proxy does.
func approveServer(t *testing.T, f Access) *Server {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go ServeBroker(ln, &Table{}, nil, f)
	grants := testGrants()
	for tok, peer := range map[string]string{"yes": "", "peer": "elsewhere"} {
		h := token.Hash(tok)
		grants[h] = []Grant{{Hash: h, Scope: token.Scope{Tenant: conf.DefaultTenant, Approve: true}, Peer: peer}}
	}
	return &Server{Domain: "boxes.example.com", hosts: testHosts, grants: grants, Access: &UnixBroker{Socket: sock}}
}

var ownPage = map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}

func visit(s *Server, method, path string, hdr map[string]string, cookie string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, "https://boxes.example.com"+path, body)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestRequestsPage(t *testing.T) {
	f := &fakeAccess{}
	s := approveServer(t, f)

	// Only a token for approving opens it. The others lead to the login.
	for _, cookie := range []string{"", "all", "tok.box", "peer"} {
		w := visit(s, "GET", requestsPath+"/7", ownPage, cookie, nil)
		u, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || u.Path != loginPath || u.Query().Get("next") != requestsPath+"/7" {
			t.Errorf("%q: %d to %s", cookie, w.Code, u)
		}
		if w := visit(s, "POST", requestsPath, ownPage, cookie, url.Values{"do": {"approve"}, "id": {"7"}}); w.Code != http.StatusUnauthorized {
			t.Errorf("%q: POST got %d", cookie, w.Code)
		}
	}

	w := visit(s, "GET", requestsPath+"/7", ownPage, "all.yes", nil)
	body := w.Body.String()
	for _, want := range []string{"a.example.com", "neighbour", "&lt;script&gt;", `value="approve"`, `value="deny"`, "old.example.com", "token #1", "set on the host"} {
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
	if body := visit(s, "GET", requestsPath, ownPage, "yes", nil).Body.String(); !strings.Contains(body, `href="https://boxes.example.com/__cradle/requests/7"`) || strings.Contains(body, `value="approve"`) {
		t.Errorf("the list: %s", body)
	}
	for _, path := range []string{"/8", "/x", "/-1", "/7/x"} {
		if w := visit(s, "GET", requestsPath+path, ownPage, "yes", nil); w.Code != 404 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("a GET changed something: %q", f.calls)
	}
}

func TestRequestsPagePost(t *testing.T) {
	f := &fakeAccess{}
	s := approveServer(t, f)
	approve := url.Values{"do": {"approve"}, "id": {"7"}}

	// Not from a box's page, or a page anywhere else.
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "same-site"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Origin": "https://web.b.boxes.example.com"},
		{"Origin": "null"},
		{},
	} {
		if w := visit(s, "POST", requestsPath+"/7", hdr, "yes", approve); w.Code != http.StatusForbidden {
			t.Errorf("%v: %d", hdr, w.Code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("changed %q", f.calls)
	}

	for _, form := range []url.Values{
		approve,
		{"do": {"deny"}, "id": {"7"}},
		{"do": {"revoke"}, "network": {"dev"}, "service": {"direct"}, "name": {"a.com"}},
	} {
		w := visit(s, "POST", requestsPath+"/7", ownPage, "all.yes", form)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != requestsPath+"/7" {
			t.Errorf("%v: %d to %q", form, w.Code, w.Header().Get("Location"))
		}
	}
	// The daemon gets the approving tokens only.
	want := []string{"decide 7 true [yes]", "decide 7 false [yes]", "revoke devdirecta.com[yes]"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}

	f.fail = errors.New("already denied")
	if w := visit(s, "POST", requestsPath+"/7", ownPage, "yes", approve); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already denied") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := visit(s, "POST", requestsPath+"/7", ownPage, "yes", url.Values{"do": {"x"}}); w.Code != http.StatusConflict {
		t.Errorf("unknown action: %d", w.Code)
	}
}

func TestApproverLogin(t *testing.T) {
	s := approveServer(t, &fakeAccess{})
	path := func(link string) string { return strings.TrimPrefix(link, "https://boxes.example.com") }
	w := visit(s, "GET", path(ApproverURL("Boxes.example.com", "yes")), ownPage, "tok", nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != requestsPath {
		t.Errorf("%d to %q", w.Code, w.Header().Get("Location"))
	}
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Value != "yes.tok" {
		t.Errorf("cookies %v", c)
	}
	// A token that opens hosts doesn't get there, and says so.
	if w := visit(s, "GET", path(ApproverURL("boxes.example.com", "all")), ownPage, "", nil); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "token rejected") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	// Nor does the approving one open a host.
	r := httptest.NewRequest("GET", "https://web.b.boxes.example.com/", nil)
	r.Header.Set("Authorization", "Bearer yes")
	w = httptest.NewRecorder()
	if s.ServeHTTP(w, r); w.Code != http.StatusUnauthorized {
		t.Errorf("a host: %d", w.Code)
	}
}

// A proxy without Access has no page, and a broker without it refuses.
func TestNoAccess(t *testing.T) {
	s := approveServer(t, nil)
	if w := visit(s, "GET", requestsPath, ownPage, "yes", nil); w.Code != http.StatusBadGateway {
		t.Errorf("broker without Access: %d", w.Code)
	}
	s.Access = nil
	if w := visit(s, "GET", requestsPath, ownPage, "yes", nil); w.Code != 404 {
		t.Errorf("proxy without Access: %d", w.Code)
	}
}
