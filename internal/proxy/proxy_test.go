package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/link"
)

type dialFunc func(link.Port) (net.Conn, error)

// fakeSource is a link.Source in memory.
type fakeSource struct {
	state link.State
	err   error // of State
	asked int   // how often for the state
	dial  dialFunc
	pages func(who []auth.Identity) (net.Conn, error)
}

func (f *fakeSource) State(context.Context) (link.State, error) { f.asked++; return f.state, f.err }

func (f *fakeSource) Dial(_ context.Context, p link.Port) (net.Conn, error) { return f.dial(p) }

func (f *fakeSource) Pages(_ context.Context, who []auth.Identity) (net.Conn, error) {
	return f.pages(who)
}

func dialTo(srv *httptest.Server) dialFunc {
	return func(link.Port) (net.Conn, error) { return net.Dial("tcp", srv.Listener.Addr().String()) }
}

func isDown(link.Port) (net.Conn, error) { return nil, errors.New("down") }

func testPort(box, name string) link.Port {
	return link.Port{Tenant: "default", Box: box, Name: name, Number: 80}
}

// publicSite is site.b.
func publicSite() link.Port {
	p := testPort("b", "site")
	p.Public = true
	return p
}

func secret(tok string) string { return "cradle_" + tok }

func idOf(tok string) auth.Identity { return auth.Identity{ID: token.Identity(secret(tok))} }

// testServer has a source with the ports of two boxes, pi.b, web.b and web.c,
// and more. Its tokens are "tok" for pi.b, "box" for b, "cee" for c, "all" for
// the tenant, "old", which expired, for the tenant, and "yes" for approving.
func testServer(dial dialFunc, more ...link.Port) (*Server, *fakeSource) {
	src := &fakeSource{dial: dial}
	src.state.Ports = append(more, testPort("b", "pi"), testPort("b", "web"), testPort("c", "web"))
	for tok, g := range map[string]auth.Grant{
		"tok": {Box: "b", Port: "pi"},
		"box": {Box: "b"},
		"cee": {Box: "c"},
		"all": {Expires: time.Now().Add(time.Hour)},
		"old": {Expires: time.Now().Add(-time.Hour)},
		"yes": {Action: auth.Approve},
	} {
		id := idOf(tok).ID
		if g.Action == "" { // the source keeps the others to itself
			src.grant(id, g)
		}
		src.state.Tokens = append(src.state.Tokens, link.Token{ID: id, Expires: g.Expires})
	}
	return newServer("boxes.example.com", src), src
}

// grant adds a grant to open ports.
func (f *fakeSource) grant(to string, g auth.Grant) {
	g.To, g.Action, g.Endpoint, g.Tenant = to, auth.Open, "local", "default"
	f.state.Grants = append(f.state.Grants, g)
}

// newServer has the token method, and more.
func newServer(domain string, src *fakeSource, more ...auth.Method) *Server {
	sessions, err := auth.NewSessions(make([]byte, 32))
	if err != nil {
		panic(err)
	}
	c := NewCache(link.Site{Domain: domain}, src)
	c.setState(src.state, time.Now())
	return New(c, sessions, append([]auth.Method{token.New(c.Token)}, more...)...)
}

// session is the cookie of a browser that signed in on host with toks.
func session(s *Server, host string, toks ...string) *http.Cookie {
	var in []auth.SignedIn
	for _, tok := range toks {
		in = auth.Add(in, idOf(tok), time.Time{})
	}
	w := httptest.NewRecorder()
	s.sessions.Write(w, httptest.NewRequest("GET", "https://"+host+"/", nil), in)
	return w.Result().Cookies()[0]
}

func hasOurs(r *http.Request) bool {
	return slices.ContainsFunc(r.Cookies(), func(c *http.Cookie) bool { return strings.HasPrefix(c.Name, auth.CookiePrefix) })
}

