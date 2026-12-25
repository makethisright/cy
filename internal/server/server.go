// Package server is the cradle daemon's API. It changes the objects in the
// database and makes the host follow them: it writes their units, and asks
// systemd to start, stop and reload those. The units do the work. The server
// also reaches into boxes (exec, console), and keeps the proxy's exposed
// ports and tokens. See package api for the endpoints.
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
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/token"
	"github.com/makethisright/cradle/internal/units"
)

type Server struct {
	State  *state.Store
	Run    *run.Runner // to see what runs, and reach boxes
	Units  string      // where the units go: units.Dir
	Zones  string      // where the resolvers' zones go: dns.Dir
	Cradle string      // the binary that the units run
	// Domain is the root domain: port p of box b answers at <p>.<b>.<Domain>.
	Domain string
	// HTTPSPort is the local proxy's, if not 443 (see proxy.AddPort).
	HTTPSPort int
	// RoutesChanged is called after every route change (the route table's Reload).
	RoutesChanged func() error
	// Tokens is what opens exposed hosts (see token.Store); the proxy
	// picks up changes by itself.
	Tokens *token.Store
	// Credentials are what boxes can ask for (see SyncBoxFiles).
	Credentials credential.Store

	mu       sync.Mutex // serializes changes of exposed ports and tokens
	importMu sync.Mutex // serializes imports

	// changeMu serializes changes of objects. The units that a change starts
	// ask the API for them, so nothing that answers those may take it.
	changeMu  sync.Mutex
	reloadDue bool // systemd hasn't read the units since they changed
	// behind has the routers and services (conf.Label) that the last change
	// failed to update, with the Config they still follow.
	behind map[string]*conf.Config

	syncMu sync.Mutex // serializes SyncBoxFiles

	stateMu sync.Mutex
	states  map[string]api.State // by kind/name, as supervisors report them
	watchMu sync.Mutex
	watches map[string]*watch // by box, as PollMetrics last saw them

	// files is what SyncBoxFiles last wrote into each running box, by
	// name and path; a box that starts or stops loses its entry.
	files map[string]map[string]boxFileWrite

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

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/tenants", jsonHandler(s.listTenants))
	mux.HandleFunc("POST /v1/tenants/{name}", jsonHandler(s.addTenant))
	mux.HandleFunc("DELETE /v1/tenants/{name}", jsonHandler(s.removeTenant))
	mux.HandleFunc("GET /v1/objects/{kind}", jsonHandler(s.listObjects))
	mux.HandleFunc("GET /v1/objects/{kind}/{name}", jsonHandler(s.showObject))
	mux.HandleFunc("POST /v1/objects/{kind}/{name}", jsonHandler(s.addObject))
	mux.HandleFunc("PATCH /v1/objects/{kind}/{name}", jsonHandler(s.patchObject))
	mux.HandleFunc("DELETE /v1/objects/{kind}/{name}", jsonHandler(s.removeObject))
	mux.HandleFunc("PUT /v1/objects/{kind}/{name}/routes", jsonHandler(s.attach))
	mux.HandleFunc("DELETE /v1/objects/{kind}/{name}/routes", jsonHandler(s.detach))
	mux.HandleFunc("GET /v1/units/{kind}/{name}", jsonHandler(s.unitConfig))
	mux.HandleFunc("GET /v1/boxes", jsonHandler(s.list))
	mux.HandleFunc("POST /v1/boxes/{name}/start", jsonHandler(s.unit("start")))
	mux.HandleFunc("POST /v1/boxes/{name}/stop", jsonHandler(s.unit("stop")))
	mux.HandleFunc("POST /v1/boxes/{name}/restart", jsonHandler(s.unit("restart")))
	mux.HandleFunc("PUT /v1/boxes/{name}/route", jsonHandler(s.expose))
	mux.HandleFunc("DELETE /v1/boxes/{name}/route", jsonHandler(s.unexpose))
	mux.HandleFunc("POST /v1/boxes/{name}/exec", s.exec)
	mux.HandleFunc("POST /v1/boxes/{name}/console", s.console)
	mux.HandleFunc("POST /v1/boxes/{name}/reseed", jsonHandler(s.reseed))
	mux.HandleFunc("GET /v1/boxes/{name}/export", s.export)
	mux.HandleFunc("POST /v1/boxes/import", jsonHandler(s.importBox))
	mux.HandleFunc("GET /v1/boxes/{name}/credentials", jsonHandler(s.credentialSlots))
	mux.HandleFunc("PUT /v1/state/{kind}/{name}", jsonHandler(s.report))
	mux.HandleFunc("POST /v1/images/prune", jsonHandler(s.prune))
	mux.HandleFunc("GET /v1/credentials", jsonHandler(s.listCredentials))
	mux.HandleFunc("PUT /v1/credentials/{name}", s.setCredential)
	mux.HandleFunc("DELETE /v1/credentials/{name}", jsonHandler(s.removeCredential))
	mux.HandleFunc("GET /v1/tokens", jsonHandler(s.listTokens))
	mux.HandleFunc("POST /v1/tokens", jsonHandler(s.createToken))
	mux.HandleFunc("POST /v1/tokens/{id}/expire", jsonHandler(s.expireToken))
	mux.HandleFunc("DELETE /v1/tokens/{id}", jsonHandler(s.deleteToken))
	mux.HandleFunc("GET /v1/requests", jsonHandler(s.listRequests))
	mux.HandleFunc("POST /v1/requests/{id}/approve", jsonHandler(s.decideRequest(true)))
	mux.HandleFunc("POST /v1/requests/{id}/deny", jsonHandler(s.decideRequest(false)))
	mux.HandleFunc("GET /v1/policies/{tenant}", jsonHandler(s.showPolicy))
	mux.HandleFunc("PUT /v1/policies/{tenant}", jsonHandler(s.setPolicy))
	mux.HandleFunc("DELETE /v1/policies/{tenant}", jsonHandler(s.setPolicy))
	mux.HandleFunc("GET /v1/endpoints", jsonHandler(func(*http.Request) (any, error) { return s.endpointStatuses(), nil }))
	mux.HandleFunc("PUT /v1/endpoints/{name}", jsonHandler(s.attachEndpoint))
	mux.HandleFunc("DELETE /v1/endpoints/{name}", jsonHandler(s.detachEndpoint))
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

type httpError struct {
	code int
	err  error
}

func (e httpError) Error() string { return e.err.Error() }

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusBadRequest
		var he httpError
		if errors.As(err, &he) {
			code = he.code
		}
		w.WriteHeader(code)
		v = api.Error{Error: err.Error()}
	} else if v == nil {
		v = struct{}{}
	}
	json.NewEncoder(w).Encode(v)
}

