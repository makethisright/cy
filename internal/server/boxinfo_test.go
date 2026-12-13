package server

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
	got := boxInfo("dev", "example.com", proxy.Route{Ports: map[string]int{"pi": 8787}})
	want := api.BoxInfo{
		Name: "dev", Tenant: "default", Domain: "example.com", Internal: "dev.cyac.internal",
		Ports: map[string]api.BoxPort{"pi": {Port: 8787, Host: "pi.dev.example.com", URL: "https://pi.dev.example.com/"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	// Another tenant's box: its name within the tenant, and the tenant in
	// its hosts.
	got = boxInfo("dev.acme", "example.com", proxy.Route{Ports: map[string]int{"pi": 8787}})
	if got.Name != "dev" || got.Tenant != "acme" || got.Internal != "dev.cyac.internal" || got.Ports["pi"].Host != "pi.dev.acme.example.com" {
		t.Errorf("tenant box: got %+v", got)
	}
	// Not exposed: still its names, and no ports.
	if got := boxInfo("dev", "example.com", proxy.Route{}); got.Ports == nil || len(got.Ports) != 0 {
		t.Errorf("unexposed: got ports %v, want {}", got.Ports)
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	// Control bytes a cooked terminal would act on, and more than a line holds.
	data := "tskey-\x03\x04\x15\r\nsecond line\n" + strings.Repeat("x", 5000)
	f := boxFile{dir + "/credentials/key", 0o600, 0o700, data}
	if err := runWriteFile(exec.Command(writeFileArgs(f)[0], writeFileArgs(f)[1:]...), data); err != nil {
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
	s := testServer(t)
	s.Run.Runtimes = []driver.Runtime{rt}
	if err := os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("fake-vm"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Record an image requesting a credential.
	img, _ := json.Marshal(box.Record{Name: "a", Defaults: box.Defaults{
		Credentials: []string{"api-key"},
	}})
	if err := os.MkdirAll(filepath.Join(s.Run.State, "disks", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Run.State, "disks", "a", "image.json"), img, 0o644); err != nil {
		t.Fatal(err)
	}
	s.Credentials = credential.Store{Dir: t.TempDir()}
	if err := s.Credentials.Set(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key", []byte("secret-value")); err != nil {
		t.Fatal(err)
	}
	s.setState(conf.KindBox, "a", api.State{Phase: api.Running, Runtime: "fake-vm"}, true)

	// Simulate an unacknowledged first write (guest committed, host timed out):
	// removing the credential must still send RemoveFile to reconcile it.
	rt.writeErr = errors.New("timeout")
	s.SyncBoxFiles()
	rt.writeErr = nil
	if err := s.Credentials.Remove(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key"); err != nil {
		t.Fatal(err)
	}
	s.SyncBoxFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok {
		t.Fatal("unacknowledged credential file was not removed")
	}
	if !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Errorf("removed after unacknowledged write = %v", rt.removed)
	}

	// Normal write and subsequent removal.
	rt.removed = nil
	if err := s.Credentials.Set(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key", []byte("secret-value")); err != nil {
		t.Fatal(err)
	}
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

	// A failed replacement (guest got new value, host timed out) invalidates the
	// cache so reverting to the prior value still rewrites it.
	if err := s.Credentials.Set(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key", []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	rt.writeErr = errors.New("timeout")
	s.SyncBoxFiles()
	rt.writeErr = nil
	if err := s.Credentials.Set(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key", []byte("secret-value")); err != nil {
		t.Fatal(err)
	}
	s.SyncBoxFiles()
	if got := string(rt.files["/run/cyac/credentials/api-key"]); got != "secret-value" {
		t.Fatalf("reverted credential = %q, want %q", got, "secret-value")
	}

	// Removing the credential removes it from the box via RemoveFile.
	if err := s.Credentials.Remove(credential.Scope{Tenant: conf.DefaultTenant, Box: "a"}, "api-key"); err != nil {
		t.Fatal(err)
	}
	s.SyncBoxFiles()
	if _, ok := rt.files["/run/cyac/credentials/api-key"]; ok {
		t.Fatal("credential file was not removed")
	}
	if !reflect.DeepEqual(rt.removed, []string{"/run/cyac/credentials/api-key"}) {
		t.Errorf("removed = %v", rt.removed)
	}
}
