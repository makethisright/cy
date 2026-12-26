// Package server is the cradle daemon's API, except for what plugins add to
// it. It also still has the exposed ports, the tokens, the access requests, and
// export and import, which become plugins or part of the core (see
// docs/specs/separable-features.md). See package api for the endpoints.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/net/idna"
	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/token"
	"github.com/makethisright/cradle/internal/units"
)

// Server has to be registered before it is used (see Register).
type Server struct {
	Objects   *objects.Objects
	Boxes     *boxes.Boxes
	Plugins   []core.Plugin
	State     *state.Store // for the exposed ports and the access requests
	Run       *run.Runner  // for commands, consoles, images and exports
	Systemctl units.Systemctl
	// Domain is the root domain: port p of box b answers at <p>.<b>.<Domain>.
	Domain string
	// HTTPSPort is the local proxy's, if not 443 (see proxy.AddPort).
	HTTPSPort int
	// RoutesChanged is called after every route change (the route table's Reload).
	RoutesChanged func() error
	// Tokens is what opens exposed hosts (see token.Store); the proxy
	// picks up changes by itself.
	Tokens *token.Store
	// Credentials are for exports and imports.
	Credentials credential.Store

	importMu sync.Mutex // serializes imports

	endpointMu sync.RWMutex
	remotes    map[string]endpoint

	// Decider asks the tenants' decision models; nil: people decide.
	Decider Decider

	decideMu sync.Mutex // serializes decisions on requests
	waitMu   sync.Mutex
	judging  map[int64]bool // the requests that a decision model works on
	decided  chan struct{}  // closed when a request is decided or its model is done

	mcpMu  sync.Mutex
	mcpFor map[string]net.Listener // by box (see SyncMCP)
}

// Register has the core tell s about changes, and ask it for the files and the
// description of boxes.
func (s *Server) Register() {
	s.Objects.Observe(core.Observer{
		Check: s.checkChange, Remove: s.removed,
		Changed: func(*core.Event) error { return s.notifyRoutes() },
	})
	s.Boxes.AddFiles(s.boxInfo)
	s.Boxes.Describe(s.describeRoutes)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, p := range s.Plugins {
		p.Routes(mux)
	}
	mux.HandleFunc("GET /v1/tenants", httpapi.JSON(s.listTenants))
	mux.HandleFunc("POST /v1/tenants/{name}", httpapi.JSON(s.addTenant))
	mux.HandleFunc("DELETE /v1/tenants/{name}", httpapi.JSON(s.removeTenant))
	mux.HandleFunc("GET /v1/objects/{kind}", httpapi.JSON(s.listObjects))
	mux.HandleFunc("GET /v1/objects/{kind}/{name}", httpapi.JSON(s.showObject))
	mux.HandleFunc("POST /v1/objects/{kind}/{name}", httpapi.JSON(s.addObject))
	mux.HandleFunc("PATCH /v1/objects/{kind}/{name}", httpapi.JSON(s.patchObject))
	mux.HandleFunc("DELETE /v1/objects/{kind}/{name}", httpapi.JSON(s.removeObject))
	mux.HandleFunc("PUT /v1/objects/{kind}/{name}/routes", httpapi.JSON(s.attach))
	mux.HandleFunc("DELETE /v1/objects/{kind}/{name}/routes", httpapi.JSON(s.detach))
	mux.HandleFunc("GET /v1/units/{kind}/{name}", httpapi.JSON(s.unitConfig))
	mux.HandleFunc("GET /v1/boxes", httpapi.JSON(s.list))
	mux.HandleFunc("POST /v1/boxes/{name}/start", httpapi.JSON(s.unit("start")))
	mux.HandleFunc("POST /v1/boxes/{name}/stop", httpapi.JSON(s.unit("stop")))
	mux.HandleFunc("POST /v1/boxes/{name}/restart", httpapi.JSON(s.unit("restart")))
	mux.HandleFunc("PUT /v1/boxes/{name}/route", httpapi.JSON(s.expose))
	mux.HandleFunc("DELETE /v1/boxes/{name}/route", httpapi.JSON(s.unexpose))
	mux.HandleFunc("POST /v1/boxes/{name}/exec", s.exec)
	mux.HandleFunc("POST /v1/boxes/{name}/console", s.console)
	mux.HandleFunc("POST /v1/boxes/{name}/reseed", httpapi.JSON(s.reseed))
	mux.HandleFunc("GET /v1/boxes/{name}/export", s.export)
	mux.HandleFunc("POST /v1/boxes/import", httpapi.JSON(s.importBox))
	mux.HandleFunc("PUT /v1/state/{kind}/{name}", httpapi.JSON(s.report))
	mux.HandleFunc("POST /v1/images/prune", httpapi.JSON(s.prune))
	mux.HandleFunc("GET /v1/tokens", httpapi.JSON(s.listTokens))
	mux.HandleFunc("POST /v1/tokens", httpapi.JSON(s.createToken))
	mux.HandleFunc("POST /v1/tokens/{id}/expire", httpapi.JSON(s.expireToken))
	mux.HandleFunc("DELETE /v1/tokens/{id}", httpapi.JSON(s.deleteToken))
	mux.HandleFunc("GET /v1/requests", httpapi.JSON(s.listRequests))
	mux.HandleFunc("POST /v1/requests/{id}/approve", httpapi.JSON(s.decideRequest(true)))
	mux.HandleFunc("POST /v1/requests/{id}/deny", httpapi.JSON(s.decideRequest(false)))
	mux.HandleFunc("GET /v1/policies/{tenant}", httpapi.JSON(s.showPolicy))
	mux.HandleFunc("PUT /v1/policies/{tenant}", httpapi.JSON(s.setPolicy))
	mux.HandleFunc("DELETE /v1/policies/{tenant}", httpapi.JSON(s.setPolicy))
	mux.HandleFunc("GET /v1/endpoints", httpapi.JSON(func(*http.Request) (any, error) { return s.endpointStatuses(), nil }))
	mux.HandleFunc("PUT /v1/endpoints/{name}", httpapi.JSON(s.attachEndpoint))
	mux.HandleFunc("DELETE /v1/endpoints/{name}", httpapi.JSON(s.detachEndpoint))
	return logRequests(mux)
}