// The bare root domain gets the splash page, and a certificate; anything
// else on it, and unknown hosts, stay 404.
func TestSplash(t *testing.T) {
	one, _ := testServer(isDown)
	s := Sites{one}
	for _, c := range []struct {
		host, path string
		code       int
	}{
		{"boxes.example.com", "/", 200},
		{"BOXES.example.com:443", "/", 200},
		{"boxes.example.com", "/x", 404},
		{"nope.boxes.example.com", "/", 404},
		{"example.com", "/", 404},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "http://"+c.host+c.path, nil))
		if w.Code != c.code {
			t.Errorf("%s%s: %d, want %d", c.host, c.path, w.Code, c.code)
		}
		if c.code == 200 && w.Body.String() != string(pages.Splash) {
			t.Errorf("%s: no splash", c.host)
		}
	}
	if err := s.HostPolicy(context.Background(), "boxes.example.com"); err != nil {
		t.Errorf("root domain refused: %v", err)
	}
	if err := s.HostPolicy(context.Background(), "nope.boxes.example.com"); err == nil {
		t.Error("unknown host allowed")
	}
}

// Handshakes for unknown names, or without one, end in unrecognized_name
// before any certificate is asked for.
func TestKnownNamesOnly(t *testing.T) {
	s, _ := testServer(isDown)
	cert := selfSigned(t)
	var asked []string
	get := Sites{s}.KnownNamesOnly(func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		asked = append(asked, hello.ServerName)
		return cert, nil
	})
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"boxes.example.com", true},
		{"web.b.boxes.example.com", true},
		{"nope.boxes.example.com", false},
		{"example.org", false},
		{"", false},
	} {
		client, server := net.Pipe()
		go tls.Server(server, &tls.Config{GetCertificate: get}).Handshake()
		err := tls.Client(client, &tls.Config{ServerName: c.name, InsecureSkipVerify: true}).Handshake()
		client.Close()
		server.Close()
		if c.ok && err != nil {
			t.Errorf("%q: %v", c.name, err)
		}
		var alert *net.OpError
		if !c.ok && (!errors.As(err, &alert) || alert.Op != "remote error" || alert.Err.Error() != "tls: unrecognized name") {
			t.Errorf("%q: %v, want unrecognized_name", c.name, err)
		}
	}
	if want := []string{"boxes.example.com", "web.b.boxes.example.com"}; !slices.Equal(asked, want) {
		t.Errorf("certificates asked for %q, want %q", asked, want)
	}
}

