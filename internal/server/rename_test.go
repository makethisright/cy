package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/token"
)

// A stopped box's files, lease, route, tokens and credentials follow its
// new name; a running box, a taken name or another tenant are refused,
// and a rename that stopped partway runs again.
func TestRename(t *testing.T) {
	s := testServer(t)
	s.Credentials = credential.Store{Dir: t.TempDir()}
	s.Run.Leases = t.TempDir()
	h := s.Handler()

	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A zfs that has no datasets.
	bin := t.TempDir()
	write(filepath.Join(bin, "zfs"), "#!/bin/sh\necho \"cannot open '$5': dataset does not exist\" >&2\nexit 1\n")
	os.Chmod(filepath.Join(bin, "zfs"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	active := "active"
	var calls [][]string
	old := systemctl
	systemctl = func(args ...string) (string, error) {
		calls = append(calls, args)
		return active, nil
	}
	t.Cleanup(func() { systemctl = old })

	img, _ := json.Marshal(box.Box{Name: "a", Image: "i", FillFrom: "a.prev"})
	write(filepath.Join(s.Run.State, "disks", "a.json"), string(img))
	write(filepath.Join(s.Run.State, "logs", "a.console.log"), "boot\n")
	write(filepath.Join(s.Run.Leases, "on-dev", "7"), "cybox/a")
	if _, err := s.addRoute("a", api.Expose{Ports: map[string]int{"web": 80}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Tokens.Create(token.Scope{Tenant: "default", Box: "a", Port: "web"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	s.Credentials.Set(credential.Scope{Tenant: "default", Box: "a"}, "ssh", []byte("a"))

	if code := call(t, h, "POST", "/v1/boxes/a/rename", api.Rename{Name: "c"}, nil); code == 200 {
		t.Error("renamed a running box")
	}
	active = "inactive"
	write(filepath.Join(s.Conf, "default", "svc.cyservice"), "[Service]\nImage=i\n")
	for _, bad := range []string{"b", "svc", "c.other", ""} {
		if code := call(t, h, "POST", "/v1/boxes/a/rename", api.Rename{Name: bad}, nil); code == 200 {
			t.Errorf("renamed a to %q", bad)
		}
	}

	// As if a rename died after moving the disks.
	if err := s.Run.RenameBox("a", "c"); err != nil {
		t.Fatal(err)
	}
	if code := call(t, h, "POST", "/v1/boxes/a/rename", api.Rename{Name: "c"}, nil); code != 200 {
		t.Fatalf("rename: %d", code)
	}

	if _, err := s.box("c"); err != nil {
		t.Error(err)
	}
	if _, err := s.box("a"); err == nil {
		t.Error("a is still in the conf")
	}
	if b := s.Run.Image("cybox", "c"); b == nil || b.Name != "c" || b.FillFrom != "c.prev" {
		t.Errorf("saved image: %+v", b)
	}
	for _, path := range []string{
		filepath.Join(s.Run.State, "logs", "c.console.log"),
		filepath.Join(s.Routes, "c.json"),
		s.Credentials.BoxDir("default", "c"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
	if owner, _ := os.ReadFile(filepath.Join(s.Run.Leases, "on-dev", "7")); string(owner) != "cybox/c" {
		t.Errorf("lease owner %q", owner)
	}
	toks, _ := s.Tokens.List()
	if len(toks) != 1 || toks[0].Box != "c" {
		t.Errorf("tokens: %+v", toks)
	}
	if last := calls[len(calls)-1]; last[0] != "daemon-reload" {
		t.Errorf("last systemctl call %v", last)
	}
}