// statusWriter records the status code for logRequests. Unwrap keeps
// Hijack and Flush reachable through http.ResponseController.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack is only used by exec and console, which then answer 101 themselves.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.status = http.StatusSwitchingProtocols
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(sw, r)
		if r.Pattern == "PUT /v1/endpoints/{name}" && sw.status == http.StatusOK {
			return // repeated every few seconds; attachEndpoint logs changes
		}
		slog.Info("api", "method", r.Method, "path", r.URL.Path, "status", sw.status, "took", time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) routesChanged() error {
	if s.RoutesChanged != nil {
		return s.RoutesChanged()
	}
	return nil
}

func (s *Server) notifyRoutes() error {
	go s.Boxes.SyncFiles()
	return s.routesChanged()
}

func (s *Server) list(r *http.Request) (any, error) {
	return s.Boxes.List(r.URL.Query().Get("tenant"))
}

// describeRoutes adds the exposed ports to the list of boxes.
func (s *Server) describeRoutes(boxes []api.Box) error {
	routes, err := s.State.Exposed()
	if err != nil {
		return err
	}
	eps := s.activeEndpoints()
	for i := range boxes {
		b := &boxes[i]
		rt, ok := routes[b.Name]
		if !ok {
			continue
		}
		ar := &api.Route{Hosts: map[string]int{}, URLs: map[string]string{}, Ports: maps.Clone(rt.Ports), PortNames: map[string]string{}}
		for _, ep := range eps {
			forRouteHosts(ep, b.Name, rt, func(n, h string) {
				ar.Hosts[h] = rt.Ports[n]
				ar.URLs[h] = ep.url(h)
				ar.PortNames[h] = n
				if rt.Public[n] {
					ar.Public = append(ar.Public, h)
				}
				if ep.Name != proxy.LocalEdge {
					if ar.Endpoints == nil {
						ar.Endpoints = map[string]string{}
					}
					ar.Endpoints[h] = ep.Name
				}
			})
		}
		b.Route = ar
	}
	return nil
}