func selfSigned(t *testing.T) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// Requests that another host's page starts don't get to use the cookie,
// the box never sees the proxy's cookie, and a box's cookies stay on its
// own host.
func TestCrossHost(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasOurs(r) {
			t.Error("box got the proxy cookie")
		}
		w.Header().Set("Origin-Agent-Cluster", "?0")
		w.Header().Add("Set-Cookie", "s=1; Path=/; Domain=boxes.example.com; HttpOnly")
		w.Header().Add("Set-Cookie", "t=2; domain=.example.com; Domain =x.example.com")
	}))
	defer box.Close()
	s, _ := testServer(func(p link.Port) (net.Conn, error) {
		if p != testPort("b", "pi") {
			t.Errorf("dialed %+v", p)
		}
		return dialTo(box)(p)
	})

	for _, c := range []struct {
		name, method string
		hdr          map[string]string
		headerAuth   bool
		code         int
	}{
		{"own page", "POST", map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}, false, 200},
		{"typed in", "GET", map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false, 200},
		{"link from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false, 200},
		{"frame on a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, false, 403},
		{"fetch from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, false, 403},
		{"websocket from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Origin": "https://evil.boxes.example.com"}, false, 403},
		{"form post from a sibling", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate"}, false, 403},
		{"old browser, sibling origin", "POST", map[string]string{"Origin": "https://evil.boxes.example.com"}, false, 403},
		{"old browser, plain http origin", "POST", map[string]string{"Origin": "http://pi.b.boxes.example.com"}, false, 403},
		{"old browser, own origin", "POST", map[string]string{"Origin": "https://pi.b.boxes.example.com"}, false, 200},
		{"not a browser", "POST", nil, false, 200},
		{"basic auth from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("x:cradle_tok"))}, true, 403},
		{"bearer from anywhere", "POST", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://x.example"}, true, 200},
	} {
		r := httptest.NewRequest(c.method, "https://pi.b.boxes.example.com/ws", nil)
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		if c.headerAuth {
			if r.Header.Get("Authorization") == "" {
				r.Header.Set("Authorization", "Bearer cradle_tok")
			}
		} else {
			r.AddCookie(session(s, "pi.b.boxes.example.com", "tok"))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
		}
		if got := w.Header().Values("Origin-Agent-Cluster"); len(got) != 1 || got[0] != "?1" {
			t.Errorf("%s: Origin-Agent-Cluster %q", c.name, got)
		}
		if c.code != 200 {
			continue
		}
		want := []string{"s=1; Path=/; HttpOnly", "t=2"}
		if got := w.Header().Values("Set-Cookie"); !slices.Equal(got, want) {
			t.Errorf("%s: Set-Cookie %q, want %q", c.name, got, want)
		}
		if v := w.Header().Values("Vary"); !slices.Contains(v, "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest") {
			t.Errorf("%s: Vary %q", c.name, v)
		}
	}
}

// The token can come in our own headers, exe.dev's, Authorization or a session.
// The first that has one of ours decides. An Authorization that isn't ours
// reaches the box, and nothing of ours does.
func TestCredentials(t *testing.T) {
	var got http.Header
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header }))
	defer box.Close()
	s, _ := testServer(dialTo(box))
	basic := func(pw string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+pw)) }
	for _, c := range []struct {
		name     string
		hdr      map[string]string
		cookie   bool
		code     int
		wantAuth string // Authorization the box sees
	}{
		{"cradle header", map[string]string{"X-Cradle-Authorization": "Bearer cradle_tok", "Authorization": "Bearer app"}, false, 200, "Bearer app"},
		{"exe header", map[string]string{"X-Exedev-Authorization": "Bearer cradle_tok", "Authorization": "Bearer app"}, false, 200, "Bearer app"},
		{"cradle header, wrong, and cookie", map[string]string{"X-Cradle-Authorization": "Bearer nope"}, true, 401, ""},
		{"cradle header, and another box's token", map[string]string{"X-Cradle-Authorization": "Bearer cradle_tok", "Authorization": "Bearer cradle_cee"}, false, 200, ""},
		{"bearer", map[string]string{"Authorization": "Bearer cradle_tok"}, false, 200, ""},
		{"bearer, mixed case and spaced", map[string]string{"Authorization": "BeArEr   cradle_tok "}, false, 200, ""},
		{"basic", map[string]string{"Authorization": basic("cradle_tok")}, false, 200, ""},
		{"app bearer and cookie", map[string]string{"Authorization": "Bearer app"}, true, 200, "Bearer app"},
		{"app basic and cookie", map[string]string{"Authorization": basic("app")}, true, 200, basic("app")},
		{"app bearer and token", map[string]string{"Authorization": "Bearer app\nBearer cradle_tok"}, false, 200, "Bearer app"},
		{"token in another scheme, and cookie", map[string]string{"Authorization": "Token cradle_tok"}, true, 200, ""},
		{"token as basic username, and cookie", map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("cradle_tok:"))}, true, 200, ""},
		{"another box's token and cookie", map[string]string{"Authorization": "Bearer cradle_cee"}, true, 403, ""},
		{"another box's token as basic, and cookie", map[string]string{"Authorization": basic("cradle_cee")}, true, 403, ""},
		{"wrong token and cookie", map[string]string{"Authorization": "Bearer cradle_nope"}, true, 401, ""},
		{"expired token and cookie", map[string]string{"Authorization": "bearer cradle_old"}, true, 401, ""},
		{"app bearer alone", map[string]string{"Authorization": "Bearer app"}, false, 401, ""},
		{"cradle header from anywhere", map[string]string{"Sec-Fetch-Site": "cross-site", "X-Cradle-Authorization": "cradle_tok"}, false, 200, ""},
		{"app bearer, cookie, from elsewhere", map[string]string{"Sec-Fetch-Site": "cross-site", "Authorization": "Bearer app"}, true, 403, ""},
	} {
		got = nil
		r := httptest.NewRequest("GET", "https://pi.b.boxes.example.com/", nil)
		for k, v := range c.hdr {
			for _, v := range strings.Split(v, "\n") { // several headers
				r.Header.Add(k, v)
			}
		}
		if c.cookie {
			r.AddCookie(session(s, "pi.b.boxes.example.com", "tok"))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
			continue
		}
		if c.code != 200 {
			continue
		}
		if a := strings.Join(got.Values("Authorization"), ", "); a != c.wantAuth {
			t.Errorf("%s: box got Authorization %q, want %q", c.name, a, c.wantAuth)
		}
		if got.Get("X-Cradle-Authorization")+got.Get("X-Exedev-Authorization")+got.Get("Cookie") != "" {
			t.Errorf("%s: box got %v", c.name, got)
		}
	}
}

