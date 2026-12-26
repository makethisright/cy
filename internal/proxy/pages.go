package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/makethisright/cradle/internal/pages"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

var errRejected = errors.New("no token of the visitor may see the page")

// servePages answers with the source's pages. The source decides what the
// visitor may see and change there.
func (s *Server) servePages(w http.ResponseWriter, r *http.Request) {
	var has bool
	s.cached(func() bool { has = s.pages; return has })
	if !has {
		http.NotFound(w, r)
		return
	}
	unknown := r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Origin") == ""
	if fromElsewhere(r) || !isSafe(r) && unknown {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	opensPage := r.Method == http.MethodGet && wantsPage(r)
	var who []auth.Identity
	for _, t := range rootTokens(r) {
		if s.opens(nil, t) {
			who = append(who, auth.OfToken(auth.Hash(t)))
		}
	}
	if len(who) == 0 {
		if opensPage {
			s.toRoot(w, r, "", r.URL.RequestURI())
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rp := &httputil.ReverseProxy{
		// Each connection is for one request of who.
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return s.source.Pages(ctx, who) },
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: s.Domain})
			pr.Out.Host = pr.In.Host
			stripCookie(pr.Out, cookieName)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusForbidden && opensPage {
				return errRejected
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errRejected) {
				askToken(w, r, "", r.URL.RequestURI(), true)
				return
			}
			slog.Warn("forwarding to the pages", "site", s.Domain, "error", err)
			http.Error(w, "the daemon doesn't answer", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// wantsPage reports whether r is a browser opening a page, as opposed to
// a script, an API client or curl, which get plain text.
func wantsPage(r *http.Request) bool {
	if d := r.Header.Get("Sec-Fetch-Dest"); d != "" {
		return d == "document"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// askToken is the root's login page, for host to (or none): a form that
// posts the token to link.LoginPath on the root, which goes on to next on to.
// Nothing gets a basic-auth challenge, so browsers never open their own
// prompt.
func askToken(w http.ResponseWriter, r *http.Request, to, next string, rejected bool) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="cradle"`)
	if !wantsPage(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	pages.Write(w, http.StatusUnauthorized, pages.Token, pages.Page{
		Host: to, Action: link.LoginPath, Next: localPath(next), Rejected: rejected,
	})
}

// boxUnavailable answers a request the box didn't.
func boxUnavailable(w http.ResponseWriter, r *http.Request) {
	if !wantsPage(r) {
		http.Error(w, "box unavailable", http.StatusBadGateway)
		return
	}
	pages.Write(w, http.StatusBadGateway, pages.Unavailable, pages.Page{
		Host: hostname(r.Host), Retry: r.Method == http.MethodGet,
	})
}

// localPath returns p if it is a path on this host, and "/" otherwise, so
// a login can't send the browser anywhere else.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, link.LoginPath) {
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