// report takes a supervisor's word for what its workload is doing.
func (s *Server) report(r *http.Request) (any, error) {
	if uid, ok := r.Context().Value(peerUID{}).(uint32); !ok || uid != 0 {
		return nil, httpapi.Error{Code: http.StatusForbidden, Err: errors.New("only root's supervisors report states")}
	}
	st, err := httpapi.Decode[api.State](r.Body)
	if err != nil {
		return nil, err
	}
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind != conf.KindBox || !conf.ValidFullName(name) {
		return nil, fmt.Errorf("no workload %s %s", kind, name)
	}
	s.Boxes.Report(name, st)
	return nil, nil
}

type peerUID struct{}

// ConnContext is the API server's http.Server.ConnContext: it notes the
// uid of the process on the other end of the socket, for what only root
// may do.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	raw.Control(func(fd uintptr) {
		cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || cred == nil {
		return ctx
	}
	return context.WithValue(ctx, peerUID{}, cred.Uid)
}

// unit starts or stops the box's unit; systemd does the rest.
func (s *Server) unit(verb string) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		name := r.PathValue("name")
		if err := s.hasBox(name); err != nil {
			return nil, err
		}
		return nil, s.Systemctl(verb, units.Name(conf.KindBox, name))
	}
}

// reseed asks for the box's disk to be seeded again on its next start,
// and restarts it if it runs, so that is now.
func (s *Server) reseed(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Reseed](r.Body)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if err := s.hasBox(name); err != nil {
		return nil, err
	}
	if err := s.Run.MarkReseed(name, req); err != nil {
		return nil, err
	}
	return nil, s.Systemctl("try-restart", units.Name(conf.KindBox, name))
}

func (s *Server) prune(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Prune](r.Body)
	if err != nil {
		return nil, err
	}
	ids, err := s.Run.PruneImages(req.Before)
	for _, id := range ids {
		slog.Info("pruned image", "id", id)
	}
	return api.Pruned{Images: ids}, err
}

func (s *Server) expose(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Expose](r.Body)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	var route *proxy.Route
	if err := s.Objects.View(func(st *core.State) (err error) {
		route, err = s.addRoute(st, name, req)
		return err
	}); err != nil {
		return nil, err
	}
	if err := s.notifyRoutes(); err != nil {
		return nil, err
	}
	return s.exposed(name, route), nil
}

func setPortEdges(edges map[string][]string, port string, list []string) {
	if norm := token.NormalizeEdges(list); len(norm) > 0 {
		edges[port] = norm
	} else {
		delete(edges, port)
	}
}

// addRoute adds req's ports to the box's route, or changes them, and
// leaves the route's other ports as they were. It runs in Objects.View.
func (s *Server) addRoute(st *core.State, name string, req api.Expose) (*proxy.Route, error) {
	if _, err := st.Box(name); err != nil {
		return nil, err
	}
	if req.Public && len(req.Ports) == 0 {
		return nil, errors.New("--public needs the ports to make public, as <name>=<port>")
	}
	for _, e := range req.Edges {
		if !conf.ValidName(e) {
			return nil, fmt.Errorf("invalid edge name %q", e)
		}
	}
	routes, err := s.State.Exposed()
	if err != nil {
		return nil, err
	}
	old := routes[name]
	ports := map[string]int{}
	if img := s.Run.Image(name); img != nil {
		maps.Copy(ports, img.Expose)
	}
	maps.Copy(ports, old.Ports)
	maps.Copy(ports, req.Ports)
	if len(ports) == 0 {
		return nil, errors.New("no ports given, and the image exposes none")
	}
	if err := s.checkPorts(name, ports); err != nil {
		return nil, err
	}
	public := map[string]bool{}
	maps.Copy(public, old.Public)
	for n := range req.Ports {
		if req.Public {
			public[n] = true
		} else {
			delete(public, n)
		}
	}
	edges := map[string][]string{}
	for n, es := range old.Edges {
		if _, ok := ports[n]; ok && len(es) > 0 {
			edges[n] = slices.Clone(es)
		}
	}
	switch {
	case len(req.Edges) > 0 || len(req.Ports) > 0:
		targets := req.Ports
		if len(targets) == 0 {
			targets = ports
		}
		for n := range targets {
			setPortEdges(edges, n, req.Edges)
		}
	default:
		for n := range ports {
			setPortEdges(edges, n, append(slices.Clone(old.PortEdges(n)), proxy.LocalEdge))
		}
	}
	route := &proxy.Route{Ports: ports, Public: public, Edges: edges}
	if err := s.State.SaveExposed(name, route); err != nil {
		return nil, err
	}
	slog.Info("exposed route", "box", name, "ports", ports, "public", slices.Sorted(maps.Keys(public)), "edges", edges)
	return route, nil
}

