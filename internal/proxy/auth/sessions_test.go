package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Sessions outlast a restart of the proxy, but not a change of the key.
func TestLoadSessions(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state", "session.key")
	load := func() *Sessions {
		t.Helper()
		s, err := LoadSessions(file)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "https://x.test/", nil)
	load().Write(w, r, Add(nil, Identity{ID: "a:b"}, time.Time{}))
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v %v", fi, err)
	}
	r.AddCookie(w.Result().Cookies()[0])
	if in := load().Read(r); len(in) != 1 || in[0].ID != "a:b" {
		t.Errorf("after a restart: %+v", in)
	}
	os.Remove(file)
	if in := load().Read(r); in != nil {
		t.Errorf("with another key: %+v", in)
	}
	os.WriteFile(file, []byte("short"), 0o600)
	if _, err := LoadSessions(file); err == nil {
		t.Error("used a short key")
	}
}

// The cookie stays small enough for browsers to keep it.
func TestAdd(t *testing.T) {
	var in []SignedIn
	for i := range 20 {
		in = Add(in, Identity{ID: fmt.Sprintf("token:%064d", i)}, time.Now().AddDate(1, 0, 0))
	}
	in = Add(in, in[3].Identity, time.Time{})
	if len(in) != maxIdentities || in[0].ID != fmt.Sprintf("token:%064d", 16) || in[1].ID != fmt.Sprintf("token:%064d", 19) {
		t.Errorf("%+v", in)
	}
	if in[0].Until.After(time.Now().Add(maxSession)) {
		t.Errorf("until %s", in[0].Until)
	}
	s, err := NewSessions(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.Write(w, httptest.NewRequest("GET", "https://x.test/", nil), in)
	if n := len(w.Header().Get("Set-Cookie")); n > 4096 {
		t.Errorf("%d bytes", n)
	}
}

func TestStrip(t *testing.T) {
	h := http.Header{"Cookie": {"a=1; __Host-cradle_session=x; b=2", "__Host-cradle_login=y; __Host-cradle=3"}}
	(&Sessions{}).Strip(h)
	if got := h.Values("Cookie"); len(got) != 1 || got[0] != "a=1; b=2; __Host-cradle=3" {
		t.Errorf("%q", got)
	}
}
