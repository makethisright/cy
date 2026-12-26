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
)

var errNotAllowed = errors.New("the visitor may not see the page")

// servePages answers with the source's pages. The source decides what the
// visitor may see and change there.
func (s *Server) servePages(w http.ResponseWriter, r *http.Request) {
	if !s.hasPages() {
		http.NotFound(w, r)
		return
	}
	opensPage := r.Method == http.MethodGet && wantsPage(r)
	res, session := s.authenticate(r)
	switch {
	case res == nil:
		s.unauthorized(w, r, "", opensPage)
		return
	case res.Err != nil:
		s.unauthorized(w, r, "", false)
		return
	case res.Ambient && maybeElsewhere(r):
		refuse(w)
		return
	}
	rp := &httputil.ReverseProxy{
		// Each connection is for one request of the visitor.
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return s.source.Pages(ctx, res.Identities)
			},
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: s.Domain})
			pr.Out.Host = pr.In.Host
			s.strip(pr.Out.Header)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusForbidden && opensPage && session {
				return errNotAllowed
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errNotAllowed) {
				s.askLogin(w, r, "", localPath(r.URL.RequestURI()), notAllowed)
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

// boxUnavailable answers a request the box didn't.
func boxUnavailable(w http.ResponseWriter, r *http.Request) {
	if !wantsPage(r) {
		http.Error(w, "box unavailable", http.StatusBadGateway)
		return
	}
	pages.Write(w, http.StatusBadGateway, pages.Unavailable, pages.Page{
		Host: auth.Hostname(r.Host), Retry: r.Method == http.MethodGet,
	})
}
