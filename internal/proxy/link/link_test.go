package link_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
	"github.com/makethisright/cradle/internal/proxy/tunnel"
)

type dialFunc = func(context.Context) (net.Conn, error)

// transports are the ways to connect a proxy to a source. Each returns the
// source's listener, and how the proxy connects to it.
var transports = map[string]func(*testing.T) (net.Listener, dialFunc){
	"unix": func(t *testing.T) (net.Listener, dialFunc) {
		sock := filepath.Join(t.TempDir(), "link.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		return ln, func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", sock) }
	},
	"tunnel": func(t *testing.T) (net.Listener, dialFunc) {
		proxyID, relayID := identity(t), identity(t)
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := tunnel.NewServer(proxyID, map[string][32]byte{"home": relayID.Hash})
		go srv.Serve(t.Context(), tcp)
		ln := tunnel.Connect(relayID, tcp.Addr().String(), proxyID.Hash, 2)
		return ln, func(ctx context.Context) (net.Conn, error) {
			for { // until the relay is connected
				c, err := srv.Dial(ctx, "home")
				if err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "isn't connected") {
					return c, err
				}
				time.Sleep(time.Millisecond)
			}
		}
	},
}

func identity(t *testing.T) *tunnel.Identity {
	t.Helper()
	id, err := tunnel.GenerateKeyFile(filepath.Join(t.TempDir(), "key"), false)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// source has one port, whose box answers each connection with what it got, once
// that has ended.
type source struct {
	box  net.Listener
	who  chan []auth.Identity // of Pages
	fail atomic.Bool          // State
}

var webPort = link.Port{Tenant: "default", Box: "b", Name: "web", Number: 80}

func (s *source) State(context.Context) (link.State, error) {
	if s.fail.Load() {
		return link.State{}, errors.New("the database is gone")
	}
	return link.State{
		Ports:  []link.Port{webPort},
		Grants: []auth.Grant{{To: "oidc:alice", Action: auth.Open, Endpoint: "local", Tenant: "default", Box: "b"}},
		Tokens: []link.Token{{ID: "token:x", Expires: time.Unix(1e9, 0).UTC()}},
		Pages:  true,
	}, nil
}

func (s *source) Dial(_ context.Context, p link.Port) (net.Conn, error) {
	if p != webPort {
		return nil, errors.New("no such\nport")
	}
	return net.Dial("tcp", s.box.Addr().String())
}

func (s *source) Pages(_ context.Context, who []auth.Identity) (net.Conn, error) {
	s.who <- who
	return net.Dial("tcp", s.box.Addr().String())
}

func newSource(t *testing.T) *source {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				data, _ := io.ReadAll(c)
				c.Write(data)
			}()
		}
	}()
	return &source{box: ln, who: make(chan []auth.Identity, 1)}
}

func TestLink(t *testing.T) {
	for name, transport := range transports {
		t.Run(name, func(t *testing.T) {
			src := newSource(t)
			ln, dial := transport(t)
			defer ln.Close()
			go link.Serve(ln, src)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			c := link.NewClient(dial)

			want, _ := src.State(ctx)
			if got, err := c.State(ctx); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("state %+v, %v; want %+v", got, err, want)
			}
			src.fail.Store(true)
			if _, err := c.State(ctx); err == nil || err.Error() != "the database is gone" {
				t.Errorf("failed state: %v", err)
			}

			// More than fits into any buffer on the way, and an end that the
			// box sees before it answers.
			data := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
			echo := func(conn net.Conn, err error) {
				t.Helper()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, err := conn.Write(data); err != nil {
					t.Error(err)
				}
				if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
					t.Error(err)
				}
				if got, err := io.ReadAll(conn); err != nil || !bytes.Equal(got, data) {
					t.Errorf("%d bytes came back, %v; want %d", len(got), err, len(data))
				}
			}
			echo(c.Dial(ctx, webPort))
			if _, err := c.Dial(ctx, link.Port{Box: "b", Name: "ssh"}); err == nil || err.Error() != "no such port" {
				t.Errorf("dialed a port that isn't there: %v", err)
			}
			who := []auth.Identity{{ID: "token:x"}, {ID: "oidc:alice", Groups: []string{"oidc-group:dev"}}}
			echo(c.Pages(ctx, who))
			if got := <-src.who; !reflect.DeepEqual(got, who) {
				t.Errorf("pages for %v, want %v", got, who)
			}
		})
	}
}

// Over a Unix socket, the proxy gets the connection to the box itself.
func TestPassedConnection(t *testing.T) {
	src := newSource(t)
	ln, dial := transports["unix"](t)
	defer ln.Close()
	go link.Serve(ln, src)
	conn, err := link.NewClient(dial).Dial(t.Context(), webPort)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.RemoteAddr().String() != src.box.Addr().String() {
		t.Errorf("connected to %v, want %v", conn.RemoteAddr(), src.box.Addr())
	}
}

// A request that never ends is cut off, without an answer.
func TestLongRequest(t *testing.T) {
	ln, dial := transports["unix"](t)
	defer ln.Close()
	go link.Serve(ln, newSource(t))
	c, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go c.Write(bytes.Repeat([]byte("x"), 1<<20))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	// Closed, or reset because the rest wasn't read, but not a timeout.
	b, err := io.ReadAll(c)
	if len(b) != 0 || (err != nil && !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("got %q, %v; want the connection closed", b, err)
	}
}

func TestParseSite(t *testing.T) {
	for s, want := range map[string]link.Site{
		"https://Boxes.Example.com":     {Domain: "boxes.example.com", HTTPSPort: 443},
		"https://boxes.internal.:8443/": {Domain: "boxes.internal", HTTPSPort: 8443},
	} {
		if got, err := link.ParseSite(s); err != nil || got != want {
			t.Errorf("%s: %+v, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "boxes.internal", "http://boxes.internal", "https://boxes", "https://10.0.0.1", "https://boxes.internal:0", "https://boxes.internal:x", "https://a@boxes.internal", "https://boxes.internal/x"} {
		if got, err := link.ParseSite(s); err == nil {
			t.Errorf("%q is %+v", s, got)
		}
	}
}

func TestSeparate(t *testing.T) {
	for domains, ok := range map[string]bool{
		"":                         true,
		"a.test b.test":            true,
		"a.test xa.test":           true,
		"a.test a.test":            false,
		"a.test x.a.test":          false,
		"b.test x.y.a.test a.test": false,
	} {
		var sites []link.Site
		for d := range strings.FieldsSeq(domains) {
			sites = append(sites, link.Site{Domain: d})
		}
		if err := link.Separate(sites); (err == nil) != ok {
			t.Errorf("%q: %v", domains, err)
		}
	}
}
