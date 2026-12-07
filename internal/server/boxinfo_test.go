package server

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/api"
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
	f := boxFile{dir + "/credentials/key", "0600", "0700", data}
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
