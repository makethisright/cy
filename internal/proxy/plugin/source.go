package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/link"
)

// Sources returns what the proxy of each endpoint gets, by the endpoint's name.
// Only that of Options.Pages gets pages.
func (p *Plugin) Sources(pages http.Handler) map[string]link.Source {
	out := map[string]link.Source{}
	for i, e := range p.endpoints {
		src := &source{Plugin: p, endpoint: e}
		if p.pages == &p.endpoints[i] {
			src.pages = pages
		}
		out[e.Name] = src
	}
	return out
}

type source struct {
	*Plugin
	endpoint Endpoint
	pages    http.Handler // nil: none
}

func (s *source) State(context.Context) (link.State, error) {
	out := link.State{Pages: s.pages != nil}
	st, err := s.objects.Load()
	if err != nil {
		return out, err
	}
	for _, r := range st.Exposed("") {
		if _, err := st.Box(r.To.Name); err == nil && s.endpoint.has(r) {
			out.Ports = append(out.Ports, link.Port{Tenant: r.Tenant(), Box: r.To.Name, Name: r.Name, Number: uint16(r.To.Port), Public: r.Public})
		}
	}
	toks, gs, err := s.grants.List()
	if err != nil {
		return out, err
	}
	used := map[string]bool{} // the identities with a grant here
	for _, g := range gs {
		if g.Endpoint != s.endpoint.Name || !auth.Live(g.Expires) || g.Action != auth.Open && s.pages == nil {
			continue
		}
		used[g.To] = true
		if g.Action == auth.Open {
			out.Grants = append(out.Grants, g.Grant)
		}
	}
	for _, t := range toks {
		if used[t.Identity] {
			out.Tokens = append(out.Tokens, link.Token{ID: t.Identity, Expires: t.Expires})
		}
	}
	return out, nil
}

func (s *source) Dial(_ context.Context, p link.Port) (net.Conn, error) {
	st, err := s.objects.Load()
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(st.Exposed(p.Box), func(r core.Rule) bool {
		return s.endpoint.has(r) && r.Name == p.Name && r.To.Port == int(p.Number) && (r.Public || !p.Public)
	}) {
		return nil, fmt.Errorf("endpoint %s doesn't serve port %s=%d of box %s", s.endpoint.Name, p.Name, p.Number, p.Box)
	}
	return s.boxes.Dial(p.Box, p.Number)
}

// Pages serves one connection for who. It is a Unix socket, so that it can be
// passed to the proxy.
func (s *source) Pages(_ context.Context, who []auth.Identity) (net.Conn, error) {
	if s.pages == nil {
		return nil, fmt.Errorf("endpoint %s has no pages", s.endpoint.Name)
	}
	theirs, ours, err := socketpair()
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           s.pages,
		BaseContext:       func(net.Listener) context.Context { return context.WithValue(context.Background(), whoKey{}, who) },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	ln := make(oneConn, 1)
	ln <- ours
	close(ln)
	if err := srv.Serve(ln); !errors.Is(err, net.ErrClosed) {
		slog.Error("serving a page", "error", err)
	}
	return theirs, nil
}

type whoKey struct{}

// Approver returns who sent r, a request to the pages, by each tenant that they
// have a grant to approve for.
func (p *Plugin) Approver(r *http.Request) (map[string]string, error) {
	return p.allowed(r, auth.Approve)
}

// Admin returns who sent r, a request to the pages, by each tenant that they
// have an admin grant for.
func (p *Plugin) Admin(r *http.Request) (map[string]string, error) {
	return p.allowed(r, auth.Admin)
}

// Endpoints returns the configured endpoint names in priority order.
func (p *Plugin) Endpoints() []string {
	out := make([]string, len(p.endpoints))
	for i, e := range p.endpoints {
		out[i] = e.Name
	}
	return out
}

// Allowed returns the caller identity for each tenant where they hold a live
// grant for action.
func (p *Plugin) Allowed(r *http.Request, action string) (map[string]string, error) {
	return p.allowed(r, action)
}

// allowed returns the caller identity for each tenant where they hold a live
// grant for action.
func (p *Plugin) allowed(r *http.Request, action string) (map[string]string, error) {
	ids, _ := r.Context().Value(whoKey{}).([]auth.Identity)
	toks, gs, err := p.grants.List()
	if err != nil {
		return nil, err
	}
	by := map[string]string{}
	for _, g := range gs {
		who, ok := g.Holder(ids)
		if ok && g.Action == action && p.forPages(g) && auth.Live(g.Expires) {
			by[g.Tenant] = holder(who.ID, toks)
		}
	}
	return by, nil
}

// URL is where visitors find path of the pages. It is empty if there are none.
func (p *Plugin) URL(path string) string {
	if p.pages == nil {
		return ""
	}
	return p.pages.URL(p.pages.Domain, path)
}

// oneConn is a net.Listener with the connection that it is sent.
type oneConn chan net.Conn

func (l oneConn) Accept() (net.Conn, error) {
	if c, ok := <-l; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}

func (oneConn) Close() error   { return nil }
func (oneConn) Addr() net.Addr { return &net.UnixAddr{Net: "unix"} }

func socketpair() (a, b net.Conn, err error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	conn := func(fd int) (net.Conn, error) {
		f := os.NewFile(uintptr(fd), "pages")
		defer f.Close()
		return net.FileConn(f) // its own copy of the fd
	}
	a, errA := conn(fds[0])
	b, errB := conn(fds[1])
	if err := errors.Join(errA, errB); err != nil {
		if a != nil {
			a.Close()
		}
		if b != nil {
			b.Close()
		}
		return nil, nil, err
	}
	return a, b, nil
}

var (
	_ core.Plugin = (*Plugin)(nil)
	_ link.Source = (*source)(nil)
)
