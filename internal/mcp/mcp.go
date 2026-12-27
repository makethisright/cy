package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

// What a box can use of the daemon through its MCP server. A box is
// untrusted.
const (
	mcpSessions   = 16
	mcpCalls      = 32        // at a time
	mcpLine       = 256 << 10 // bytes
	mcpBytesPerS  = 256 << 10
	mcpWriteLimit = 10 * time.Second // for the box to read an answer

	maxWait       = 50 * time.Second // shorter than an MCP client's usual limit of a minute
	shownRequests = 20
)

const mcpInstructions = `This box reaches only the DNS names that its network has routes for. If a connection or a DNS lookup fails, call list_access to see the routes. To reach another name, call request_access. A person approves it.`

// sync serves the MCP server of every running box on a socket that only that
// box connects to, and closes those of the others. It returns false if it has to
// be tried again.
func (p *Plugin) sync() bool {
	st, err := p.objects.Load()
	if err != nil {
		slog.Error("MCP servers", "error", err)
		return false
	}
	boxes, ok := st.Config.Boxes, true
	for name, ln := range p.servers {
		// The socket goes with the box's run directory, so a box that
		// restarted has none.
		_, err := os.Lstat(ln.Addr().String())
		if boxes[name] == nil || p.boxes.State(name).Phase != api.Running || err != nil {
			ln.Close()
			delete(p.servers, name)
		}
	}
	for name := range boxes {
		if p.servers[name] != nil || p.boxes.State(name).Phase != api.Running {
			continue
		}
		ln, err := p.boxes.Listen(name, agent.MCPPort)
		if errors.Is(err, core.ErrNotRunning) {
			continue
		}
		if err != nil {
			slog.Error("MCP server", "box", name, "error", err)
			ok = false
			continue
		}
		p.servers[name] = ln
		go p.serveMCP(name, ln)
	}
	return ok
}

func (p *Plugin) closeAll() {
	for name, ln := range p.servers {
		ln.Close()
		delete(p.servers, name)
	}
}

func (p *Plugin) serveMCP(box string, ln net.Listener) {
	srv := p.mcpServer(box)
	limit := rate.NewLimiter(mcpBytesPerS, mcpBytesPerS)
	sessions := make(chan struct{}, mcpSessions)
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			slog.Error("MCP server", "box", box, "error", err)
			time.Sleep(time.Second)
			continue
		}
		select {
		case sessions <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-sessions }()
			defer c.Close()
			gc := &guestConn{c, limit}
			if err := srv.Run(context.Background(), &sdk.IOTransport{Reader: gc, Writer: gc, MaxLineLength: mcpLine}); err != nil {
				slog.Debug("MCP session ended", "box", box, "error", err)
			}
		}()
	}
}

// guestConn limits how fast a box sends, and how long it lets the daemon wait
// to send.
type guestConn struct {
	net.Conn
	limit *rate.Limiter
}

func (c *guestConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:min(len(p), mcpBytesPerS)])
	if n > 0 {
		c.limit.WaitN(context.Background(), n)
	}
	return n, err
}

func (c *guestConn) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(mcpWriteLimit))
	return c.Conn.Write(p)
}

type noArgs struct{}

type requestArgs struct {
	Names   []string `json:"names" jsonschema:"full DNS names, such as api.example.com; no wildcards, addresses, ports or URLs"`
	Reason  string   `json:"reason" jsonschema:"what the names are needed for; a person decides by it"`
	Service string   `json:"service,omitempty" jsonschema:"the service, from list_access, that traffic to the names goes through; leave it out for the network's usual exit"`
}

type checkArgs struct {
	ID          int64 `json:"id" jsonschema:"the request's ID"`
	WaitSeconds int   `json:"wait_seconds,omitempty" jsonschema:"how long to wait for a decision, up to 50"`
}

type accessResult struct {
	Network  string          `json:"network"`
	Routes   []routeTo       `json:"routes" jsonschema:"what the box reaches, and through which service"`
	Services []string        `json:"services" jsonschema:"the services that request_access takes"`
	Requests []requestResult `json:"requests" jsonschema:"this box's last requests, newest first"`
}

