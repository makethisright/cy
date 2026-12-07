package box

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

// ResolveID pins a tag to the digest it resolved to, which still names
// that image after the tag moves on.
func TestResolveIDPins(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()
	ref := strings.TrimPrefix(srv.URL, "http://") + "/img:latest"
	first, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := crane.Push(first, ref); err != nil {
		t.Fatal(err)
	}
	id, pinned, err := ResolveID(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := first.ConfigName(); id != want.String() {
		t.Errorf("id %s, want %s", id, want)
	}
	second, _ := random.Image(64, 1)
	if err := crane.Push(second, ref); err != nil {
		t.Fatal(err)
	}
	if again, _, err := ResolveID(context.Background(), pinned); err != nil || again != id {
		t.Errorf("pinned %s resolves to %s, %v; want %s", pinned, again, err, id)
	}
}
