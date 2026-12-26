package server

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/proxy"
)

func TestBoxInfo(t *testing.T) {
	boxInfo := func(name, domain string, rules ...core.Rule) api.BoxInfo {
		return boxInfoForEndpoints(name, domain, []endpoint{{EndpointStatus: api.EndpointStatus{Name: proxy.LocalEdge, Domain: strings.ToLower(domain), Active: true}}}, rules)
	}
	got := boxInfo("dev", "example.com", core.Expose(proxy.LocalEdge, "dev", "pi", 8787, false))
	want := api.BoxInfo{
		Name: "dev", Tenant: "default", Domain: "example.com", Internal: "dev.cyac.internal",
		Ports: map[string]api.BoxPort{"pi": {Port: 8787, Host: "pi.dev.example.com", URL: "https://pi.dev.example.com/"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	got = boxInfo("dev.acme", "example.com", core.Expose(proxy.LocalEdge, "dev.acme", "pi", 8787, false))
	if got.Name != "dev" || got.Tenant != "acme" || got.Internal != "dev.cyac.internal" || got.Ports["pi"].Host != "pi.dev.acme.example.com" {
		t.Errorf("tenant box: got %+v", got)
	}
	if got := boxInfo("dev", "example.com"); got.Ports == nil || len(got.Ports) != 0 {
		t.Errorf("unexposed: got ports %v, want {}", got.Ports)
	}
}

type fakeFileRuntime struct {
	driver.Runtime
	mu       sync.Mutex
	files    map[string][]byte
	modes    map[string][2]os.FileMode
	removed  []string
	writeErr error
}

func (*fakeFileRuntime) Running(m *driver.Machine) bool { return m.Name == "a" }
func (r *fakeFileRuntime) WriteFile(_ *driver.Machine, path string, mode, dirMode os.FileMode, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.files == nil {
		r.files = map[string][]byte{}
		r.modes = map[string][2]os.FileMode{}
	}
	r.files[path] = append([]byte(nil), data...)
	r.modes[path] = [2]os.FileMode{mode, dirMode}
	return r.writeErr
}
func (r *fakeFileRuntime) RemoveFile(_ *driver.Machine, path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.files, path)
	r.removed = append(r.removed, path)
	return nil
}

func TestSyncBoxFiles(t *testing.T) {
	rt := &fakeFileRuntime{}
	s := startFakeBox(t, rt)
	writeImageRecord(t, s, "a", box.Record{Name: "a", Defaults: box.Defaults{Credentials: []string{"api-key"}}})
	sc := credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}
	setCred := func(v string) {
		t.Helper()
		if err := s.Credentials.Set(sc, "api-key", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	rmCred := func() {
		t.Helper()
		if err := s.Credentials.Remove(sc, "api-key"); err != nil {
			t.Fatal(err)
		}
	}
	setCred("secret-value")
	s.Boxes.Report("a", api.State{Phase: api.Running})

	// Unacknowledged first write: removing credential still sends RemoveFile.
	rt.writeErr = errors.New("timeout")
	s.Boxes.SyncFiles()
	rt.writeErr = nil
	rmCred()
	s.Boxes.SyncFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok || !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Fatalf("after unacknowledged write: files=%v removed=%v", rt.files, rt.removed)
	}

	// Normal write and subsequent removal.
	rt.removed = nil
	setCred("secret-value")
	s.Boxes.SyncFiles()
	if got := string(rt.files["/run/cyac/credentials/api-key"]); got != "secret-value" {
		t.Fatalf("credential = %q, want %q", got, "secret-value")
	}
	if rt.modes["/run/cyac/credentials/api-key"] != [2]os.FileMode{0o600, 0o700} {
		t.Errorf("credential modes = %v, want 0600/0700", rt.modes["/run/cyac/credentials/api-key"])
	}
	if !strings.Contains(string(rt.files["/run/cyac/box.json"]), `"name":"a"`) {
		t.Errorf("box.json = %q", rt.files["/run/cyac/box.json"])
	}

	// Failed replacement invalidates cache so reverting to prior value still rewrites.
	setCred("replacement")
	rt.writeErr = errors.New("timeout")
	s.Boxes.SyncFiles()
	rt.writeErr = nil
	setCred("secret-value")
	s.Boxes.SyncFiles()
	if got := string(rt.files["/run/cyac/credentials/api-key"]); got != "secret-value" {
		t.Fatalf("reverted credential = %q, want %q", got, "secret-value")
	}

	rmCred()
	s.Boxes.SyncFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok || !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Fatalf("after remove: files=%v removed=%v", rt.files, rt.removed)
	}
}
