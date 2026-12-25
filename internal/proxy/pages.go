package proxy

import (
	"bytes"
	"embed"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"github.com/makethisright/cradle/internal/api"
)

// The pages are built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts them here.
//
//go:embed pages/token.html pages/unavailable.html pages/requests.html
var pageFS embed.FS

// splash is what the bare root domain shows.
//
//go:embed pages/splash.html
var splash []byte

var (
	tokenPage       = template.Must(template.ParseFS(pageFS, "pages/token.html"))
	unavailablePage = template.Must(template.ParseFS(pageFS, "pages/unavailable.html"))
	requestsPage    = template.Must(template.ParseFS(pageFS, "pages/requests.html"))
)

// page is what the pages show.
type page struct {
	Code     int // the status code and its text, which the decoration shows
	Status   string
	Host     string // the host the page is about
	Action   string // token, requests: where the forms post
	Next     string // token: where to go once in, on Host
	Rejected bool   // token: a token was given, and it was wrong
	Retry    bool   // unavailable: reload on a timer (only after a GET)
	Error    string // requests: why the last change failed
	Access   api.AccessPage
}

// pageCSP lets a page use its inline styles and fonts and post its form to
// its own host, and nothing else; no one may frame it.
const pageCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

func writePage(w http.ResponseWriter, code int, t *template.Template, p page) {
	p.Code, p.Status = code, http.StatusText(code)
	var buf bytes.Buffer
	if err := t.Execute(&buf, p); err != nil {
		slog.Error("proxy page", "err", err)
		http.Error(w, http.StatusText(code), code)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", pageCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	w.Write(buf.Bytes())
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
// posts the token to the root's loginPath, which goes on to next on to.
// Nothing gets a basic-auth challenge, so browsers never open their own
// prompt.
func askToken(w http.ResponseWriter, r *http.Request, to, next string, rejected bool) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="cradle"`)
	if !wantsPage(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writePage(w, http.StatusUnauthorized, tokenPage, page{
		Host: to, Action: loginPath, Next: localPath(next), Rejected: rejected,
	})
}

// boxUnavailable answers a request the box didn't.
func boxUnavailable(w http.ResponseWriter, r *http.Request) {
	if !wantsPage(r) {
		http.Error(w, "box unavailable", http.StatusBadGateway)
		return
	}
	writePage(w, http.StatusBadGateway, unavailablePage, page{
		Host: hostname(r.Host), Retry: r.Method == http.MethodGet,
	})
}

// localPath returns p if it is a path on this host, and "/" otherwise, so
// a login can't send the browser anywhere else.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, loginPath) {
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
