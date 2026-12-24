package mapping

import (
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/render"
)

func TestMap(t *testing.T) {
	vip := netip.MustParseAddr("198.18.0.1")
	injector := netip.MustParseAddr("198.18.0.2")
	public := netip.MustParseAddr("140.82.0.1")
	data, err := json.Marshal(dns.Zone{Clients: []dns.Client{{
		Names:  map[string]netip.Addr{"api.example.com.": injector},
		Mapped: map[string]dns.Mapped{"github.com.": {VIP: vip, Exit: "mullvad"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h := &Helper{File: filepath.Join(dir, "zone.json")}
	if err := os.WriteFile(h.File, data, 0o644); err != nil {
		t.Fatal(err)
	}
	var ran []render.Step
	var execErr error
	h.Exec = func(s render.Step) error { ran = append(ran, s); return execErr }

	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error)
	go func() { served <- h.Serve(l) }()
	conn, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(conn)

	if err := c.Map(vip, public); err != nil {
		t.Error(err)
	}
	if len(ran) != 1 || !strings.Contains(ran[0].Stdin, "{ 198.18.0.1 : 140.82.0.1 }") {
		t.Errorf("ran %+v", ran)
	}
	for _, tc := range []struct {
		vip, addr netip.Addr
		want      string
	}{
		{vip, netip.MustParseAddr("192.168.1.1"), "not a public address"},
		{vip, netip.MustParseAddr("2001:db8::1"), "not a public address"},
		{injector, public, "not the virtual IP"},
		{netip.MustParseAddr("198.18.0.3"), public, "not the virtual IP"},
	} {
		if err := c.Map(tc.vip, tc.addr); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s to %s: %v, want %q", tc.vip, tc.addr, err, tc.want)
		}
	}
	if len(ran) != 1 {
		t.Errorf("a refused request ran %+v", ran[1:])
	}

	// An error with several lines stays one answer.
	execErr = errors.New("nft:\nno such map\n" + strings.Repeat("x", 2*maxLine))
	if err := c.Map(vip, public); err == nil || !strings.Contains(err.Error(), "nft: no such map") {
		t.Errorf("got %v", err)
	}
	execErr = nil
	if err := c.Map(vip, public); err != nil {
		t.Errorf("after an error: %v", err)
	}

	l.Close()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

// An answer that comes too late must not pass for the next request's.
func TestLostConnection(t *testing.T) {
	ours, theirs := net.Pipe()
	theirs.Close()
	c := NewClient(ours)
	for range 2 {
		if err := c.Map(netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("140.82.0.1")); !errors.Is(err, ErrLost) {
			t.Errorf("got %v, want ErrLost", err)
		}
	}
}
