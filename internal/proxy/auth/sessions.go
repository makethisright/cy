package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// CookiePrefix is that of every cookie of the proxy. Browsers refuse
	// __Host- cookies with a Domain, so no other host can set or shadow them.
	CookiePrefix  = "__Host-cradle_"
	sessionCookie = CookiePrefix + "session"

	maxSession    = 30 * 24 * time.Hour
	maxIdentities = 8 // the cookie has to fit in a browser's 4 KiB
)

// Sessions is the Method of browsers that signed in with a LoginMethod. Each
// hostname has a cookie of its own with who the browser is, which only the
// proxy can read.
type Sessions struct{ aead cipher.AEAD }

// SignedIn is an identity in a session, and when it ends.
type SignedIn struct {
	Identity
	Until time.Time `json:"until"`
}

// NewSessions encrypts the cookies with key, which has 32 bytes.
func NewSessions(key []byte) (*Sessions, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("a session key has 32 bytes, not %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return &Sessions{aead}, err
}

// LoadSessions uses the key in file, and makes one first if there is none.
func LoadSessions(file string) (*Sessions, error) {
	key, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		key, err = makeKey(file)
	}
	if err != nil {
		return nil, err
	}
	s, err := NewSessions(key)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return s, nil
}

func makeKey(file string) ([]byte, error) {
	key := make([]byte, 32)
	rand.Read(key)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(file+".new", key, 0o600); err != nil {
		return nil, err
	}
	return key, os.Rename(file+".new", file)
}

// Hostname is host, which can have a port, as cookies and sites have it.
func Hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

// Read returns who is signed in on r's host, newest first. A cookie that isn't
// valid there counts as none.
func (s *Sessions) Read(r *http.Request) []SignedIn {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	sealed, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return nil
	}
	data, err := s.aead.Open(nil, nil, sealed, []byte(Hostname(r.Host)))
	if err != nil {
		return nil
	}
	var in []SignedIn
	if json.Unmarshal(data, &in) != nil {
		return nil
	}
	return slices.DeleteFunc(in, func(i SignedIn) bool { return !time.Now().Before(i.Until) })
}

// Add is in with id, which is signed in until then, or for 30 days if that is
// sooner.
func Add(in []SignedIn, id Identity, until time.Time) []SignedIn {
	if last := time.Now().Add(maxSession); until.IsZero() || until.After(last) {
		until = last
	}
	out := []SignedIn{{id, until}}
	for _, i := range in {
		if i.ID != id.ID && len(out) < maxIdentities {
			out = append(out, i)
		}
	}
	return out
}

// Write signs in on r's host.
func (s *Sessions) Write(w http.ResponseWriter, r *http.Request, in []SignedIn) {
	data, _ := json.Marshal(in)
	sealed := s.aead.Seal(nil, nil, data, []byte(Hostname(r.Host)))
	var last time.Time
	for _, i := range in {
		if i.Until.After(last) {
			last = i.Until
		}
	}
	SetCookie(w, sessionCookie, base64.RawURLEncoding.EncodeToString(sealed), time.Until(last))
}

// SetCookie sets a cookie that only the host that answers with w gets, or
// deletes it if age isn't positive. name starts with CookiePrefix.
func SetCookie(w http.ResponseWriter, name, value string, age time.Duration) {
	seconds := max(int(age.Seconds()), 1)
	if age <= 0 {
		seconds = -1 // 0 means none in http.Cookie
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: seconds,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// Identities are those of in.
func Identities(in []SignedIn) []Identity {
	var ids []Identity
	for _, i := range in {
		ids = append(ids, i.Identity)
	}
	return ids
}

func (s *Sessions) Authenticate(r *http.Request) *Result {
	in := s.Read(r)
	if len(in) == 0 {
		return nil
	}
	return &Result{Identities: Identities(in), Ambient: true}
}

// Strip removes all cookies of the proxy.
func (s *Sessions) Strip(h http.Header) {
	r := http.Request{Header: h}
	cookies := r.Cookies()
	h.Del("Cookie")
	for _, c := range cookies {
		if !strings.HasPrefix(c.Name, CookiePrefix) {
			r.AddCookie(c)
		}
	}
}
