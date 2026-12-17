package cloudhypervisor

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/makethisright/cy/internal/driver"
)

func TestBalloonInfo(t *testing.T) {
	t.Run("with balloon", func(t *testing.T) {
		m := &driver.Machine{RunDir: t.TempDir()}
		ln, err := net.Listen("unix", socket(m))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/vm.info" {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"config":{"memory":{"size":4294967296},"balloon":{"size":536870912}}}`))
		})}
		go srv.Serve(ln)
		defer srv.Close()

		info, err := (Runtime{}).BalloonInfo(m)
		if err != nil {
			t.Fatalf("BalloonInfo: %v", err)
		}
		if info.MemSize != 4<<30 || info.BalloonSize != 512<<20 {
			t.Errorf("info = %+v, want MemSize=%d BalloonSize=%d", info, uint64(4<<30), uint64(512<<20))
		}
	})

	t.Run("without balloon", func(t *testing.T) {
		m := &driver.Machine{RunDir: t.TempDir()}
		ln, err := net.Listen("unix", socket(m))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"config":{"memory":{"size":4294967296}}}`))
		})}
		go srv.Serve(ln)
		defer srv.Close()

		if _, err := (Runtime{}).BalloonInfo(m); !errors.Is(err, driver.ErrNoBalloon) {
			t.Errorf("err = %v, want ErrNoBalloon", err)
		}
	})
}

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