func jsonHandler(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		reply(w, v, err)
	}
}

func decodeJSON[T any](r io.Reader) (T, error) {
	var v T
	return v, json.NewDecoder(r).Decode(&v)
}

func (s *Server) routesChanged() error {
	if s.RoutesChanged != nil {
		return s.RoutesChanged()
	}
	return nil
}

func (s *Server) notifyRoutes() error {
	go s.SyncBoxFiles()
	return s.routesChanged()
}

func (s *Server) list(r *http.Request) (any, error) {
	c, _, err := s.State.Load()
	if err != nil {
		return nil, err
	}
	routes, err := s.State.Exposed()
	if err != nil {
		return nil, err
	}
	tenant := r.URL.Query().Get("tenant") // "": every tenant's
	eps := s.activeEndpoints()
	out := []api.Box{}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if tenant != "" && conf.TenantOf(name) != tenant {
			continue
		}
		b := c.Boxes[name]
		v := api.Box{Name: name, Image: b.Workload.Image, Network: b.Network, State: s.state(conf.KindBox, name)}
		v.Metrics, v.Unresponsive = s.watched(name, v.State)
		if b.Address.IsValid() {
			v.IP = b.Address.String()
		}
		if rt, ok := routes[name]; ok {
			ar := &api.Route{Hosts: map[string]int{}, URLs: map[string]string{}, Ports: maps.Clone(rt.Ports), PortNames: map[string]string{}}
			for _, ep := range eps {
				forRouteHosts(ep, name, rt, func(n, h string) {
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
			v.Route = ar
		}
		out = append(out, v)
	}
	return out, nil
}

// report takes a supervisor's word for what its workload is doing.
func (s *Server) report(r *http.Request) (any, error) {
	if uid, ok := r.Context().Value(peerUID{}).(uint32); !ok || uid != 0 {
		return nil, httpError{http.StatusForbidden, errors.New("only root's supervisors report states")}
	}
	st, err := decodeJSON[api.State](r.Body)
	if err != nil {
		return nil, err
	}
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind != conf.KindBox || !conf.ValidFullName(name) {
		return nil, fmt.Errorf("no workload %s %s", kind, name)
	}
	s.setState(kind, name, st, true)
	return nil, nil
}

// Recovered takes a state the daemon asked a supervisor for when it
// started (see run.Runner.Supervised). A report that arrived meanwhile is
// newer, so it wins.
func (s *Server) Recovered(kind, name string, st api.State) { s.setState(kind, name, st, false) }

// setState records st for kind/name; a recovered one only if there is
// none yet. An Error stays while the workload stops, until it starts
// again.
func (s *Server) setState(kind, name string, st api.State, reported bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.states == nil {
		s.states = map[string]api.State{}
	}
	old, ok := s.states[kind+"/"+name]
	if ok && !reported {
		return
	}
	if st.Error == "" && (st.Phase == api.Stopping || st.Phase == api.Stopped) {
		st.Error = old.Error
	}
	if st.Phase != old.Phase {
		delete(s.files, name) // a new run has a new /run
		slog.Info("state", "kind", kind, "name", name, "phase", st.Phase, "error", st.Error)
	}
	s.states[kind+"/"+name] = st
}

// state is kind/name's last reported state. One no supervisor has spoken
// for is stopped, unless its runtime says it runs: a workload started
// before its supervisor could report.
func (s *Server) state(kind, name string) api.State {
	s.stateMu.Lock()
	st, ok := s.states[kind+"/"+name]
	s.stateMu.Unlock()
	if ok {
		return st
	}
	if rt, _ := s.Run.Running(name); rt != nil {
		return api.State{Phase: api.Running}
	}
	return api.State{Phase: api.Stopped}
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
		if _, err := s.box(name); err != nil {
			return nil, err
		}
		return nil, systemctl(verb, units.Name(conf.KindBox, name))
	}
}

// reseed asks for the box's disk to be seeded again on its next start,
// and restarts it if it runs, so that is now.
func (s *Server) reseed(r *http.Request) (any, error) {
	req, err := decodeJSON[api.Reseed](r.Body)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		return nil, err
	}
	if err := s.Run.MarkReseed(name, req); err != nil {
		return nil, err
	}
	return nil, systemctl("try-restart", units.Name(conf.KindBox, name))
}

func (s *Server) prune(r *http.Request) (any, error) {
	req, err := decodeJSON[api.Prune](r.Body)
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
	req, err := decodeJSON[api.Expose](r.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("name")
	route, err := s.addRoute(name, req)
	if err != nil {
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
// leaves the route's other ports as they were.
func (s *Server) addRoute(name string, req api.Expose) (*proxy.Route, error) {
	if _, err := s.box(name); err != nil {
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
	return route, s.notifyRoutes()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	return nil, s.removePorts(r.PathValue("name"), q["port"], q["edge"])
}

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
	return s.notifyRoutes()
}

// command returns a command that runs args inside the running box; start
// it with a terminal on its stdio. It runs as the image's login user, if
// it named one, unless root is set, with TERM set to term if given.
func (s *Server) command(name string, args []string, root bool, term string) (*exec.Cmd, error) {
	if _, err := s.box(name); err != nil {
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
		reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	cmd, err := s.command(name, req.Args, req.Root, req.Term)
	if err != nil {
		reply(w, nil, err)
		return
	}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		reply(w, nil, err)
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
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	logPath, inPath := s.Run.Console(name)
	log, err := os.Open(logPath)
	if err != nil {
		reply(w, nil, fmt.Errorf("%s has no console output yet", name))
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
