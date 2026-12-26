package proxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

const testPage = "/__cradle/requests"

// pagesServer is a testServer whose source has pages, which "yes" may see. They
// answer with the method, the path and the form, and record who asked.
func pagesServer(t *testing.T) (*Server, *fakeSource, *[]auth.Identity) {
	t.Helper()
	var asked []auth.Identity
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasOurs(r) || r.Host != "boxes.example.com" {
			t.Errorf("the pages got the proxy's cookie, or host %s", r.Host)
		}
		if !slices.ContainsFunc(asked, func(id auth.Identity) bool { return id.ID == idOf("yes").ID }) {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		r.ParseForm()
		io.WriteString(w, r.Method+" "+r.URL.Path+" "+r.PostForm.Encode())
	}))
	t.Cleanup(backend.Close)
	s, src := testServer(isDown)
	src.state.Pages = true
	src.pages = func(who []auth.Identity) (net.Conn, error) {
		asked = who
		return net.Dial("tcp", backend.Listener.Addr().String())
	}
	s.setState(src.state, s.fresh)
	return s, src, &asked
}

var ownPage = map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}

func visit(s *Server, method, path string, hdr map[string]string, toks []string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://boxes.example.com"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if len(toks) > 0 {
		r.AddCookie(session(s, "boxes.example.com", toks...))
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestPages(t *testing.T) {
	s, _, asked := pagesServer(t)
	form := url.Values{"do": {"approve"}}

	// The source gets the identities that the browser signed in with.
	if w := visit(s, "GET", testPage+"/7", ownPage, []string{"yes", "all"}, nil); w.Code != 200 || w.Body.String() != "GET /__cradle/requests/7 " {
		t.Errorf("%d %q", w.Code, w.Body)
	}
	if want := []auth.Identity{idOf("all"), idOf("yes")}; !reflect.DeepEqual(*asked, want) {
		t.Errorf("asked as %v, want %v", *asked, want)
	}
	if w := visit(s, "POST", testPage, ownPage, []string{"yes"}, form); w.Code != 200 || w.Body.String() != "POST /__cradle/requests do=approve" {
		t.Errorf("%d %q", w.Code, w.Body)
	}

	// Without a session, a browser gets to the login.
	w := visit(s, "GET", testPage+"/7", ownPage, nil, nil)
	u, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusSeeOther || u.Path != "/__cradle/login" || u.Query().Get("next") != testPage+"/7" {
		t.Errorf("%d to %s", w.Code, u)
	}
	if w := visit(s, "POST", testPage, ownPage, nil, form); w.Code != http.StatusUnauthorized {
		t.Errorf("POST got %d", w.Code)
	}
	// One that the source refuses can sign in again, and goes on to the page.
	b := newBrowser(t, internet{rest: s})
	p := b.open(root + link.LoginPath + "/token/?token=cradle_all&next=" + testPage)
	if !p.isLogin(notAllowed) {
		t.Fatalf("%d at %s", p.code, p.url)
	}
	if p := b.submit(p, secret("yes")); p.code != 200 || p.url.Path != testPage {
		t.Errorf("%d at %s", p.code, p.url)
	}
	if w := visit(s, "POST", testPage, ownPage, []string{"all"}, form); w.Code != http.StatusForbidden {
		t.Errorf("POST got %d", w.Code)
	}

	// A token in a header works too, and a wrong one is refused.
	for auth, want := range map[string]int{"Bearer cradle_yes": 200, "Bearer cradle_all": 403, "Bearer cradle_nope": 401} {
		if w := visit(s, "GET", testPage, map[string]string{"Authorization": auth, "Sec-Fetch-Dest": "document"}, []string{"yes"}, nil); w.Code != want {
			t.Errorf("%s: %d, want %d", auth, w.Code, want)
		}
	}
}

// Nothing gets to the pages from a box's page, or a page anywhere else.
func TestPagesFromElsewhere(t *testing.T) {
	s, src, _ := pagesServer(t)
	src.pages = func([]auth.Identity) (net.Conn, error) {
		t.Error("asked the source")
		return nil, errors.New("no")
	}
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "same-site"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Origin": "https://web.b.boxes.example.com"},
		{"Origin": "null"},
		{},
	} {
		if w := visit(s, "POST", testPage+"/7", hdr, []string{"yes"}, nil); w.Code != http.StatusForbidden {
			t.Errorf("%v: %d", hdr, w.Code)
		}
	}
}

func TestNoPages(t *testing.T) {
	s, src, _ := pagesServer(t)
	src.pages = func([]auth.Identity) (net.Conn, error) { return nil, errors.New("down") }
	if w := visit(s, "GET", testPage, ownPage, []string{"yes"}, nil); w.Code != http.StatusBadGateway {
		t.Errorf("the source is down: %d", w.Code)
	}
	src.state.Pages = false
	s.setState(src.state, s.fresh)
	if w := visit(s, "GET", testPage, ownPage, []string{"yes"}, nil); w.Code != 404 {
		t.Errorf("the source has no pages: %d", w.Code)
	}
}
