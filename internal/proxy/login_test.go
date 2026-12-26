package proxy

import (
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

const root = "https://boxes.example.com"

// browser follows redirects, and keeps the cookies of each host.
type browser struct {
	t *testing.T
	http.Client
}

// internet answers for hosts, and rest for all others.
type internet struct {
	hosts map[string]http.Handler
	rest  http.Handler
}

func (n internet) RoundTrip(r *http.Request) (*http.Response, error) {
	h := n.hosts[r.URL.Host]
	if h == nil {
		h = n.rest
	}
	in := httptest.NewRequest(r.Method, r.URL.String(), r.Body)
	in.Header = r.Header.Clone()
	in.Header.Set("Sec-Fetch-Mode", "navigate")
	in.Header.Set("Sec-Fetch-Dest", "document")
	in.Header.Set("Sec-Fetch-Site", "same-site")
	if r.Method == "POST" {
		in.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, in)
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

func newBrowser(t *testing.T, n internet) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t, http.Client{Transport: n, Jar: jar}}
}

// page is where a browser ends up.
type page struct {
	url  *url.URL
	code int
	body string
}

func (b *browser) end(resp *http.Response, err error) page {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return page{resp.Request.URL, resp.StatusCode, string(body)}
}

func (b *browser) open(u string) page { b.t.Helper(); return b.end(b.Get(u)) }

var loginLink = regexp.MustCompile(`(?:action|href)="([^"]*/__cradle/login/(\w+)/[^"]*)"`)

// submit fills in the token on the login page p.
func (b *browser) submit(p page, tok string) page {
	b.t.Helper()
	return b.end(b.PostForm(p.link(b.t, "token"), url.Values{"token": {tok}}))
}

// link is where the login page leads for method.
func (p page) link(t *testing.T, method string) string {
	t.Helper()
	for _, m := range loginLink.FindAllStringSubmatch(p.body, -1) {
		if m[2] == method {
			return html.UnescapeString(m[1])
		}
	}
	t.Fatalf("%s: %d without a login by %s\n%s", p.url, p.code, method, p.body)
	return ""
}

func (p page) isLogin(problem string) bool {
	return p.url.Host == "boxes.example.com" && p.code == 401 && strings.Contains(p.body, "Establish neural link") &&
		strings.Contains(p.body, "No access") == (problem != "") && strings.Contains(p.body, problem)
}

func echoBox(t *testing.T) dialFunc {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Host+r.RequestURI) }))
	t.Cleanup(srv.Close)
	return dialTo(srv)
}

// Browsers sign in on the root domain, and from there on each host.
func TestLogin(t *testing.T) {
	s, _ := testServer(echoBox(t), publicSite())
	b := newBrowser(t, internet{rest: s})
	const pi, web, other = "pi.b.boxes.example.com", "web.b.boxes.example.com", "web.c.boxes.example.com"

	p := b.open("https://" + pi + "/x?y=1")
	if !p.isLogin("") {
		t.Fatalf("not signed in: %d at %s", p.code, p.url)
	}
	for _, tok := range []string{"nope", secret("old"), ""} {
		if p := b.submit(p, tok); !p.isLogin("Login failed: unknown or expired token.") {
			t.Errorf("%q: %d %s", tok, p.code, p.url)
		}
	}
	if p := b.submit(p, " "+secret("box")+"\n"); p.code != 200 || p.body != pi+"/x?y=1" {
		t.Fatalf("signed in: %d %s", p.code, p.body)
	}
	if p := b.open("https://" + web + "/z"); p.body != web+"/z" {
		t.Errorf("the next host: %d %s", p.code, p.body)
	}

	// Another login adds to the first.
	p = b.open("https://" + other + "/")
	if !p.isLogin(notAllowed) {
		t.Fatalf("a host that it has no grant for: %d %s", p.code, p.url)
	}
	if p := b.submit(p, secret("tok")); !p.isLogin(notAllowed) {
		t.Errorf("with a token for another host: %d %s", p.code, p.url)
	}
	if p := b.submit(p, secret("cee")); p.body != other+"/" {
		t.Errorf("with the right one: %d %s", p.code, p.body)
	}
	if p := b.open("https://" + web + "/z"); p.body != web+"/z" {
		t.Errorf("back at the first: %d %s", p.code, p.body)
	}

	// Login links.
	b = newBrowser(t, internet{rest: s})
	if p := b.open(root + "/__cradle/login/token/?token=cradle_all&to=" + pi + "&next=/a"); p.body != pi+"/a" {
		t.Errorf("a link for a host: %d %s", p.code, p.body)
	}
	if p := b.open(root + "/__cradle/login/token/?token=cradle_all"); p.url.String() != root+"/" || p.code != 200 {
		t.Errorf("a link without: %d %s", p.code, p.url)
	}
	if p := b.open(root + "/__cradle/login?to=site.b.boxes.example.com&next=/x%3Fy"); p.body != "site.b.boxes.example.com/x?y" {
		t.Errorf("to a public host: %d %s", p.code, p.body)
	}
	for _, path := range []string{"?to=nope.boxes.example.com", "/nope/", "/token/?token=cradle_all&to=example.org"} {
		if p := b.open(root + "/__cradle/login" + path); p.code != 404 {
			t.Errorf("%s: %d %s", path, p.code, p.url)
		}
	}
	// Next stays on the host.
	for next, want := range map[string]string{
		"/a?b=1": "/a?b=1", "//evil.example": "/", "/\\evil.example": "/", "/\t/evil.example": "/",
		"https://evil.example/": "/", link.LoginPath + "/token/?token=x": "/", "": "/",
		link.LoginPath + "?x=/../../..": "/", link.LoginPath + "#/../..": "/", "/a?b=/.." + link.LoginPath: "/a?b=/.." + link.LoginPath,
	} {
		if p := b.open(root + "/__cradle/login?" + url.Values{"to": {pi}, "next": {next}}.Encode()); p.body != pi+want {
			t.Errorf("next %q: to %s, want %q", next, p.url, want)
		}
	}
}

