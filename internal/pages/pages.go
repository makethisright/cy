// Package pages has the HTML pages of the proxy and of the daemon's plugins.
package pages

import (
	"bytes"
	"embed"
	"html/template"
	"log/slog"
	"net/http"
)

// The pages are built from web by nix/pages.nix. In a checkout, `nix run
// .#pages` puts them into html.
//
//go:embed html/login.html html/unavailable.html html/requests.html
var files embed.FS

// Splash is what the bare root domain shows.
//
//go:embed html/splash.html
var Splash []byte

var (
	Login       = template.Must(template.ParseFS(files, "html/login.html"))
	Unavailable = template.Must(template.ParseFS(files, "html/unavailable.html"))
	Requests    = template.Must(template.ParseFS(files, "html/requests.html"))
)

// Page is what the pages show.
type Page struct {
	Code    int // the status code and its text, which the decoration shows
	Status  string
	Host    string        // the host the page is about
	Error   string        // login, requests: why the last try failed
	Methods []LoginMethod // login: the ways to sign in
	Retry   bool          // unavailable: reload on a timer (only after a GET)
	Action  string        // requests: where the forms post
	Access  any           // requests: an api.AccessPage
	Data    any           // plugin-specific template data
}

// LoginMethod is a form with one field, or without Field, a link.
type LoginMethod struct{ URL, Label, Field string }

// csp lets a page use its inline styles and fonts and post its form to
// its own host, and nothing else; no one may frame it.
const csp = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// Write answers with page t, which shows p.
func Write(w http.ResponseWriter, code int, t *template.Template, p Page) {
	p.Code, p.Status = code, http.StatusText(code)
	var buf bytes.Buffer
	if err := t.Execute(&buf, p); err != nil {
		slog.Error("writing a page", "page", t.Name(), "error", err)
		http.Error(w, http.StatusText(code), code)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	w.Write(buf.Bytes())
}
