package cloudhypervisor

import (
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/makethisright/cy/internal/driver"
)

func TestResizeBalloon(t *testing.T) {
	m := &driver.Machine{RunDir: t.TempDir()}
	ln, err := net.Listen("unix", socket(m))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var (
		gotMethod string
		gotPath   string
		gotBody   struct {
			DesiredBalloon uint64 `json:"desired_balloon"`
		}
	)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go srv.Serve(ln)
	defer srv.Close()

	want := uint64(512 << 20)
	if err := (Runtime{}).ResizeBalloon(m, want); err != nil {
		t.Fatalf("ResizeBalloon: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/v1/vm.resize" || gotBody.DesiredBalloon != want {
		t.Errorf("got %s %s desired_balloon=%d, want PUT /api/v1/vm.resize %d", gotMethod, gotPath, gotBody.DesiredBalloon, want)
	}
}
