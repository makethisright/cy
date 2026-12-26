package proxy

import (
	"crypto/rand"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

const (
	// destinationCookie has where a browser wants to go while it signs in.
	destinationCookie = auth.CookiePrefix + "login"
	destinationAge    = 10 * time.Minute

	notAllowed = "You are signed in, but not allowed to open this."
)

// login answers on the root domain at link.LoginPath, with the login page, and
// below it, with the login methods. Only top-level navigations and the root
// domain's own pages may log in: a page elsewhere could otherwise sign the
// browser in as someone of its choosing, or inside a frame.
func (s *Server) login(w http.ResponseWriter, r *http.Request, clean string) {
	if maybeElsewhere(r) {
		refuse(w)
		return
	}
	if clean == link.LoginPath {
		s.loginPage(w, r)
		return
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(clean, link.LoginPath+"/"), "/")
	for _, m := range s.loginMethods() {
		if m.Name() != name {
			continue
		}
		to, next := destination(w, r)
		err := m.ServeLogin(w, r, func(id auth.Identity, until time.Time) {
			in := auth.Add(s.sessions.Read(r), id, until)
			s.sessions.Write(w, r, in)
			auth.SetCookie(w, destinationCookie, "", 0)
			s.goOn(w, r, to, next, in)
		})
		if err != nil {
			s.askLogin(w, r, to, next, "Login failed: "+err.Error()+".")
		}
		return
	}
	http.NotFound(w, r)
}

func (s *Server) loginMethods() []auth.LoginMethod {
	var out []auth.LoginMethod
	for _, m := range s.methods {
		if m, ok := m.(auth.LoginMethod); ok {
			out = append(out, m)
		}
	}
	return out
}

// destination is where to go after a login: path next of host to, or of the
// root domain if to is empty. A method can need several requests, so a cookie
// keeps it from the first one, whose URL has it.
func destination(w http.ResponseWriter, r *http.Request) (to, next string) {
	q := r.URL.Query()
	if q.Has("to") || q.Has("next") {
		q = url.Values{"to": {q.Get("to")}, "next": {q.Get("next")}}
		auth.SetCookie(w, destinationCookie, q.Encode(), destinationAge)
	} else if c, err := r.Cookie(destinationCookie); err == nil {
		q, _ = url.ParseQuery(c.Value)
	}
	return auth.Hostname(q.Get("to")), localPath(q.Get("next"))
}

// loginPage lists the login methods, unless the browser is signed in already and
// can go on.
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if !isSafe(r) {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	to, next := auth.Hostname(q.Get("to")), localPath(q.Get("next"))
	if to == "" {
		s.askLogin(w, r, to, next, "")
		return
	}
	s.goOn(w, r, to, next, s.sessions.Read(r))
}

// goOn sends the browser, which is signed in on the root domain as in, to path
// next of host to, or of the root domain if to is empty. If a grant for it is
// missing, the browser gets the login page.
func (s *Server) goOn(w http.ResponseWriter, r *http.Request, to, next string, in []auth.SignedIn) {
	if to == "" {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	p, ok := s.port(to)
	switch {
	case !ok:
		http.Error(w, "unknown host", http.StatusNotFound)
	case p.Public: // no ticket for the box to see
		http.Redirect(w, r, s.URL(to, next), http.StatusSeeOther)
	case s.opens(auth.Identities(in), p):
		s.hop(w, r, to, next, in)
	case len(in) == 0:
		s.askLogin(w, r, to, next, "")
	default:
		s.askLogin(w, r, to, next, notAllowed)
	}
}

// askLogin is the login page, from which the browser goes on to path next of
// host to. problem is why it is shown again, if it is.
func (s *Server) askLogin(w http.ResponseWriter, r *http.Request, to, next, problem string) {
	if !wantsPage(r) {
		s.unauthorized(w, r, "", false)
		return
	}
	p := pages.Page{Host: to, Error: problem}
	for _, m := range s.loginMethods() {
		p.Methods = append(p.Methods, pages.LoginMethod{
			URL: s.LoginURL(m.Name(), url.Values{"to": {to}, "next": {next}}), Label: m.Label(), Field: m.Field(),
		})
	}
	w.Header().Set("WWW-Authenticate", challenge)
	pages.Write(w, http.StatusUnauthorized, pages.Login, p)
}

// A ticket lets host to sign the browser in as in. It works once, for a minute.
type ticket struct {
	to  string
	in  []auth.SignedIn
	exp time.Time
}

// hop sends the browser to host to with a ticket.
func (s *Server) hop(w http.ResponseWriter, r *http.Request, to, next string, in []auth.SignedIn) {
	id := rand.Text()
	now := time.Now()
	s.ticketMu.Lock()
	maps.DeleteFunc(s.tickets, func(_ string, t ticket) bool { return now.After(t.exp) })
	s.tickets[id] = ticket{to, in, now.Add(time.Minute)}
	s.ticketMu.Unlock()
	q := url.Values{"ticket": {id}, "next": {next}}
	http.Redirect(w, r, s.URL(to, link.LoginPath+"?"+q.Encode()), http.StatusSeeOther)
}

// hostLogin is a host's end of the login: it trades a ticket for a cookie of
// this host. Without one that works, the browser goes to the login page.
func (s *Server) hostLogin(w http.ResponseWriter, r *http.Request) {
	if maybeElsewhere(r) {
		refuse(w)
		return
	}
	q, host := r.URL.Query(), auth.Hostname(r.Host)
	id := q.Get("ticket")
	s.ticketMu.Lock()
	t, ok := s.tickets[id]
	delete(s.tickets, id)
	s.ticketMu.Unlock()
	if !ok || t.to != host || time.Now().After(t.exp) {
		s.toLogin(w, r, host, localPath(q.Get("next")))
		return
	}
	s.sessions.Write(w, r, t.in)
	http.Redirect(w, r, localPath(q.Get("next")), http.StatusSeeOther)
}

// toLogin sends the browser to the login page, and from there to path next of
// host to.
func (s *Server) toLogin(w http.ResponseWriter, r *http.Request, to, next string) {
	q := url.Values{"next": {next}}
	if to != "" {
		q.Set("to", to)
	}
	http.Redirect(w, r, s.URL(s.Domain, link.LoginPath+"?"+q.Encode()), http.StatusSeeOther)
}

// localPath returns p if it is a path on this host, and "/" otherwise, so
// a login can't send the browser anywhere else.
func localPath(p string) string {
	file := p
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		file = p[:i]
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(path.Clean(file), link.LoginPath) {
		return "/"
	}
	for _, c := range []byte(p) {
		// Browsers read \ as / and drop tabs and newlines: "/\evil" and
		// "/\t/evil" both go to another host.
		if c == '\\' || c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	return p
}