// get is one request of a browser, without what follows.
func get(s http.Handler, method, u, site, dest string, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, u, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", site)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Sec-Fetch-Dest", dest)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// Only pages that a browser opens get the login page.
func TestLoginForScripts(t *testing.T) {
	s, _ := testServer(isDown)
	w := get(s, "GET", "https://pi.b.boxes.example.com/api", "same-origin", "empty", "")
	if w.Code != 401 || strings.Contains(w.Body.String(), "<html") || w.Header().Get("WWW-Authenticate") != `Bearer realm="cradle"` {
		t.Errorf("%d %q", w.Code, w.Body)
	}
	w = get(s, "GET", root+link.LoginPath, "none", "document", "")
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || !strings.Contains(w.Body.String(), "url(data:font/woff2;base64,") {
		t.Errorf("login page CSP %q, or no font", w.Header().Get("Content-Security-Policy"))
	}
}

// Other pages can't sign a browser in with a form, or inside a frame.
func TestLoginFromElsewhere(t *testing.T) {
	s, _ := testServer(isDown)
	const login = root + link.LoginPath + "/token/"
	for name, w := range map[string]*httptest.ResponseRecorder{
		"form on a sibling":  get(s, "POST", login, "same-site", "document", "token=cradle_tok"),
		"form of no browser": get(s, "POST", login, "", "", "token=cradle_tok"),
		"link in a frame":    get(s, "GET", login+"?token=cradle_all", "same-site", "iframe", ""),
		"page in a frame":    get(s, "GET", root+link.LoginPath, "same-site", "iframe", ""),
	} {
		if w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	// A form that can't be read signs nobody in, even with a token in it.
	if w := get(s, "POST", login, "same-origin", "document", "token=cradle_tok&x=%zz"); w.Code != 401 {
		t.Errorf("malformed form: %d", w.Code)
	}
}

// A ticket works once, on its host.
func TestTicket(t *testing.T) {
	s, _ := testServer(isDown)
	const pi = "https://pi.b.boxes.example.com"
	hop := func() string {
		t.Helper()
		w := get(s, "GET", root+link.LoginPath+"?to=pi.b.boxes.example.com&next=/x", "same-site", "document", "", session(s, "boxes.example.com", "all"))
		path, ok := strings.CutPrefix(w.Header().Get("Location"), pi)
		if !ok {
			t.Fatalf("%d to %q", w.Code, w.Header().Get("Location"))
		}
		return path
	}
	enters := func(u, dest string) bool {
		w := get(s, "GET", u, "same-site", dest, "")
		return w.Header().Get("Location") == "/x" && len(w.Result().Cookies()) == 1
	}
	if enters("https://web.b.boxes.example.com"+hop(), "document") {
		t.Error("it worked on another host")
	}
	if enters(pi+hop(), "iframe") {
		t.Error("it worked in a frame")
	}
	if path := hop(); !enters(pi+path, "document") || enters(pi+path, "document") {
		t.Error("it didn't work once")
	}
}

// A session is for one hostname, and ends.
func TestSession(t *testing.T) {
	const pi, web = "pi.b.boxes.example.com", "web.b.boxes.example.com"
	s, src := testServer(isDown)
	two := newServer("two.test", src)
	ended := httptest.NewRecorder()
	s.sessions.Write(ended, httptest.NewRequest("GET", "https://"+pi+"/", nil), auth.Add(nil, idOf("all"), time.Now().Add(-time.Second)))
	for name, c := range map[string]struct {
		s      *Server
		host   string
		cookie *http.Cookie
		code   int
	}{
		"its host":      {s, pi, session(s, pi, "all"), 502},
		"another host":  {s, web, session(s, pi, "all"), 303},
		"the root's":    {s, pi, session(s, "boxes.example.com", "all"), 303},
		"another site":  {two, "pi.b.two.test", session(s, pi, "all"), 303},
		"ended":         {s, pi, ended.Result().Cookies()[0], 303},
		"not ours":      {s, pi, &http.Cookie{Name: "__Host-cradle_session", Value: "x"}, 303},
		"expired token": {s, pi, session(s, pi, "old"), 303},
	} {
		w := get(c.s, "GET", "https://"+c.host+"/", "none", "document", "", c.cookie)
		if w.Code != c.code || w.Code == 303 && !strings.Contains(w.Header().Get("Location"), link.LoginPath+"?") {
			t.Errorf("%s: %d to %q, want %d", name, w.Code, w.Header().Get("Location"), c.code)
		}
	}
	if w := get(s, "GET", "https://"+web+"/", "same-origin", "empty", "", session(s, web, "tok")); w.Code != 403 {
		t.Errorf("a script without a grant: %d", w.Code)
	}
}

// fakeOIDC signs browsers in at another server.
type fakeOIDC struct{ provider string }

func (fakeOIDC) Name() string                            { return "fake" }
func (fakeOIDC) Label() string                           { return "Sign in with Fake" }
func (fakeOIDC) Field() string                           { return "" }
func (fakeOIDC) Authenticate(*http.Request) *auth.Result { return nil }
func (fakeOIDC) Strip(http.Header)                       {}

func (f fakeOIDC) ServeLogin(w http.ResponseWriter, r *http.Request, done func(auth.Identity, time.Time)) error {
	const callback = link.LoginPath + "/fake/callback"
	if r.URL.Path != callback {
		auth.SetCookie(w, auth.CookiePrefix+"fake", "state1", time.Minute)
		http.Redirect(w, r, f.provider+"?"+url.Values{"back": {"https://" + r.Host + callback}, "state": {"state1"}}.Encode(), http.StatusSeeOther)
		return nil
	}
	if c, err := r.Cookie(auth.CookiePrefix + "fake"); err != nil || c.Value != r.FormValue("state") {
		return errors.New("wrong state")
	}
	done(auth.Identity{ID: "fake:" + r.FormValue("who"), Groups: []string{"fake-group:dev"}}, time.Now().Add(time.Hour))
	return nil
}

// A method can send the browser to another server and back. The proxy knows
// nothing about it.
func TestRedirectingLogin(t *testing.T) {
	state := "other" // than the one it gets
	provider := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if state == "" {
			state = r.FormValue("state")
		}
		http.Redirect(w, r, r.FormValue("back")+"?"+url.Values{"who": {"alice"}, "state": {state}}.Encode(), http.StatusSeeOther)
	})
	_, src := testServer(echoBox(t))
	src.grant("fake:alice", auth.Grant{Box: "c"})
	src.grant("fake-group:dev", auth.Grant{Box: "b", Port: "pi"})
	s := newServer("boxes.example.com", src, fakeOIDC{"https://login.example/auth"})
	b := newBrowser(t, internet{map[string]http.Handler{"login.example": provider}, s})

	const pi, other = "pi.b.boxes.example.com", "web.c.boxes.example.com"
	p := b.open("https://" + pi + "/x?y=1")
	p.link(t, "token") // offered as well
	if p = b.open(p.link(t, "fake")); !p.isLogin("Login failed: wrong state.") {
		t.Errorf("a failed login: %d at %s", p.code, p.url)
	}
	state = ""
	if p := b.open(p.link(t, "fake")); p.body != pi+"/x?y=1" {
		t.Errorf("%d at %s", p.code, p.url)
	}
	if p := b.open("https://" + other + "/z"); p.body != other+"/z" {
		t.Errorf("the next host: %d at %s", p.code, p.url)
	}
	if p := b.open("https://web.b.boxes.example.com/"); !p.isLogin(notAllowed) {
		t.Errorf("without a grant: %d at %s", p.code, p.url)
	}
}
