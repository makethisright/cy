package secret

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStore(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	for value, want := range map[string]string{"key": "key", "key\n": "key", "key\r\n": "key", "a\nb\n": "a\nb", " key ": " key "} {
		if err := s.Set("api.acme", []byte(value)); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(s.Dir, "acme", "api")); err != nil || string(got) != want {
			t.Errorf("%q: got %q, %v", value, got, err)
		}
	}
	for path, want := range map[string]os.FileMode{"acme": 0o700 | os.ModeDir, "acme/api": 0o600} {
		if st, err := os.Stat(filepath.Join(s.Dir, path)); err != nil || st.Mode() != want {
			t.Errorf("%s: mode %v, %v", path, st.Mode(), err)
		}
	}
	for _, name := range []string{"", "..", "../a", "a/b", ".hidden", "a.b.c", "a.."} {
		if err := s.Set(name, []byte("x")); err == nil {
			t.Errorf("took name %q", name)
		}
	}
	for _, value := range [][]byte{nil, []byte("\n"), make([]byte, MaxSize+1)} {
		if err := s.Set("api", value); err == nil {
			t.Errorf("took %d bytes", len(value))
		}
	}
	if err := s.Set("web", []byte("default")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.Dir, "acme", "api.new"), nil, 0o600) // of an interrupted Set
	if got, err := s.List("acme"); err != nil || len(got) != 1 || got[0].Name != "api.acme" {
		t.Errorf("list: %v, %v", got, err)
	}
	if err := s.Remove("api.acme"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("api.acme"); err == nil {
		t.Error("removed it twice")
	}
}
