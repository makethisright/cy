// Package proxy is the HTTP front door. It is closed by default: a request
// reaches a box only if its Host is one of the hosts of a box exposed with
// `cradle expose`, and it carries a token that covers that host: one for
// that named port, its box, or its tenant (see auth.Scope). A host exposed
// as public takes no token at all, and everything but the proxy's own
// credentials is the box's. The root domain itself gets a splash page, and
// the pages of the source.
//
// The proxy knows nothing about boxes. It asks a link.Source for the exposed
// ports and the tokens, and for each connection to a box.
//
// Browsers log in on the root domain (see rootLogin), which keeps the
// tokens they gave it in its own cookie and hands each host a one-time
// ticket for one that covers it; the host trades the ticket for a cookie
// of its own (see hostLogin). So one box or tenant token signs a browser
// into many hosts, while no cookie is ever shared between hosts.
//
// Every host sits under one root domain, so to a browser they are all the
// same site: cookies can be scoped to the root, and SameSite does nothing
// between boxes. The proxy can't make the root a public suffix, so it
// stands in for one where it can: it refuses cookie-authenticated requests
// that another host started (see fromElsewhere), keeps its own cookie on
// one host (__Host-), and keeps boxes' cookies on their own host too.
package proxy

import (
	"context"
	"crypto/rand"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

// cookieName's __Host- prefix makes browsers refuse it with a Domain, so no
// other host can set or shadow it.
const cookieName = "__Host-cradle_token"

const (
	refreshEvery = 5 * time.Second
	// refreshTimeout leaves time to try again before staleAfter. Another try
	// can use another connection to the source.
	refreshTimeout = 4 * time.Second
	// staleAfter is how long the proxy trusts what it last got from the
	// source: a few missed refreshes, so a token that was revoked can't
	// outlive a source that stopped answering.
	staleAfter = 15 * time.Second
)

// Server is the proxy for one site.
type Server struct {
	link.Site
	source link.Source

	refreshMu sync.Mutex
	tried     time.Time // end of the last refresh
	failing   bool      // the last refresh failed

	mu     sync.RWMutex
	fresh  time.Time             // start of the last successful refresh
	ports  map[string]link.Port  // by host
	tokens map[string]link.Token // by hash
	pages  bool

	ticketMu sync.Mutex
	tickets  map[string]ticket // see hop

	boxes *httputil.ReverseProxy
}

// New is a proxy for what src exposes on site.
func New(site link.Site, src link.Source) *Server {
	s := &Server{Site: site, source: src, tickets: map[string]ticket{}}
	s.boxes = &httputil.ReverseProxy{
		Transport: &http.Transport{
			Proxy: nil, // never an outbound proxy from the environment
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return src.Dial(ctx, forwarded(ctx).port)
			},
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   16,
		},
		Rewrite:        s.toBox,
		ModifyResponse: fromBox,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("forwarding to a box", "host", r.Host, "error", err)
			boxUnavailable(w, r)
		},
	}
	return s
}

// Run keeps the ports and tokens up to date until ctx ends.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(refreshEvery)
	defer t.Stop()
	for {
		s.refreshMu.Lock()
		s.refresh(ctx)
		s.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// refresh asks the source for its state. The caller has refreshMu.
func (s *Server) refresh(ctx context.Context) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	st, err := s.source.State(ctx)
	s.tried = time.Now()
	if failing := err != nil; failing != s.failing {
		s.failing = failing
		if failing {
			slog.Warn("the source doesn't answer", "site", s.Domain, "error", err)
		} else {
			slog.Info("the source answers again", "site", s.Domain)
		}
	}
	if err == nil {
		s.setState(st, start)
	}
}

