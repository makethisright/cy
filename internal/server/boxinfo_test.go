package server

import (
	"reflect"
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
