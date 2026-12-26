// Package proxy is the HTTP front door. It is closed by default: a request
// reaches a box only if its Host is one of the hosts of a box exposed with
// `cradle expose`, an auth.Method knows who sent it, and an auth.Grant lets
// them open that port. A host exposed as public needs neither, and everything
// but the proxy's own credentials is the box's. The root domain itself gets a
// splash page, the login page, and the pages of the source.
//
// The proxy knows nothing about boxes. It asks a link.Source for the exposed
// ports and the grants (see Cache), and for each connection to a box.
//
// Browsers log in on the root domain (see login), which remembers who they are
// in a session cookie, and hands each host a one-time ticket for it. The host
// trades the ticket for a cookie of its own (see hostLogin). So one login signs
// a browser in to many hosts, while no cookie is ever shared between hosts.
//
// Every host sits under one root domain, so to a browser they are all the
// same site: cookies can be scoped to the root, and SameSite does nothing
// between boxes. The proxy can't make the root a public suffix, so it
// stands in for one where it can: it refuses requests that another host
// started with a credential that the browser added (see fromElsewhere), keeps
// its own cookies on one host (__Host-), and keeps boxes' cookies on their own
// host too.
package proxy

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

// Server is the proxy for one site.
type Server struct {
	*Cache
	methods  []auth.Method // in the order that they are asked
	sessions *auth.Sessions

	ticketMu sync.Mutex
	tickets  map[string]ticket // see hop

	boxes *httputil.ReverseProxy
}

// New is a proxy for the site of c. It asks methods who sent a request, in that
// order, and sessions last. Browsers can sign in with those of methods that are
// an auth.LoginMethod.
func New(c *Cache, sessions *auth.Sessions, methods ...auth.Method) *Server {
	s := &Server{Cache: c, methods: append(methods, sessions), sessions: sessions, tickets: map[string]ticket{}}
	s.boxes = &httputil.ReverseProxy{
		Transport: &http.Transport{
			Proxy: nil, // never an outbound proxy from the environment
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return c.source.Dial(ctx, portOf(ctx))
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

type portKey struct{}

// portOf is the port that a request to a box is for.
func portOf(ctx context.Context) link.Port { return ctx.Value(portKey{}).(link.Port) }

func (s *Server) forward(w http.ResponseWriter, r *http.Request, p link.Port) {
	s.boxes.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), portKey{}, p)))
}

func (s *Server) toBox(pr *httputil.ProxyRequest) {
	p := portOf(pr.In.Context())
	// The transport uses a connection again for the same host and number.
	pr.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(s.Host(p.Box, p.Name), strconv.Itoa(int(p.Number)))})
	pr.Out.Host = pr.In.Host // apps see the public hostname
	pr.SetXForwarded()
	s.strip(pr.Out.Header)
}

// strip removes what is the proxy's from a request that it passes on: the
// credentials of every method, and not only of the one that decided.
func (s *Server) strip(h http.Header) {
	for k := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cradle-") {
			h.Del(k)
		}
	}
	for _, m := range s.methods {
		m.Strip(h)
	}
}

func fromBox(resp *http.Response) error {
	resp.Header.Del("Origin-Agent-Cluster") // ours is already set
	resp.Header.Add("Vary", "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest")
	for i, c := range resp.Header["Set-Cookie"] {
		resp.Header["Set-Cookie"][i] = hostOnly(c)
	}
	return nil
}

func isBelow(clean, dir string) bool { return strings.HasPrefix(clean+"/", dir) }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Opt every host out of document.domain and into its own agent cluster.
	w.Header().Set("Origin-Agent-Cluster", "?1")
	clean := path.Clean("/" + r.URL.Path)
	if auth.Hostname(r.Host) == s.Domain {
		switch {
		case clean == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(pages.Splash)
		case isBelow(clean, link.LoginPath+"/"):
			s.login(w, r, clean)
		case isBelow(clean, link.OwnPrefix):
			s.servePages(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	p, ok := s.port(r.Host)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if isBelow(clean, link.OwnPrefix) {
		if clean == link.LoginPath && !p.Public {
			s.hostLogin(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	if r.URL.RawPath != "" && isBelow(path.Clean("/"+r.URL.RawPath), link.OwnPrefix) {
		http.NotFound(w, r)
		return
	}
	if p.Public {
		// The server's timeouts stay: anyone may send these requests.
		s.forward(w, r, p)
		return
	}

	res, session := s.authenticate(r)
	switch {
	case res == nil:
		s.unauthorized(w, r, auth.Hostname(r.Host), wantsPage(r))
	case res.Err != nil:
		s.unauthorized(w, r, "", false)
	case res.Ambient && fromElsewhere(r):
		refuse(w)
	case s.opens(res.Identities, p):
		// The server's read and write timeouts are for clients that nobody
		// knows.
		rc := http.NewResponseController(w)
		rc.SetReadDeadline(time.Time{})
		rc.SetWriteDeadline(time.Time{})
		s.forward(w, r, p)
	case session && wantsPage(r):
		s.toLogin(w, r, auth.Hostname(r.Host), r.URL.RequestURI())
	default:
		http.Error(w, "no grant opens this", http.StatusForbidden)
	}
}

// authenticate has the first method that finds a credential in r decide. It
// returns nil if none does, and whether it was the session.
func (s *Server) authenticate(r *http.Request) (res *auth.Result, session bool) {
	for _, m := range s.methods {
		if res := m.Authenticate(r); res != nil {
			return res, m == auth.Method(s.sessions)
		}
	}
	return nil, false
}

// challenge isn't for basic auth, so browsers never open their own prompt.
const challenge = `Bearer realm="cradle"`

// unauthorized answers a request without a credential that works. With login,
// it sends the browser to the login page, and from there to host to.
func (s *Server) unauthorized(w http.ResponseWriter, r *http.Request, to string, login bool) {
	w.Header().Set("WWW-Authenticate", challenge)
	if login {
		s.toLogin(w, r, to, r.URL.RequestURI())
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func refuse(w http.ResponseWriter) {
	http.Error(w, "cross-origin request refused", http.StatusForbidden)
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

// maybeElsewhere is fromElsewhere for the root domain, where a request that
// changes something has to say where it is from.
func maybeElsewhere(r *http.Request) bool {
	return fromElsewhere(r) || !isSafe(r) && r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Origin") == ""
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
