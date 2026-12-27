package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/driver"
)

// listenRuntime runs the boxes in up, whose sockets are in dir.
type listenRuntime struct {
	driver.Runtime
	dir string
	up  map[string]bool
	err error // what Listen fails with
}

func (r *listenRuntime) Running(m *driver.Machine) bool { return r.up[m.Name] }
func (r *listenRuntime) path(box string, port uint32) string {
	return filepath.Join(r.dir, fmt.Sprintf("%s_%d", box, port))
}
func (r *listenRuntime) Listen(m *driver.Machine, port uint32) (net.Listener, error) {
	if r.err != nil {
		return nil, r.err
	}
	return net.Listen("unix", r.path(m.Name, port))
}
func (r *listenRuntime) WriteFile(*driver.Machine, string, os.FileMode, os.FileMode, []byte) error {
	return nil
}

// mcpBoxes is a daemon whose boxes a and b run, with their MCP servers.
func mcpBoxes(t *testing.T) (*daemon, *listenRuntime) {
	t.Helper()
	d := newDaemon(t, "known.com service:direct")
	dir, err := os.MkdirTemp("", "cradle") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	rt := &listenRuntime{dir: dir, up: map[string]bool{"a": true, "b": true}}
	d.run.Runtime = rt
	d.sync()
	t.Cleanup(func() {
		for _, ln := range d.servers {
			ln.Close()
		}
	})
	return d, rt
}

// connect is an MCP client in box.
func connect(t *testing.T, rt *listenRuntime, box string) *sdk.ClientSession {
	t.Helper()
	c, err := net.Dial("unix", rt.path(box, 53))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test"}, nil).Connect(t.Context(), &sdk.IOTransport{Reader: c, Writer: c}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// tool calls a tool, and returns its error, if it failed.
func tool[T any](t *testing.T, cs *sdk.ClientSession, name string, args any) (out T, failed string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		return out, res.Content[0].(*sdk.TextContent).Text
	}
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out, ""
}

func TestMCP(t *testing.T) {
	d, rt := mcpBoxes(t)
	a, b := connect(t, rt, "a"), connect(t, rt, "b")

	list, failed := tool[accessResult](t, a, "list_access", nil)
	if failed != "" || list.Network != "dev" || len(list.Routes) != 1 || list.Routes[0] != (routeTo{"known.com", "direct"}) || strings.Join(list.Services, " ") != "api direct vpn" {
		t.Errorf("%+v, %s", list, failed)
	}

	r, failed := tool[requestResult](t, a, "request_access", requestArgs{Names: []string{"new.com"}, Reason: "tests"})
	if failed != "" || r.Status != api.Pending || r.Service != "direct" || r.URL != "https://x.test/__cradle/requests/1" || !strings.Contains(r.Next, "check_request") {
		t.Errorf("%+v, %s", r, failed)
	}
	if _, failed := tool[requestResult](t, a, "request_access", requestArgs{Names: []string{"known.com"}, Reason: "tests"}); !strings.Contains(failed, "already has a route") {
		t.Errorf("failed with %q", failed)
	}
	// A box sees its own requests only.
	if _, failed := tool[requestResult](t, b, "check_request", checkArgs{ID: r.ID}); !strings.Contains(failed, "no request 1") {
		t.Errorf("b sees it: %q", failed)
	}
	if list, _ := tool[accessResult](t, b, "list_access", nil); len(list.Requests) != 0 {
		t.Errorf("b sees %+v", list.Requests)
	}
	if got, _ := tool[requestResult](t, a, "check_request", checkArgs{ID: r.ID}); got.Status != api.Pending {
		t.Errorf("%+v", got)
	}

	// check_request ends with the decision, not with its time.
	go func() {
		time.Sleep(50 * time.Millisecond)
		d.decide(r.ID, true, "me")
	}()
	start := time.Now()
	if got, failed := tool[requestResult](t, a, "check_request", checkArgs{ID: r.ID, WaitSeconds: 15}); got.Status != api.Approved || time.Since(start) > 10*time.Second {
		t.Errorf("%+v, %s after %s", got, failed, time.Since(start))
	}
	if list, _ := tool[accessResult](t, a, "list_access", nil); len(list.Routes) != 2 || len(list.Requests) != 1 || list.Requests[0].By != "me" {
		t.Errorf("%+v", list)
	}
}

func TestMCPLimits(t *testing.T) {
	_, rt := mcpBoxes(t)
	for range mcpSessions {
		connect(t, rt, "a")
	}
	c, err := net.Dial("unix", rt.path("a", 53))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if n, err := c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Errorf("one more session: read %d, %v", n, err)
	}
	connect(t, rt, "b") // has its own limit
}

// The servers follow the boxes: one that stopped or is gone has none, and
// one that restarted gets a new socket.
func TestSync(t *testing.T) {
	d, rt := mcpBoxes(t)
	answers := func(box string) bool {
		c, err := net.Dial("unix", rt.path(box, 53))
		if err == nil {
			c.Close()
		}
		return err == nil
	}
	if !answers("a") || !answers("b") {
		t.Fatal("a running box has no server")
	}
	kept := d.servers["b"]
	os.Remove(rt.path("a", 53)) // as the box's run directory goes
	rt.up["a"] = false
	if d.sync(); answers("a") || d.servers["a"] != nil || d.servers["b"] != kept {
		t.Errorf("servers %v", d.servers)
	}
	rt.up["a"], rt.err = true, errors.New("boom")
	if d.sync() || d.servers["a"] != nil {
		t.Error("a failed listen isn't tried again")
	}
	rt.err = nil
	if !d.sync() || !answers("a") {
		t.Error("a restarted box has no server")
	}
	// Its VM still runs while it stops.
	bx := d.boxes.(*boxes.Boxes)
	bx.Report("a", api.State{Phase: api.Stopping})
	if !d.sync() || answers("a") || d.servers["a"] != nil {
		t.Error("a stopping box has a server")
	}
	d.change(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: "b"}}})
	if d.sync(); answers("b") {
		t.Error("a removed box has a server")
	}
}
