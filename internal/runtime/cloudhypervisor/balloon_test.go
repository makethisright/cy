package cloudhypervisor

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/makethisright/cradle/internal/driver"
)

func startFakeCH(t *testing.T, h http.HandlerFunc) *driver.Machine {
	t.Helper()
	m := &driver.Machine{RunDir: t.TempDir()}
	ln, err := net.Listen("unix", socket(m))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); ln.Close() })
	return m
}

func TestBalloonInfo(t *testing.T) {
	t.Run("with balloon", func(t *testing.T) {
		m := startFakeCH(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/vm.info" {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			w.Write([]byte(`{"config":{"memory":{"size":4294967296},"balloon":{"size":536870912}}}`))
		})
		info, err := (Runtime{}).BalloonInfo(m)
		if err != nil || info.MemSize != 4<<30 || info.BalloonSize != 512<<20 {
			t.Fatalf("BalloonInfo = %+v, %v; want MemSize=%d BalloonSize=%d", info, err, uint64(4<<30), uint64(512<<20))
		}
	})

	t.Run("without balloon", func(t *testing.T) {
		m := startFakeCH(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"config":{"memory":{"size":4294967296}}}`))
		})
		if _, err := (Runtime{}).BalloonInfo(m); !errors.Is(err, driver.ErrNoBalloon) {
			t.Errorf("err = %v, want ErrNoBalloon", err)
		}
	})
}

func TestResizeBalloon(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody struct {
		DesiredBalloon uint64 `json:"desired_balloon"`
	}
	m := startFakeCH(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	want := uint64(512 << 20)
	if err := (Runtime{}).ResizeBalloon(m, want); err != nil {
		t.Fatalf("ResizeBalloon: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/v1/vm.resize" || gotBody.DesiredBalloon != want {
		t.Errorf("got %s %s desired_balloon=%d, want PUT /api/v1/vm.resize %d", gotMethod, gotPath, gotBody.DesiredBalloon, want)
	}
}