// The proxy asks its source about a host that it doesn't know, but not for
// every such request.
func TestMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, src := testServer(isDown)
		const host = "new.b.boxes.example.com"
		for range 3 {
			if _, ok := s.port(host); ok {
				t.Error("it isn't exposed yet")
			}
		}
		if src.asked != 1 {
			t.Errorf("asked %d times", src.asked)
		}
		src.state.Ports = append(src.state.Ports, testPort("b", "new"))
		time.Sleep(2 * time.Second)
		if _, ok := s.port(host); !ok || src.asked != 2 {
			t.Errorf("exposed: %v, asked %d times", ok, src.asked)
		}
	})
}

// Hosts, tokens and grants that the source hasn't confirmed for a while don't work,
// even if it can't be reached to say otherwise.
func TestStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, src := testServer(isDown)
		src.err = errors.New("the relay isn't connected")
		time.Sleep(staleAfter)
		served := func() [3]bool {
			_, port := s.port("web.b.boxes.example.com")
			_, tok := s.Token(idOf("tok").ID)
			return [3]bool{port, tok, s.opens([]auth.Identity{idOf("tok")}, testPort("b", "pi"))}
		}
		if got := served(); got != [3]bool{true, true, true} {
			t.Errorf("not served although it is fresh: %v", got)
		}
		time.Sleep(time.Second)
		if got := served(); got != [3]bool{} {
			t.Errorf("served although it is stale: %v", got)
		}
	})
}

// Each site has its own boxes and tokens.
func TestSites(t *testing.T) {
	box := func(answer string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, answer) }))
		t.Cleanup(srv.Close)
		return srv
	}
	site := func(domain, tok string) *Server {
		src := &fakeSource{dial: dialTo(box(domain)), state: link.State{
			Ports:  []link.Port{testPort("b", "web")},
			Tokens: []link.Token{{ID: idOf(tok).ID}},
		}}
		src.grant(idOf(tok).ID, auth.Grant{})
		return newServer(domain, src)
	}
	ss := Sites{site("one.test", "tok1"), site("two.test", "tok2")}
	for _, c := range []struct {
		domain, tok string
		code        int
	}{
		{"one.test", "tok1", 200}, {"one.test", "tok2", 401},
		{"two.test", "tok1", 401}, {"two.test", "tok2", 200},
		{"three.test", "tok1", 404},
	} {
		r := httptest.NewRequest("GET", "https://web.b."+c.domain+"/", nil)
		r.Header.Set("Authorization", "Bearer "+secret(c.tok))
		w := httptest.NewRecorder()
		ss.ServeHTTP(w, r)
		if w.Code != c.code || c.code == 200 && w.Body.String() != c.domain {
			t.Errorf("%s with %s: %d %q", c.domain, c.tok, w.Code, w.Body)
		}
	}
}

// A box that doesn't answer gets the unavailable page in a browser, and
// plain text otherwise.
func TestUnavailablePage(t *testing.T) {
	s, _ := testServer(isDown)
	for _, c := range []struct {
		method, dest string
		page, retry  bool
	}{{"GET", "document", true, true}, {"POST", "document", true, false}, {"GET", "empty", false, false}} {
		r := httptest.NewRequest(c.method, "https://pi.b.boxes.example.com/", nil)
		r.Header.Set("Authorization", "Bearer cradle_tok")
		r.Header.Set("Sec-Fetch-Dest", c.dest)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != 502 || strings.Contains(body, ">Bad Gateway<") != c.page || strings.Contains(body, `http-equiv="refresh"`) != c.retry {
			t.Errorf("%s %s: %d\n%s", c.method, c.dest, w.Code, body)
		}
	}
}