type requestResult struct {
	ID      int64    `json:"id"`
	Status  string   `json:"status" jsonschema:"pending, approved or denied"`
	Names   []string `json:"names"`
	Service string   `json:"service"`
	Reason  string   `json:"reason"`
	By      string   `json:"decided_by,omitempty"`
	Note    string   `json:"note,omitempty" jsonschema:"why an approval failed"`
	URL     string   `json:"url,omitempty" jsonschema:"where a person approves it"`
	Next    string   `json:"next,omitempty" jsonschema:"what to do now"`
}

func toResult(r api.Request) requestResult {
	v := requestResult{
		ID: r.ID, Status: r.Status, Names: r.Names, Service: conf.NameOf(r.Service),
		Reason: r.Reason, By: r.By, Note: r.Note, URL: r.URL,
	}
	switch r.Status {
	case api.Pending:
		v.Next = "Give the url to your user, who has to open it and approve. Then call check_request with this id."
		if r.URL == "" {
			v.Next = fmt.Sprintf("Ask your user to run `cradle request approve %d` on the host. Then call check_request with this id.", r.ID)
		}
	case api.Approved:
		v.Next = "The names resolve now, unless a route was removed since. Try again."
	case api.Denied:
		v.Next = "Don't request the same again. Do it another way, or tell your user."
	}
	return v
}

// mcpServer is the MCP server of box.
func (p *Plugin) mcpServer(box string) *sdk.Server {
	srv := sdk.NewServer(&sdk.Implementation{Name: "cradle", Version: "1"}, &sdk.ServerOptions{Instructions: mcpInstructions})
	calls := make(chan struct{}, mcpCalls)

	addTool(srv, calls, &sdk.Tool{
		Name:        "list_access",
		Description: "Shows which DNS names this box reaches and through which services, and its last requests.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, noArgs) (accessResult, error) { return p.accessOf(box) })

	addTool(srv, calls, &sdk.Tool{
		Name:        "request_access",
		Description: "Requests access to DNS names for this box's network. Returns a link for a person to approve at.",
	}, func(_ context.Context, in requestArgs) (requestResult, error) {
		r, err := p.ask(box, in.Names, in.Service, in.Reason)
		if err != nil {
			return requestResult{}, err
		}
		return toResult(r), nil
	})

	addTool(srv, calls, &sdk.Tool{
		Name:        "check_request",
		Description: "Shows a request of this box, and can wait until it is decided.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, in checkArgs) (requestResult, error) {
		// The same error for another box's request, which this one mustn't see.
		if r, err := p.store.request(in.ID); err != nil || r.Box != box {
			return requestResult{}, fmt.Errorf("this box has no request %d", in.ID)
		}
		wait := time.Duration(min(max(in.WaitSeconds, 0), int(maxWait.Seconds()))) * time.Second
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		r, err := p.await(ctx, in.ID)
		return toResult(r), err
	})
	return srv
}

// addTool adds a tool that fails while calls is full.
func addTool[In, Out any](srv *sdk.Server, calls chan struct{}, t *sdk.Tool, fn func(context.Context, In) (Out, error)) {
	sdk.AddTool(srv, t, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		select {
		case calls <- struct{}{}:
			defer func() { <-calls }()
		default:
			var none Out
			return nil, none, errors.New("too many calls at a time; try again later")
		}
		out, err := fn(ctx, in)
		return nil, out, err
	})
}

func (p *Plugin) accessOf(box string) (accessResult, error) {
	st, err := p.objects.Load()
	if err != nil {
		return accessResult{}, err
	}
	b, err := st.Box(box)
	if err != nil {
		return accessResult{}, err
	}
	c := st.Config
	requests, err := p.store.requests()
	if err != nil {
		return accessResult{}, err
	}
	out := accessResult{
		Network: conf.NameOf(b.Network), Routes: routesOf(c.Networks[b.Network]),
		Services: []string{conf.DirectService}, Requests: []requestResult{},
	}
	for name := range c.Services {
		if short := conf.NameOf(name); conf.TenantOf(name) == conf.TenantOf(box) && short != conf.DirectService {
			out.Services = append(out.Services, short)
		}
	}
	slices.Sort(out.Services)
	for _, r := range requests {
		if r.Box != box {
			continue
		}
		v := toResult(p.withURL(r))
		v.Next = ""
		if out.Requests = append(out.Requests, v); len(out.Requests) == shownRequests {
			break
		}
	}
	return out, nil
}
