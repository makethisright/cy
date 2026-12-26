// Package server is the cradle daemon's API, except for what plugins add to
// it. It also still has the access requests, and export and import, which
// become plugins (see docs/specs/separable-features.md). See package api for
// the API's paths.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

type Server struct {
	Objects   *objects.Objects
	Firewall  core.Firewall
	Boxes     *boxes.Boxes
	Plugins   []core.Plugin
	State     *state.Store // for the access requests
	Run       *run.Runner  // for commands, consoles, images and exports
	Systemctl units.Systemctl
	// Credentials are for exports and imports.
	Credentials credential.Store
	// DefaultEndpoint is for imports that don't say where a port is exposed.
	DefaultEndpoint string

	importMu sync.Mutex // serializes imports

	// Decider asks the tenants' decision models; nil: people decide.
	Decider Decider
	// Approvers use the page of access requests; nil: there is none.
	Approvers Approvers

	decideMu sync.Mutex // serializes decisions on requests
	waitMu   sync.Mutex
	judging  map[int64]bool // the requests that a decision model works on
	decided  chan struct{}  // closed when a request is decided or its model is done

	mcpMu  sync.Mutex
	mcpFor map[string]net.Listener // by box (see SyncMCP)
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
	mux.HandleFunc("POST /v1/boxes/{name}/exec", s.exec)
	mux.HandleFunc("POST /v1/boxes/{name}/console", s.console)
	mux.HandleFunc("POST /v1/boxes/{name}/reseed", httpapi.JSON(s.reseed))
	mux.HandleFunc("GET /v1/boxes/{name}/export", s.export)
	mux.HandleFunc("POST /v1/boxes/import", httpapi.JSON(s.importBox))
	mux.HandleFunc("PUT /v1/state/{kind}/{name}", httpapi.JSON(s.report))
	mux.HandleFunc("POST /v1/images/prune", httpapi.JSON(s.prune))
	mux.HandleFunc("GET /v1/requests", httpapi.JSON(s.listRequests))
	mux.HandleFunc("POST /v1/requests/{id}/approve", httpapi.JSON(s.decideRequest(true)))
	mux.HandleFunc("POST /v1/requests/{id}/deny", httpapi.JSON(s.decideRequest(false)))
	mux.HandleFunc("GET /v1/policies/{tenant}", httpapi.JSON(s.showPolicy))
	mux.HandleFunc("PUT /v1/policies/{tenant}", httpapi.JSON(s.setPolicy))
	mux.HandleFunc("DELETE /v1/policies/{tenant}", httpapi.JSON(s.setPolicy))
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
		slog.Info("api", "method", r.Method, "path", r.URL.Path, "status", sw.status, "took", time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) list(r *http.Request) (any, error) {
	return s.Boxes.List(r.URL.Query().Get("tenant"))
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