// A request with a token outlasts the server's read and write timeouts,
// as a long poll does.
func TestNoTimeoutWithToken(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "done")
	}))
	defer box.Close()
	s, _ := testServer(dialTo(box))
	front := httptest.NewUnstartedServer(s)
	front.Config.ReadTimeout = 100 * time.Millisecond
	front.Config.WriteTimeout = 100 * time.Millisecond
	front.Start()
	defer front.Close()

	r, _ := http.NewRequest("GET", front.URL, nil)
	r.Host = "pi.b.boxes.example.com"
	r.Header.Set("Authorization", "Bearer cradle_tok")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "done" {
		t.Errorf("got %q, %v", body, err)
	}
}

// A public host lets anyone in, from anywhere, the login path included,
// and hands the box its own Authorization header. Our tokens and cookie
// never reach it, and the server's timeouts stay.
func TestPublic(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasOurs(r) {
			t.Error("box got the proxy cookie")
		}
		if r.URL.Path == "/slow" {
			time.Sleep(300 * time.Millisecond)
		}
		io.WriteString(w, r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	defer box.Close()
	s, _ := testServer(dialTo(box), publicSite())
	for path, hdr := range map[string]map[string]string{
		"/":             nil,
		"/api":          {"Authorization": "Bearer box-own", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"},
		"/ours":         {"Authorization": "Bearer cradle_all"},
		"/with-cookie/": {"Cookie": session(s, "site.b.boxes.example.com", "all").String()},
	} {
		r := httptest.NewRequest("GET", "https://site.b.boxes.example.com"+path, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		want := path + " " + hdr["Authorization"]
		if path == "/ours" {
			want = path + " "
		}
		if w.Code != 200 || w.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", path, w.Code, w.Body, want)
		}
	}

	// /__cradle/ is the proxy's even on a public host: an old login link's
	// token never reaches the box.
	for _, path := range []string{link.LoginPath + "?token=cradle_all", "/__cradle/other"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "https://site.b.boxes.example.com"+path, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %q", path, w.Code, w.Body)
		}
	}

	front := httptest.NewUnstartedServer(s)
	front.Config.WriteTimeout = 100 * time.Millisecond
	front.Start()
	defer front.Close()
	r, _ := http.NewRequest("GET", front.URL+"/slow", nil)
	r.Host = "site.b.boxes.example.com"
	r.Header.Set("Authorization", "Bearer cradle_all")
	if resp, err := http.DefaultClient.Do(r); err == nil {
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil {
			t.Errorf("outlasted the write timeout: %d %q", resp.StatusCode, body)
		}
	}
}

// A token opens what its grants cover, while it lives.
func TestGrants(t *testing.T) {
	s, _ := testServer(isDown)
	for tok, want := range map[string][3]int{ // 502 got through to the box, which is down
		"tok": {502, 403, 403},
		"box": {502, 502, 403},
		"all": {502, 502, 502},
		"old": {401, 401, 401},
		"yes": {403, 403, 403},
		"":    {401, 401, 401},
	} {
		for i, h := range []string{"pi.b", "web.b", "web.c"} {
			r := httptest.NewRequest("GET", "https://"+h+".boxes.example.com/", nil)
			if tok != "" {
				r.Header.Set("Authorization", "Bearer "+secret(tok))
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != want[i] {
				t.Errorf("%q on %s: %d, want %d", tok, h, w.Code, want[i])
			}
		}
	}
}

// Without login methods, only public ports are served.
func TestNoMethods(t *testing.T) {
	box := httptest.NewServer(http.NotFoundHandler())
	defer box.Close()
	with, src := testServer(dialTo(box), publicSite())
	s := New(with.Cache, with.sessions)
	src.grant("oidc:alice", auth.Grant{})
	for host, want := range map[string]int{"site.b": 404, "pi.b": 401} {
		r := httptest.NewRequest("GET", "https://"+host+".boxes.example.com/", nil)
		r.Header.Set("Authorization", "Bearer cradle_all")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d, want %d", host, w.Code, want)
		}
	}
}

// On another port than 443, every redirect of a login keeps the port.
func TestLoginPort(t *testing.T) {
	s, _ := testServer(isDown, publicSite())
	s.HTTPSPort = 8443
	for u, want := range map[string]string{
		"https://pi.b.boxes.example.com:8443/x": "https://boxes.example.com:8443" + link.LoginPath,
		"https://boxes.example.com:8443" + link.LoginPath + "/token/?token=cradle_box&to=pi.b.boxes.example.com&next=/x": "https://pi.b.boxes.example.com:8443" + link.LoginPath,
		"https://boxes.example.com:8443" + link.LoginPath + "?to=site.b.boxes.example.com&next=/x":                       "https://site.b.boxes.example.com:8443/x",
	} {
		r := httptest.NewRequest("GET", u, nil)
		r.Header.Set("Accept", "text/html")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		got, _, _ := strings.Cut(w.Header().Get("Location"), "?")
		if w.Code != http.StatusSeeOther || got != want {
			t.Errorf("%s: %d to %q, want %s", u, w.Code, got, want)
		}
	}
}

// Non-clean paths that resolve under /__cradle/ are handled by the proxy and
// never reach a box, while normal paths (including trailing slashes and %2F)
// are forwarded untouched.
func TestNonCleanOwnPrefix(t *testing.T) {
	var hit bool
	var gotURI string
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		gotURI = r.RequestURI
	}))
	defer box.Close()

	s, _ := testServer(dialTo(box), publicSite())

	for _, c := range []struct {
		path    string
		isLogin bool
	}{
		{"//__cradle/login", true},
		{"/./__cradle/login", true},
		{"/a/../__cradle/login", true},
		{"/a/b/../../__cradle/login", true},
		{"/%2e/__cradle/login", true},
		{"/a/%2e%2e/__cradle/login", true},
		{"/a/..%2f__cradle/login", true},
		{"/%2f__cradle/login", true},
		{"/a%2fb/../__cradle/login", false},
		{"//__cradle/other", false},
		{"/./__cradle/other", false},
		{"/a/../__cradle/other", false},
		{"//__cradle/", false},
		{"/./__cradle/", false},
		{"/a/../__cradle/", false},
		{"/__cradle", false},
	} {
		hit = false
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "https://site.b.boxes.example.com"+c.path+"?token=cradle_all", nil))
		if hit || w.Code != http.StatusNotFound {
			t.Errorf("public %s: hit=%v code=%d, want hit=false code=404", c.path, hit, w.Code)
		}

		hit = false
		r := httptest.NewRequest("GET", "https://pi.b.boxes.example.com"+c.path, nil)
		r.Header.Set("Authorization", "Bearer cradle_tok")
		w = httptest.NewRecorder()
		s.ServeHTTP(w, r)
		wantCode := http.StatusNotFound
		if c.isLogin {
			wantCode = http.StatusSeeOther
		}
		if hit || w.Code != wantCode {
			t.Errorf("private %s: hit=%v code=%d, want hit=false code=%d", c.path, hit, w.Code, wantCode)
		}

		if c.isLogin {
			w = httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest("GET", "https://boxes.example.com"+c.path+"/token/?token=cradle_all", nil))
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
				t.Errorf("root %s: code=%d loc=%q", c.path, w.Code, w.Header().Get("Location"))
			}
		}
	}

	// Normal paths still pass through untouched.
	for _, p := range []string{"/", "/dir/", "/items/foo%2Fbar", "/api/__cradle/login"} {
		hit, gotURI = false, ""
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "https://site.b.boxes.example.com"+p, nil))
		if !hit || w.Code != http.StatusOK || gotURI != p {
			t.Errorf("normal %s: hit=%v code=%d uri=%q", p, hit, w.Code, gotURI)
		}
	}
}
