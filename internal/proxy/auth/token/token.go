// Package token is the auth.LoginMethod of the tokens that
// `cradle token create` makes.
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

const (
	name   = "token"
	field  = "token"
	prefix = "cradle_" // of every secret, so that Authorization shows which are ours
)

// The headers that only carry our tokens, so Authorization can stay the app's:
// ours, and exe.dev's, so clients written for it work unchanged.
var ownHeaders = []string{"X-Cradle-Authorization", "X-Exedev-Authorization"}

var errUnknown = errors.New("unknown or expired token")

// NewSecret makes a token.
func NewSecret() string { return prefix + rand.Text() }

// Identity is the ID of whoever has the token secret. It doesn't reveal it.
func Identity(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return name + ":" + hex.EncodeToString(sum[:])
}

// LoginURL is a link that signs a browser in to site with secret. It goes on to
// path next of host to, or of the root domain if to is empty.
func LoginURL(site link.Site, secret, to, next string) string {
	q := url.Values{field: {secret}, "next": {next}}
	if to != "" {
		q.Set("to", to)
	}
	return site.LoginURL(name, q)
}

type method struct {
	expiry func(id string) (time.Time, bool)
}

// New accepts the tokens whose identity expiry has.
func New(expiry func(id string) (expires time.Time, ok bool)) auth.LoginMethod { return method{expiry} }

func (m method) Authenticate(r *http.Request) *auth.Result {
	for _, k := range ownHeaders {
		if v := r.Header.Get(k); v != "" {
			if b, ok := bearer(v); ok {
				v = b
			}
			return m.result(v, false)
		}
	}
	for _, v := range r.Header.Values("Authorization") {
		if secret, basic, ok := ours(v); ok {
			return m.result(secret, basic)
		}
	}
	return nil
}

func (m method) result(secret string, ambient bool) *auth.Result {
	id := Identity(secret)
	if _, ok := m.expiry(id); !ok {
		return &auth.Result{Err: errUnknown, Ambient: ambient}
	}
	return &auth.Result{Identities: []auth.Identity{{ID: id}}, Ambient: ambient}
}

func (m method) Strip(h http.Header) {
	for _, k := range ownHeaders {
		h.Del(k)
	}
	values := h.Values("Authorization")
	h.Del("Authorization")
	for _, v := range values {
		if !hasOurs(v) {
			h.Add("Authorization", v)
		}
	}
}

// ours returns the token in v, a value of Authorization. Browsers remember
// basic auth, and send it by themselves.
func ours(v string) (secret string, basic, ok bool) {
	secret, ok = bearer(v)
	if !ok {
		r := http.Request{Header: http.Header{"Authorization": {v}}}
		_, secret, basic = r.BasicAuth()
	}
	return secret, basic, strings.HasPrefix(secret, prefix)
}

// hasOurs also finds a token that Authenticate doesn't take, because it was sent
// in another way.
func hasOurs(v string) bool {
	r := http.Request{Header: http.Header{"Authorization": {v}}}
	user, password, _ := r.BasicAuth()
	return slices.ContainsFunc(append(strings.Fields(v), user, password), func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func bearer(v string) (string, bool) {
	scheme, tok, ok := strings.Cut(v, " ")
	return strings.TrimSpace(tok), ok && strings.EqualFold(scheme, "Bearer")
}

func (method) Name() string  { return name }
func (method) Label() string { return "Access token" }
func (method) Field() string { return field }

// ServeLogin takes the token from the login page's form, or from LoginURL.
func (m method) ServeLogin(w http.ResponseWriter, r *http.Request, done func(auth.Identity, time.Time)) error {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		return errors.New("the form can't be read")
	}
	id := Identity(strings.TrimSpace(r.Form.Get(field)))
	expires, ok := m.expiry(id)
	if !ok {
		return errUnknown
	}
	done(auth.Identity{ID: id}, expires)
	return nil
}
