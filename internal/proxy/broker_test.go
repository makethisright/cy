package proxy

import (
	"context"
	"net"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/makethisright/cy/internal/api"
)

func listenTestUnix(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "broker.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln, sock
}

func TestEdgeBrokerAttachDetach(t *testing.T) {
	ln, sock := listenTestUnix(t)
	var attached api.EdgeAttach
	var attachedEdge, detachedEdge string
	ctrl := EdgeController{
		Attach: func(edge string, req api.EdgeAttach) error {
			attachedEdge, attached = edge, req
			return nil
		},
		Detach: func(edge string) error {
			detachedEdge = edge
			return nil
		},
	}
	go ServeEdgeBroker(ln, func(string) (*Table, error) { return &Table{}, nil }, nil, ctrl)

	b := &UnixBroker{Socket: sock, Edge: "west"}
	want := api.EdgeAttach{Domain: "west.test", Hosts: map[string]string{"a/web": "web.a.west.test"}, Sessions: 2}
	if err := b.Attach(context.Background(), want); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if attachedEdge != "west" || !reflect.DeepEqual(attached, want) {
		t.Errorf("attached %q %+v, want west %+v", attachedEdge, attached, want)
	}
	if err := b.Detach(context.Background()); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if detachedEdge != "west" {
		t.Errorf("detached %q, want west", detachedEdge)
	}
}

func TestProxyBrokerRejectsAttachDetach(t *testing.T) {
	ln, sock := listenTestUnix(t)
	go ServeBroker(ln, &Table{}, nil)

	b := &UnixBroker{Socket: sock, Edge: "west"}
	if err := b.Attach(context.Background(), api.EdgeAttach{Domain: "west.test"}); err == nil {
		t.Error("expected Attach on proxy broker to fail")
	}
	if err := b.Detach(context.Background()); err == nil {
		t.Error("expected Detach on proxy broker to fail")
	}
}
