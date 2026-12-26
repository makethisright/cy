package server

import (
	"net/http"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/driver"
)

type killFakeRuntime struct {
	driver.Runtime
	running bool
	kill    func()
}

func (f *killFakeRuntime) Running(*driver.Machine) bool { return f.running }
func (f *killFakeRuntime) Kill(*driver.Machine) error {
	f.running = false
	f.kill()
	return nil
}

func TestKill(t *testing.T) {
	rt := &killFakeRuntime{running: true}
	s := startFakeBox(t, rt)
	f := fakeSystemctl(s)
	rt.kill = func() { f.calls = append(f.calls, "kill") }

	if code := call(t, handler(s), "POST", "/v1/boxes/a/kill", nil, nil); code/100 != 2 {
		t.Errorf("status %d", code)
	}
	// systemctl stop alone would wait for the guest to shut down.
	want := []string{"kill", "stop cradle-box@a.service"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}
	if code := call(t, handler(s), "POST", "/v1/boxes/a/kill", nil, nil); code != http.StatusBadRequest {
		t.Errorf("a stopped box: status %d, want %d", code, http.StatusBadRequest)
	}
	if !slices.Equal(f.calls, want) {
		t.Errorf("a stopped box: calls %q", f.calls[len(want):])
	}
}
