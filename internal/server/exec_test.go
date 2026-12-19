package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/driver"
)

type execFakeRuntime struct {
	cmd func([]string) *exec.Cmd
}

func (f execFakeRuntime) Name() string                  { return "fake" }
func (f execFakeRuntime) Available() error              { return nil }
func (f execFakeRuntime) LinkKind() driver.LinkKind     { return driver.Tap }
func (f execFakeRuntime) Start(*driver.Machine) error   { return nil }
func (f execFakeRuntime) Stop(*driver.Machine) error    { return nil }
func (f execFakeRuntime) Running(*driver.Machine) bool  { return true }
func (f execFakeRuntime) Cleanup(*driver.Machine) error { return nil }
func (f execFakeRuntime) Command(_ *driver.Machine, a []string) (*exec.Cmd, error) {
	return f.cmd(a), nil
}
func (f execFakeRuntime) Dial(*driver.Machine, netip.AddrPort) (net.Conn, error) {
	return nil, nil
}
func (f execFakeRuntime) Metrics(*driver.Machine) (api.Metrics, error) {
	return api.Metrics{}, driver.ErrNoMetrics
}

func TestExecDisconnectEndsHandler(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "silent command", args: []string{"sleep", "60"}},
		{name: "active output", args: []string{"sh", "-c", "while true; do echo hi; done"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startFakeBox(t, execFakeRuntime{cmd: func(args []string) *exec.Cmd {
				return exec.Command(args[0], args[1:]...)
			}})
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				s.Handler().ServeHTTP(w, r)
			}))
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(api.Exec{Args: tt.args, Root: true})
			req, _ := http.NewRequest("POST", srv.URL+"/v1/boxes/a/exec", bytes.NewReader(body))
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", api.ExecUpgrade)
			if err := req.Write(conn); err != nil {
				conn.Close()
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				conn.Close()
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				conn.Close()
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}
			conn.Close()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("exec handler did not exit after client disconnected")
			}
		})
	}
}
