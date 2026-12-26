package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/mcp"
	"github.com/makethisright/cradle/internal/panel"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/server"
	"github.com/makethisright/cradle/internal/state"
)

// fakeRuntime runs every box. They have one socket, for the MCP server.
type fakeRuntime struct {
	driver.Runtime
	socket string
}

func (fakeRuntime) Running(*driver.Machine) bool { return true }

func (r fakeRuntime) Listen(*driver.Machine, uint32) (net.Listener, error) {
	return net.Listen("unix", r.socket)
}

func (fakeRuntime) WriteFile(*driver.Machine, string, os.FileMode, os.FileMode, []byte) error {
	return nil
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// An agent requests a name from its box. A person follows an approver token's
// login link, opens the link that the agent got, and approves, all through the
// proxy. Only another token opens the admin panel.
func TestApproveInBrowser(t *testing.T) {
	dir := must(os.MkdirTemp("", "cradle")) // t.TempDir can be too long for a socket
	t.Cleanup(func() { os.RemoveAll(dir) })
	site := link.Site{Domain: "x.test"}

	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run"), Runtime: fakeRuntime{socket: filepath.Join(dir, "mcp")}}
	objs := &objects.Objects{
		State: must(state.Open(filepath.Join(dir, "state.db"))), Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"),
		Cradle: "/bin/cradle", Systemctl: func(...string) error { return nil },
		States: func(...string) ([]string, error) { return nil, nil },
	}
	bx, fw := &boxes.Boxes{Objects: objs, Run: rn}, &firewall.Firewall{Objects: objs}
	px := must(proxyplugin.New(proxyplugin.Options{
		Endpoints: []proxyplugin.Endpoint{{Name: "local", Site: site}}, Pages: "local", Homes: map[string]string{api.Approve: mcp.RequestsPath, api.Admin: panel.Path},
	}, objs, fw, bx, must(grants.Open(filepath.Join(dir, "tokens.db")))))
	requests := mcp.New(must(mcp.OpenStore(filepath.Join(dir, "requests.db"))), objs, fw, bx, px)
	must(objs.Apply(core.Change{Put: []conf.Object{
		{Kind: conf.KindNetwork, Name: "dev", Settings: []conf.Setting{{Key: "Route", Value: "known.com service:direct"}}},
		{Kind: conf.KindBox, Name: "a", Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}},
	}}))
	routes := func() []string {
		var out []string
		for _, r := range must(objs.Load()).Config.Networks["dev"].Routes {
			out = append(out, r.Name)
		}
		return out
	}
	daemonAPI, pages := (&server.Server{Objects: objs, Boxes: bx, Run: rn, Plugins: []core.Plugin{px, requests, panel.New(objs, fw, objs, bx, px, nil, nil)}}).Handlers()
	go requests.Run(t.Context())
	ln := must(net.Listen("unix", filepath.Join(dir, "link")))
	t.Cleanup(func() { ln.Close() })
	go link.Serve(ln, px.Sources(pages)["local"])

	// The agent.
	var c net.Conn
	for start := time.Now(); c == nil; time.Sleep(10 * time.Millisecond) {
		var err error
		if c, err = net.Dial("unix", filepath.Join(dir, "mcp")); err != nil && time.Since(start) > 10*time.Second {
			t.Fatal(err)
		}
	}
	agent := must(sdk.NewClient(&sdk.Implementation{Name: "test"}, nil).Connect(t.Context(), &sdk.IOTransport{Reader: c, Writer: c}, nil))
	t.Cleanup(func() { agent.Close() })
	var request struct {
		ID          int64
		Status, URL string
		By          string `json:"decided_by"`
	}
	call := func(tool string, args map[string]any) {
		t.Helper()
		res := must(agent.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args}))
		if err := json.Unmarshal(must(json.Marshal(res.StructuredContent)), &request); err != nil || res.IsError {
			t.Fatalf("%s: %+v, %v", tool, res.Content, err)
		}
	}
	call("request_access", map[string]any{"names": []string{"new.com"}, "reason": "tests"})
	if request.Status != api.Pending || request.URL != "https://x.test/__cradle/requests/1" {
		t.Fatalf("%+v", request)
	}

	// The person.
	login := func(action string) string {
		t.Helper()
		var tok api.Token
		w := httptest.NewRecorder()
		body := must(json.Marshal(api.NewToken{Allow: api.Allow{Tenant: conf.DefaultTenant, Action: action}}))
		daemonAPI.ServeHTTP(w, httptest.NewRequest("POST", "/v1/tokens", strings.NewReader(string(body))))
		if err := json.Unmarshal(w.Body.Bytes(), &tok); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return tok.Login
	}
	approver, admin := login(api.Approve), login(api.Admin)
	cache := proxy.NewCache(site, link.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", ln.Addr().String())
	}))
	srv := proxy.New(cache, must(auth.NewSessions(make([]byte, 32))), token.New(cache.Token))
	var cookies []*http.Cookie
	from := "same-origin"
	open := func(method, link, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, link, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", from)
		req.Header.Set("Sec-Fetch-Dest", "document")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	w := open("GET", approver, "")
	cookies = w.Result().Cookies()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != mcp.RequestsPath {
		t.Fatalf("login: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := open("GET", request.URL, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "new.com") {
		t.Fatalf("page: %d %s", w.Code, w.Body)
	}
	if w := open("POST", request.URL, "do=approve&id=1"); w.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	call("check_request", map[string]any{"id": request.ID})
	if got := routes(); request.Status != api.Approved || request.By != "token:1" || !slices.Equal(got, []string{"known.com", "new.com"}) {
		t.Errorf("%+v, routes %q", request, got)
	}
	if w := open("POST", request.URL, "do=revoke&network=dev&service=direct&name=new.com"); w.Code != http.StatusSeeOther || len(routes()) != 1 {
		t.Errorf("revoke: %d %s", w.Code, w.Body)
	}

	const page = "https://x.test" + panel.Path
	if w := open("GET", page+"/graph", ""); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
		t.Errorf("the approver sees the panel: %d %s", w.Code, w.Body)
	}
	cookies = nil
	w = open("GET", admin, "")
	cookies = w.Result().Cookies()
	if to := w.Header().Get("Location"); to != panel.Path || open("GET", page, "").Code != 200 || open("GET", page+"/graph", "").Code != 200 {
		t.Errorf("the admin gets to %q", to)
	}
	const change = `{"from":"network:dev","changes":[{"name":"panel.com","to":"direct"}]}`
	from = "same-site" // a box's page
	if w := open("POST", page+"/routes", change); w.Code != http.StatusForbidden || len(routes()) != 1 {
		t.Errorf("a box's page changes routes: %d %s", w.Code, w.Body)
	}
	from = "same-origin"
	if w := open("POST", page+"/routes", change); w.Code != 200 || !slices.Contains(routes(), "panel.com") {
		t.Errorf("the admin adds a route: %d %s", w.Code, w.Body)
	}
	if w := open("GET", "https://x.test"+mcp.RequestsPath, ""); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
		t.Errorf("the admin sees the requests: %d %s", w.Code, w.Body)
	}
}
