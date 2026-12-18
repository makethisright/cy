package server

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/proxy"
)

func TestBoxInfo(t *testing.T) {
	boxInfo := func(name, domain string, r proxy.Route) api.BoxInfo {
		return boxInfoForEndpoints(name, domain, []endpoint{{api.EndpointStatus{Name: proxy.LocalEdge, Domain: strings.ToLower(domain), Active: true}}}, r)
	}
	got := boxInfo("dev", "example.com", proxy.Route{Ports: map[string]int{"pi": 8787}})
	want := api.BoxInfo{
		Name: "dev", Tenant: "default", Domain: "example.com", Internal: "dev.cyac.internal",
		Ports: map[string]api.BoxPort{"pi": {Port: 8787, Host: "pi.dev.example.com", URL: "https://pi.dev.example.com/"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	got = boxInfo("dev.acme", "example.com", proxy.Route{Ports: map[string]int{"pi": 8787}})
	if got.Name != "dev" || got.Tenant != "acme" || got.Internal != "dev.cyac.internal" || got.Ports["pi"].Host != "pi.dev.acme.example.com" {
		t.Errorf("tenant box: got %+v", got)
	}
	if got := boxInfo("dev", "example.com", proxy.Route{}); got.Ports == nil || len(got.Ports) != 0 {
		t.Errorf("unexposed: got ports %v, want {}", got.Ports)
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	// Control bytes a cooked terminal would act on, and more than a line holds.
	data := "tskey-\x03\x04\x15\r\nsecond line\n" + strings.Repeat("x", 5000)
	f := boxFile{dir + "/credentials/key", 0o600, 0o700, data}
	if err := runOnPty(exec.Command(writeFileArgs(f)[0], writeFileArgs(f)[1:]...), &data); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.path)
	if err != nil || string(got) != data {
		t.Fatalf("got %q, %v", got, err)
	}
	for path, want := range map[string]os.FileMode{f.path: 0o600, dir + "/credentials": 0o700 | os.ModeDir} {
		if st, err := os.Stat(path); err != nil || st.Mode() != want {
			t.Errorf("%s: mode %v, want %v (%v)", path, st.Mode(), want, err)
		}
	}
}

type fakeFileSyncRuntime struct {
	driver.Runtime
	mu       sync.Mutex
	files    map[string][]byte
	modes    map[string][2]os.FileMode
	removed  []string
	writeErr error
}

func (*fakeFileSyncRuntime) Name() string                 { return "fake-vm" }
func (*fakeFileSyncRuntime) Running(*driver.Machine) bool { return true }
func (*fakeFileSyncRuntime) Command(*driver.Machine, []string) (*exec.Cmd, error) {
	panic("Command must not be called when runtime implements FileSyncer")
}
func (r *fakeFileSyncRuntime) WriteFile(_ *driver.Machine, path string, mode, dirMode os.FileMode, data []byte) error {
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
func (r *fakeFileSyncRuntime) RemoveFile(_ *driver.Machine, path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.files, path)
	r.removed = append(r.removed, path)
	return nil
}

func TestSyncBoxFilesUsesFileSyncer(t *testing.T) {
	rt := &fakeFileSyncRuntime{}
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
	s.setState(conf.KindBox, "a", api.State{Phase: api.Running, Runtime: "fake-vm"}, true)

	// Unacknowledged first write: removing credential still sends RemoveFile.
	rt.writeErr = errors.New("timeout")
	s.SyncBoxFiles()
	rt.writeErr = nil
	rmCred()
	s.SyncBoxFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok || !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Fatalf("after unacknowledged write: files=%v removed=%v", rt.files, rt.removed)
	}

	// Normal write and subsequent removal.
	rt.removed = nil
	setCred("secret-value")
	s.SyncBoxFiles()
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
	s.SyncBoxFiles()
	rt.writeErr = nil
	setCred("secret-value")
	s.SyncBoxFiles()
	if got := string(rt.files["/run/cyac/credentials/api-key"]); got != "secret-value" {
		t.Fatalf("reverted credential = %q, want %q", got, "secret-value")
	}

	rmCred()
	s.SyncBoxFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok || !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Fatalf("after remove: files=%v removed=%v", rt.files, rt.removed)
	}
}
