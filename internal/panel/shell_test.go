package panel

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/net/websocket"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/firewall"
)

type shellBoxes struct {
	core.Boxes
	cmd func(box string, args []string, root bool, term string) (*exec.Cmd, error)
}

func (s *shellBoxes) Command(box string, args []string, root bool, term string) (*exec.Cmd, error) {
	return s.cmd(box, args, root, term)
}

func TestBoxShell(t *testing.T) {
	objs, bx, _ := testPanel(t, admins{"default"})
	sb := &shellBoxes{
		Boxes: bx,
		cmd: func(_ string, _ []string, _ bool, _ string) (*exec.Cmd, error) {
			return exec.Command("/bin/sh", "-c", "read line; printf 'got:%s\\n' \"$line\""), nil
		},
	}
	mux := http.NewServeMux()
	New(objs, &firewall.Firewall{Objects: objs}, objs, sb, admins{"default"}, nil, nil).Routes(nil, mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Other tenant's box is refused.
	if resp, err := http.Get(srv.URL + Path + "/boxes/other.acme/shell"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong tenant: err=%v status=%v", err, resp)
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + Path + "/boxes/web/shell"
	ws, err := websocket.Dial(wsURL, "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	if err := websocket.JSON.Send(ws, shellClientMsg{Type: "open", Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	var ready shellServerMsg
	if err := websocket.JSON.Receive(ws, &ready); err != nil || ready.Type != "ready" || ready.Pid <= 0 {
		t.Fatalf("ready = %+v, err = %v", ready, err)
	}
	if err := websocket.JSON.Send(ws, shellClientMsg{Type: "resize", Cols: 100, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	if err := websocket.JSON.Send(ws, shellClientMsg{Type: "input", Data: "hello\n"}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	for {
		var msg shellServerMsg
		if err := websocket.JSON.Receive(ws, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == "output" {
			out.WriteString(msg.Data)
		}
		if msg.Type == "exit" {
			if msg.Code == nil || *msg.Code != 0 {
				t.Fatalf("exit code = %v, out = %q", msg.Code, out.String())
			}
			break
		}
	}
	if !strings.Contains(out.String(), "got:hello") {
		t.Fatalf("output = %q, want got:hello", out.String())
	}
}