// checkPorts fails unless box name can expose ports.
func (s *Server) checkPorts(name string, ports map[string]int) error {
	for n, p := range ports {
		if !conf.ValidName(n) {
			return fmt.Errorf("invalid port name %q", n)
		}
		if p < 1 || p > 65535 {
			return fmt.Errorf("%s: need a port between 1 and 65535", n)
		}
		// autocert only serves hosts that pass the same check (no "--" in
		// positions 3 and 4, no trailing hyphen).
		h := proxy.Host(n, name, s.Domain)
		if _, err := idna.Lookup.ToASCII(h); err != nil {
			return fmt.Errorf("%s can't get a certificate: %w", h, err)
		}
	}
	return nil
}

// exposed is what expose answers: every host across active endpoints, with
// how many live tokens open it, and whether it takes none.
func (s *Server) exposed(name string, r *proxy.Route) *api.Exposed {
	toks, _ := s.Tokens.List()
	now := time.Now()
	e := &api.Exposed{Hosts: map[string]api.Host{}}
	for _, ep := range s.activeEndpoints() {
		forRouteHosts(ep, name, *r, func(n, host string) {
			h := api.Host{URL: ep.url(host), Port: r.Ports[n], Public: r.Public[n], Endpoint: ep.Name}
			for _, t := range toks {
				if t.Live(now) && t.ForEdge(ep.Name) && t.Covers(conf.TenantOf(name), name, n) {
					h.Tokens++
				}
			}
			e.Hosts[host] = h
		})
	}
	return e
}

// unexpose removes the ports named in ?port= from the box's route, with
// their port tokens, or the whole route if none are named. With ?edge=,
// only those endpoints are removed from the selected ports; a port with
// no remaining endpoints is removed completely.
func (s *Server) unexpose(r *http.Request) (any, error) {
	q := r.URL.Query()
	if err := s.Objects.View(func(*core.State) error {
		return s.removePorts(r.PathValue("name"), q["port"], q["edge"])
	}); err != nil {
		return nil, err
	}
	return nil, s.notifyRoutes()
}

// removePorts runs while nothing else changes the exposed ports: in
// Objects.View, or while an object is removed.
func (s *Server) removePorts(name string, names, edges []string) error {
	routes, err := s.State.Exposed()
	if err != nil {
		return err
	}
	route, ok := routes[name]
	if !ok {
		return fmt.Errorf("%s is not exposed", name)
	}
	for _, n := range names {
		if _, ok := route.Ports[n]; !ok {
			return fmt.Errorf("%s has no port named %q", name, n)
		}
	}
	targets := names
	if len(targets) == 0 {
		targets = slices.Collect(maps.Keys(route.Ports))
	}
	for _, n := range targets {
		var keep []string
		if len(edges) > 0 {
			for _, e := range route.PortEdges(n) {
				if !slices.Contains(edges, e) {
					keep = append(keep, e)
				}
			}
		}
		if len(keep) == 0 {
			delete(route.Ports, n)
			delete(route.Public, n)
			delete(route.Edges, n)
		} else {
			if route.Edges == nil {
				route.Edges = map[string][]string{}
			}
			setPortEdges(route.Edges, n, keep)
		}
	}
	keep := slices.Collect(maps.Keys(route.Ports))
	// Tokens first, so a failure leaves the route to try again with.
	if n, err := s.Tokens.DropPorts(name, keep); err != nil {
		return err
	} else if n > 0 {
		slog.Info("deleted port tokens", "box", name, "count", n, "kept_ports", keep)
	}
	saved := &route
	if len(route.Ports) == 0 {
		saved = nil
	}
	if err := s.State.SaveExposed(name, saved); err != nil {
		return err
	}
	slog.Info("unexposed", "box", name, "ports", names, "edges", edges, "left", slices.Sorted(maps.Keys(route.Ports)))
	return nil
}