func (s *Server) setState(st link.State, fresh time.Time) {
	ports := make(map[string]link.Port, len(st.Ports))
	for _, p := range st.Ports {
		ports[s.Host(p.Box, p.Name)] = p
	}
	tokens := make(map[string]link.Token, len(st.Tokens))
	for _, t := range st.Tokens {
		tokens[t.Hash] = t
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ports, s.tokens, s.pages, s.fresh = ports, tokens, st.Pages, fresh
}

func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

// lookup returns the port at host, if it is exposed.
func (s *Server) lookup(host string) (p link.Port, ok bool) {
	host = hostname(host)
	s.cached(func() bool { p, ok = s.ports[host]; return ok })
	return p, ok
}

// token returns the live token with secret, if it opens p (or anything, if p
// is nil).
func (s *Server) token(p *link.Port, secret string) (t link.Token, ok bool) {
	if secret == "" {
		return t, false
	}
	hash := auth.Hash(secret)
	s.cached(func() bool {
		t, ok = s.tokens[hash]
		ok = ok && (t.Expires.IsZero() || time.Now().Before(t.Expires)) && (p == nil || t.Covers(p.Tenant, p.Box, p.Name))
		return ok
	})
	return t, ok
}

func (s *Server) opens(p *link.Port, secret string) bool {
	_, ok := s.token(p, secret)
	return ok
}

// cached runs find on what the proxy last heard from the source, unless that
// is stale. What find doesn't find may be new since, so cached then asks the
// source again, at most once a second, and repeats it.
func (s *Server) cached(find func() bool) {
	try := func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return time.Since(s.fresh) <= staleAfter && find()
	}
	if try() {
		return
	}
	s.refreshMu.Lock()
	if time.Since(s.tried) > time.Second {
		s.refresh(context.Background())
	}
	s.refreshMu.Unlock()
	try()
}

type forwardKey struct{}

// forward is what a request to a box has in its context.
type forward struct {
	port link.Port
	ours bool // Authorization has a token of the proxy
}

func forwarded(ctx context.Context) forward { return ctx.Value(forwardKey{}).(forward) }

func (s *Server) forward(w http.ResponseWriter, r *http.Request, p link.Port, ours bool) {
	s.boxes.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), forwardKey{}, forward{p, ours})))
}

func (s *Server) toBox(pr *httputil.ProxyRequest) {
	f := forwarded(pr.In.Context())
	// The transport uses a connection again for the same host and number.
	pr.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(s.Host(f.port.Box, f.port.Name), strconv.Itoa(int(f.port.Number)))})
	pr.Out.Host = pr.In.Host // apps see the public hostname
	pr.SetXForwarded()
	for k := range pr.Out.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cradle-") {
			pr.Out.Header.Del(k)
		}
	}
	// Our credentials are for the proxy, not the box.
	pr.Out.Header.Del(exeHeader)
	if f.ours {
		pr.Out.Header.Del("Authorization")
	}
	stripCookie(pr.Out, cookieName)
}

func fromBox(resp *http.Response) error {
	resp.Header.Del("Origin-Agent-Cluster") // ours is already set
	resp.Header.Add("Vary", "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest")
	for i, c := range resp.Header["Set-Cookie"] {
		resp.Header["Set-Cookie"][i] = hostOnly(c)
	}
	return nil
}

