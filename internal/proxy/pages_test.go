package proxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/proxy/auth"
)

const testPage = "/__cradle/requests"

// pagesServer is a testServer whose source has pages, which "yes" may see. They
// answer with the method, the path and the form, and record who asked.
func pagesServer(t *testing.T) (*Server, *fakeSource, *[]auth.Identity) {
	t.Helper()
	var asked []auth.Identity
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie(cookieName); err == nil || r.Host != "boxes.example.com" {
			t.Errorf("the pages got the proxy's cookie, or host %s", r.Host)
		}
		if !slices.Contains(asked, auth.OfToken(auth.Hash("yes"))) {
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

func visit(s *Server, method, path string, hdr map[string]string, cookie string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://boxes.example.com"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestPages(t *testing.T) {
	s, _, asked := pagesServer(t)
	form := url.Values{"do": {"approve"}}

	// The source gets the identities of all tokens that work, and no secrets.
	if w := visit(s, "GET", testPage+"/7", ownPage, "all.old.nope.yes", nil); w.Code != 200 || w.Body.String() != "GET /__cradle/requests/7 " {
		t.Errorf("%d %q", w.Code, w.Body)
	}
	if want := []auth.Identity{auth.OfToken(auth.Hash("all")), auth.OfToken(auth.Hash("yes"))}; !slices.Equal(*asked, want) {
		t.Errorf("asked as %v, want %v", *asked, want)
	}
	if w := visit(s, "POST", testPage, ownPage, "yes", form); w.Code != 200 || w.Body.String() != "POST /__cradle/requests do=approve" {
		t.Errorf("%d %q", w.Code, w.Body)
	}

	// Without a token that works, a browser gets to the login.
	for _, cookie := range []string{"", "old", "nope"} {
		w := visit(s, "GET", testPage+"/7", ownPage, cookie, nil)
		u, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || u.Path != "/__cradle/login" || u.Query().Get("next") != testPage+"/7" {
			t.Errorf("%q: %d to %s", cookie, w.Code, u)
		}
		if w := visit(s, "POST", testPage, ownPage, cookie, form); w.Code != http.StatusUnauthorized {
			t.Errorf("%q: POST got %d", cookie, w.Code)
		}
	}
	// One that the source refuses is asked for another token.
	if w := visit(s, "GET", testPage, ownPage, "all", nil); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "token rejected") || !strings.Contains(w.Body.String(), `name="next" value="`+testPage+`"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := visit(s, "POST", testPage, ownPage, "all", form); w.Code != http.StatusForbidden {
		t.Errorf("POST got %d", w.Code)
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
		if w := visit(s, "POST", testPage+"/7", hdr, "yes", nil); w.Code != http.StatusForbidden {
			t.Errorf("%v: %d", hdr, w.Code)
		}
	}
}

func TestNoPages(t *testing.T) {
	s, src, _ := pagesServer(t)
	src.pages = func([]auth.Identity) (net.Conn, error) { return nil, errors.New("down") }
	if w := visit(s, "GET", testPage, ownPage, "yes", nil); w.Code != http.StatusBadGateway {
		t.Errorf("the source is down: %d", w.Code)
	}
	src.state.Pages = false
	s.setState(src.state, s.fresh)
	if w := visit(s, "GET", testPage, ownPage, "yes", nil); w.Code != 404 {
		t.Errorf("the source has no pages: %d", w.Code)
	}
}