// command returns a command that runs args inside the running box; start
// it with a terminal on its stdio. It runs as the image's login user, if
// it named one, unless root is set, with TERM set to term if given.
func (s *Server) command(name string, args []string, root bool, term string) (*exec.Cmd, error) {
	if err := s.hasBox(name); err != nil {
		return nil, err
	}
	rt, m := s.Run.Running(name)
	if rt == nil {
		return nil, fmt.Errorf("%s is not running", name)
	}
	if img := s.Run.Image(name); img != nil && img.User != "" && !root {
		// A login shell, so the user's HOME, profile and MOTD apply. With
		// -c, runuser starts a new session, which would leave the shell
		// without a controlling terminal (no job control); --pty gives it one.
		args = []string{"runuser", "--pty", "-l", img.User, "-c", sh.Quote(args)}
	}
	if term != "" {
		// runuser -l keeps TERM.
		args = append([]string{"env", "TERM=" + term}, args...)
	}
	return rt.Command(m, args)
}

// exec runs a command on a pty in the box, then switches the connection to
// raw terminal bytes in both directions until the command exits.
// TODO: window resizes after start, exit status.
func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	var req api.Exec
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	cmd, err := s.command(name, req.Args, req.Root, req.Term)
	if err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	defer tty.Close()
	slog.Info("exec started", "box", name, "args", req.Args, "root", req.Root, "pid", cmd.Process.Pid)

	conn, buf, err := upgrade(w, api.ExecUpgrade)
	if err != nil {
		cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	defer conn.Close()

	var outDone atomic.Bool
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		io.Copy(tty, buf) // client keystrokes; ends when the conn closes
		if !outDone.Load() {
			cmd.Process.Kill()
		}
	}()
	_, copyErr := io.Copy(conn, tty) // command output; ends when the command exits
	outDone.Store(true)
	conn.Close()
	<-inDone
	if copyErr != nil && !errors.Is(copyErr, syscall.EIO) {
		cmd.Process.Kill()
	}
	err = cmd.Wait()
	slog.Info("exec ended", "box", name, "pid", cmd.Process.Pid, "err", err)
}

// upgrade takes over the connection and answers 101 with token.
func upgrade(w http.ResponseWriter, token string) (net.Conn, *bufio.ReadWriter, error) {
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", token)
	if err := buf.Flush(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, buf, nil
}

// console streams the tail of the box's console log, then follows it, and
// writes what the client types into the console's input FIFO. When
// nothing reads that FIFO (a stopped box) it is output only.
func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.hasBox(name); err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	logPath, inPath := s.Run.Console(name)
	log, err := os.Open(logPath)
	if err != nil {
		httpapi.Reply(w, nil, fmt.Errorf("%s has no console output yet", name))
		return
	}
	defer log.Close()
	if fi, err := log.Stat(); err == nil {
		log.Seek(max(0, fi.Size()-16<<10), io.SeekStart)
	}
	// Non-blocking, so this fails instead of hanging when nobody reads the
	// FIFO or it doesn't exist.
	var in io.Writer = io.Discard
	if f, err := os.OpenFile(inPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		defer f.Close()
		in = f
	}

	io.Copy(io.Discard, r.Body) // so a request body isn't taken for keystrokes
	conn, buf, err := upgrade(w, api.ConsoleUpgrade)
	if err != nil {
		return
	}
	defer conn.Close()
	if in == io.Discard {
		fmt.Fprintf(conn, "[output only: %s is stopped]\r\n", name)
	}
	slog.Info("console attached", "box", name)
	defer slog.Info("console detached", "box", name)

	done := make(chan struct{})
	go func() {
		io.Copy(in, buf) // ends when the client detaches
		close(done)
	}()
	p := make([]byte, 32<<10)
	for {
		n, err := log.Read(p)
		if n > 0 {
			if _, err := conn.Write(p[:n]); err != nil {
				return
			}
		}
		if err == io.EOF {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
			}
		} else if err != nil {
			return
		}
	}
}