func isOwnPath(clean string) bool {
	return strings.HasPrefix(clean+"/", link.OwnPrefix)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Opt every host out of document.domain and into its own agent cluster.
	w.Header().Set("Origin-Agent-Cluster", "?1")
	clean := path.Clean("/" + r.URL.Path)
	if hostname(r.Host) == s.Domain {
		switch {
		case clean == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(pages.Splash)
		case clean == link.LoginPath:
			s.rootLogin(w, r)
		case isOwnPath(clean):
			s.servePages(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	p, ok := s.lookup(r.Host)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if isOwnPath(clean) {
		if clean == link.LoginPath && !p.Public {
			s.hostLogin(w, r, p)
			return
		}
		http.NotFound(w, r)
		return
	}
	if r.URL.RawPath != "" && isOwnPath(path.Clean("/"+r.URL.RawPath)) {
		http.NotFound(w, r)
		return
	}
	if p.Public {
		// A token of ours in Authorization still isn't the box's. The
		// server's timeouts stay: anyone may send these requests.
		s.forward(w, r, p, hasAuthToken(r, func(t string) bool { return s.opens(nil, t) }))
		return
	}

	// A header that isn't a token for this host is the app's own.
	authed, src := s.authFrom(r, &p)
	// Any token of ours in Authorization is the proxy's, even one for
	// other hosts, which this box mustn't see.
	ours := src == fromBasic || src == fromBearer || hasAuthToken(r, func(t string) bool { return s.opens(nil, t) })
	if !authed {
		w.Header().Set("WWW-Authenticate", `Bearer realm="cradle"`)
		if wantsPage(r) {
			s.toRoot(w, r, hostname(r.Host), r.URL.RequestURI())
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Browsers add the cookie, and remembered basic auth, to requests from
	// any host under the root, box or not; only this host's own pages may
	// use them. A bearer token is never added for you.
	if (src == fromCookie || src == fromBasic) && fromElsewhere(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	// The server's read and write timeouts are for clients without a
	// token.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})
	s.forward(w, r, p, ours)
}

// rootLogin is the root domain's login: it takes a token from a link
// (GET ?token=, as `cradle token` prints) or the token page's form (POST),
// keeps it in the root's cookie, and sends the browser on to host to
// (with a ticket, see hop) if any token it has covers to. Without to, it
// goes on to next on the root itself. Without a token, it shows the token
// page.
func (s *Server) rootLogin(w http.ResponseWriter, r *http.Request) {
	q, ok := loginForm(w, r)
	if !ok {
		return
	}
	tok, to, next := q.Get("token"), hostname(q.Get("to")), localPath(q.Get("next"))
	var p *link.Port // nil: no host to go to, and any live token will do
	if to != "" {
		e, ok := s.lookup(to)
		if !ok {
			http.Error(w, "unknown host", http.StatusNotFound)
			return
		}
		if e.Public { // takes no token: no ticket for the box to see
			http.Redirect(w, r, s.URL(to, next), http.StatusSeeOther)
			return
		}
		p = &e
	}
	have := rootTokens(r)
	if tok != "" {
		if !s.opens(p, tok) {
			askToken(w, r, to, next, true)
			return
		}
		have = slices.DeleteFunc(have, func(t string) bool { return !s.opens(nil, t) || t == tok })
		have = append([]string{tok}, have...)[:min(len(have)+1, maxRootTokens)]
		setCookie(w, strings.Join(have, "."), cookieAge)
	}
	if to == "" {
		if tok == "" { // opened by hand: ask
			askToken(w, r, "", next, false)
			return
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	for _, t := range have {
		if s.opens(p, t) {
			s.hop(w, r, to, t, next)
			return
		}
	}
	askToken(w, r, to, next, false)
}

// maxRootTokens is how many tokens the root's cookie keeps, newest first.
const maxRootTokens = 8

// cookieAge is how long a login lasts at most; a token that expires
// sooner takes its cookies with it.
const cookieAge = 30 * 24 * time.Hour

// rootTokens returns the tokens in the root's cookie. Tokens are base32,
// so dots can't be in them.
func rootTokens(r *http.Request) []string {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	return strings.Split(c.Value, ".")
}

// A ticket lets host to set its own cookie for a token the root has: the
// token itself never goes in a URL. It works once, for a minute.
type ticket struct {
	host, tok string
	exp       time.Time
}

func (s *Server) hop(w http.ResponseWriter, r *http.Request, to, tok, next string) {
	id := rand.Text()
	now := time.Now()
	s.ticketMu.Lock()
	maps.DeleteFunc(s.tickets, func(_ string, t ticket) bool { return now.After(t.exp) })
	s.tickets[id] = ticket{host: to, tok: tok, exp: now.Add(time.Minute)}
	s.ticketMu.Unlock()
	q := url.Values{"ticket": {id}, "next": {next}}
	http.Redirect(w, r, s.URL(to, link.LoginPath+"?"+q.Encode()), http.StatusSeeOther)
}

// hostLogin is a host's end of the login: it trades a ticket from the
// root (see hop) for this host's own cookie. Anything else goes to the
// root's login, which is where tokens are given.
func (s *Server) hostLogin(w http.ResponseWriter, r *http.Request, p link.Port) {
	q, ok := loginForm(w, r)
	if !ok {
		return
	}
	host := hostname(r.Host)
	var t ticket
	if id := q.Get("ticket"); id != "" {
		s.ticketMu.Lock()
		t, ok = s.tickets[id]
		delete(s.tickets, id)
		s.ticketMu.Unlock()
	} else {
		ok = false
	}
	// The token may have gone since the root handed the ticket out.
	tok, live := s.token(&p, t.tok)
	if !ok || t.host != host || time.Now().After(t.exp) || !live {
		s.toRoot(w, r, host, q.Get("next"))
		return
	}
	age := cookieAge
	if !tok.Expires.IsZero() {
		age = min(age, time.Until(tok.Expires))
	}
	setCookie(w, t.tok, age)
	http.Redirect(w, r, localPath(q.Get("next")), http.StatusSeeOther)
}

// loginForm returns the login's parameters: the query of a GET, or the
// form of a POST. Only top-level navigations and this origin's own pages
// may log in; a page elsewhere could otherwise sign the browser in with a
// token of its choosing, or log it in inside a frame.
func loginForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	if fromElsewhere(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return nil, false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return r.URL.Query(), true
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return nil, false
		}
		return r.PostForm, true
	}
	w.Header().Set("Allow", "GET, HEAD, POST")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return nil, false
}

// toRoot sends the browser to the root's login for to and next.
func (s *Server) toRoot(w http.ResponseWriter, r *http.Request, to, next string) {
	q := url.Values{}
	if to != "" {
		q.Set("to", to)
	}
	if next != "" {
		q.Set("next", next)
	}
	http.Redirect(w, r, s.URL(s.Domain, link.LoginPath+"?"+q.Encode()), http.StatusSeeOther)
}

func setCookie(w http.ResponseWriter, value string, age time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: max(int(age.Seconds()), 1),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// Where a token came from. Browsers add the cookie and remembered basic
// auth for you; bearer tokens and our own headers they never do.
const (
	fromCookie = iota
	fromBasic  // Authorization: Basic
	fromBearer // Authorization: Bearer
	fromHeader // X-Cradle-Authorization or X-Exedev-Authorization
)

// The headers that carry only our token, so Authorization can stay the
// app's: ours, and exe.dev's, so clients written for it work unchanged.
const (
	cradleHeader = "X-Cradle-Authorization"
	exeHeader    = "X-Exedev-Authorization"
)

// authFrom checks whether r carries a valid token for p, and reports its source.
func (s *Server) authFrom(r *http.Request, p *link.Port) (bool, int) {
	for _, k := range []string{cradleHeader, exeHeader} {
		if v := r.Header.Get(k); v != "" {
			if b, ok := bearer(v); ok {
				v = b
			}
			return s.opens(p, v), fromHeader
		}
	}
	if tok, src, ok := authCred(r.Header.Get("Authorization")); ok && s.opens(p, tok) {
		return true, src
	}
	if c, err := r.Cookie(cookieName); err == nil && s.opens(p, c.Value) {
		return true, fromCookie
	}
	return false, fromCookie
}

func bearer(v string) (string, bool) {
	scheme, tok, ok := strings.Cut(v, " ")
	return strings.TrimSpace(tok), ok && strings.EqualFold(scheme, "Bearer")
}

func authCred(v string) (tok string, src int, ok bool) {
	if b, ok := bearer(v); ok {
		return b, fromBearer, true
	}
	one := http.Request{Header: http.Header{"Authorization": {v}}}
	if _, pw, ok := one.BasicAuth(); ok {
		return pw, fromBasic, true
	}
	return "", 0, false
}

func hasAuthToken(r *http.Request, valid func(string) bool) bool {
	for _, v := range r.Header.Values("Authorization") {
		if tok, _, ok := authCred(v); ok && valid(tok) {
			return true
		}
	}
	return false
}

// fromElsewhere reports whether a page on another origin started r, such
// as another box's page fetching from or opening a websocket to this one.
// A link or redirect from elsewhere may still open a page here, but not
// inside a frame.
func fromElsewhere(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		// Not a browser, or one too old to say: go by Origin, which
		// browsers send with websockets and anything but GET and HEAD.
		o := r.Header.Get("Origin")
		if o == "" {
			return false
		}
		u, err := url.Parse(o)
		return err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, r.Host)
	default:
		return !isSafe(r) || r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
			r.Header.Get("Sec-Fetch-Dest") != "document"
	}
}

func isSafe(r *http.Request) bool { return r.Method == http.MethodGet || r.Method == http.MethodHead }

// hostOnly drops the Domain attribute from a Set-Cookie value, so a box
// can't set cookies for its siblings or the root.
func hostOnly(setCookie string) string {
	parts := strings.Split(setCookie, ";")
	kept := parts[:1]
	for _, p := range parts[1:] {
		name, _, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "domain") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ";")
}

func stripCookie(r *http.Request, name string) {
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	for _, c := range cookies {
		if c.Name != name {
			r.AddCookie(c)
		}
	}
}
