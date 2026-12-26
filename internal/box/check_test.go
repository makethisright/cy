package box

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func TestCheckedImage(t *testing.T) {
	images := make([]v1.Image, 3) // of 2, 2 and 1 layers
	for i, layers := range []int64{2, 2, 1} {
		var err error
		if images[i], err = random.Image(64, layers); err != nil {
			t.Fatal(err)
		}
	}
	for i, img := range images {
		cfg, err := images[0].ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		c := &checkedImage{Image: img, want: cfg.RootFS.DiffIDs}
		r := mutate.Extract(c)
		_, err = io.Copy(io.Discard, r)
		r.Close()
		if ok := err == nil && c.done() == nil; ok != (i == 0) {
			t.Errorf("image %d: %v, %v", i, err, c.done())
		}
	}
}

func TestErrorWithoutBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			http.Error(w, "private", http.StatusTeapot)
		}
	}))
	defer srv.Close()
	ref := strings.TrimPrefix(srv.URL, "http://") + "/img:latest"
	_, _, err := ResolveID(context.Background(), ref)
	seeded := (Store{Dir: t.TempDir()}).seed(context.Background(), &Record{Image: ref}, "", 0)
	for _, err := range []error{err, seeded} {
		if err == nil || !strings.Contains(err.Error(), "answered 418") || strings.Contains(err.Error(), "private") {
			t.Error(err)
		}
	}
}
