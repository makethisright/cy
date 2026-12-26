package credential

import (
	"os"
	"testing"
)

func TestStore(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	tenant, box := Scope{Tenant: "default"}, Scope{Tenant: "default", Box: "dev"}
	if err := s.Set(tenant, "key", []byte("all")); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(box, "key", []byte("dev")); err != nil {
		t.Fatal(err)
	}
	for b, want := range map[string]string{"dev": "dev", "other": "all"} {
		if got, ok, err := s.For("default", b, "key"); err != nil || !ok || string(got) != want {
			t.Errorf("box %s: got %q, %v, %v; want %q", b, got, ok, err, want)
		}
	}
	for b, want := range map[string]Scope{"dev": box, "other": tenant} {
		if got, ok, err := s.Which("default", b, "key"); err != nil || !ok || got != want {
			t.Errorf("box %s: from %v, %v, %v; want %v", b, got, ok, err, want)
		}
	}
	if _, ok, err := s.For("default", "dev", "missing"); ok || err != nil {
		t.Errorf("missing: %v, %v", ok, err)
	}
	if st, err := os.Stat(s.path(box, "key")); err != nil || st.Mode() != 0o600 {
		t.Errorf("mode %v, %v", st.Mode(), err)
	}

	infos, err := s.List("default")
	if err != nil || len(infos) != 2 || infos[0].Scope != tenant || infos[1].Scope != box || infos[1].Size != 3 {
		t.Errorf("list: %+v, %v", infos, err)
	}

	if err := s.Remove(box, "key"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.For("default", "dev", "key"); string(got) != "all" {
		t.Errorf("after removing the box's: got %q, want the tenant's", got)
	}
	if err := s.Remove(box, "key"); err == nil {
		t.Error("removed it twice")
	}
	for _, name := range []string{"", "..", "a/b", ".hidden", "key.new"} {
		if err := s.Set(tenant, name, nil); err == nil {
			t.Errorf("took name %q", name)
		}
	}
	if err := s.Set(tenant, "big", make([]byte, MaxSize+1)); err == nil {
		t.Error("took more than MaxSize")
	}
}
