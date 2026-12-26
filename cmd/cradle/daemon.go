package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/decision"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/metrics"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/server"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/token"
	"github.com/makethisright/cradle/internal/units"
)

type daemonOptions struct {
	Socket     string // of the API
	Dataset    string // the ZFS dataset for disks
	Domain     string
	Group      string // of the API socket
	ProxyGroup string // of the broker socket
	Broker     string
	EdgeGroup  string // of the edge broker socket
	EdgeBroker string
	ModelKey   string // file with the API key for decision models
	HTTPSPort  int    // the proxy's
}

// daemonCore is the daemon without its plugins.
func daemonCore() fx.Option {
	return fx.Options(
		fx.Provide(openStores, newRunner, newObjects, newBoxes, newTables, newServer),
		fx.Provide(
			func(o *objects.Objects) core.Objects { return o },
			func(b *boxes.Boxes) core.Boxes { return b },
			func(o core.Objects) core.Firewall { return &firewall.Firewall{Objects: o} },
			// Not only the plugin's: exports have credentials too.
			func() credential.Store { return credential.Store{Dir: filepath.Join(stateDir, "credentials")} },
		),
		fx.Invoke(serveAPI, serveBrokers, followBoxes, runPlugins),
	)
}

// daemonPlugins are the features that the daemon also runs without.
func daemonPlugins() []fx.Option {
	return []fx.Option{
		plugin(credential.New),
		plugin(metrics.New),
	}
}

// plugin adds what constructor returns to the daemon's plugins.
func plugin(constructor any) fx.Option {
	return fx.Provide(fx.Annotate(constructor, fx.As(new(core.Plugin)), fx.ResultTags(`group:"plugins"`)))
}

// daemon owns the state directory: it serves the API on the unix socket,
// and the proxy its routes and connections to boxes on the broker
// socket (see proxy.ServeBroker).
func daemon(o daemonOptions) error {
	if err := checkDomain(&o.Domain); err != nil {
		return err
	}
	if o.Dataset == "" {
		return errNoDataset
	}
	setupLog()
	lockFile, err := lock(stateDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	slog.Info("cradle daemon starting", "version", version, "state_dir", stateDir, "socket", o.Socket)

	var objs *objects.Objects
	app := fx.New(
		fx.WithLogger(func() fxevent.Logger {
			l := &fxevent.SlogLogger{Logger: slog.Default()}
			l.UseLogLevel(slog.LevelDebug)
			l.UseErrorLevel(slog.LevelDebug) // Err, Start and Stop return them
			return l
		}),
		fx.Supply(o), daemonCore(), fx.Options(daemonPlugins()...), fx.Populate(&objs),
	)
	if err := app.Err(); err != nil {
		return dig.RootCause(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), app.StartTimeout())
	defer cancel()
	if err := app.Start(ctx); err != nil {
		return err
	}
	stopped := app.Wait()

	if err := objs.Sync(); err != nil {
		// What runs is still served, and the next change tries again.
		slog.Error("updating the units", "error", err)
	}
	if err := ready(); err != nil {
		return err
	}

	// Boxes are their units' business; they outlive the daemon.
	sig := <-stopped
	slog.Info("exiting", "signal", sig.Signal)
	ctx, cancel = context.WithTimeout(context.Background(), app.StopTimeout())
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		return err
	}
	if sig.ExitCode != 0 {
		return errors.New("the daemon failed")
	}
	return nil
}

// openStores opens the databases. Nothing closes them before the process ends,
// because requests and plugins can still use them.
func openStores() (*state.Store, *token.Store, error) {
	st, err := state.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		return nil, nil, err
	}
	tokens, err := token.Open(filepath.Join(stateDir, "tokens.db"))
	return st, tokens, err
}

func newRunner(o daemonOptions) (*run.Runner, error) {
	rt, err := newRuntime(stateDir)
	if err != nil {
		return nil, err
	}
	return &run.Runner{Dir: run.Dir, State: stateDir, Dataset: o.Dataset, Runtime: rt}, nil
}

func newObjects(st *state.Store, rn *run.Runner) (*objects.Objects, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &objects.Objects{
		State: st, Run: rn, Units: units.Dir, Zones: dns.Dir, Systemctl: units.Real,
		// Not self: the Nix package wraps cradle, for its PATH.
		Cradle: filepath.Join(filepath.Dir(self), "cradle"),
	}, nil
}

func newBoxes(objs *objects.Objects, rn *run.Runner) *boxes.Boxes {
	return &boxes.Boxes{Objects: objs, Run: rn}
}

type serverIn struct {
	fx.In

	Options     daemonOptions
	Objects     *objects.Objects
	Firewall    core.Firewall
	Boxes       *boxes.Boxes
	State       *state.Store
	Tokens      *token.Store
	Credentials credential.Store
	Run         *run.Runner
	Tables      *tables
	Plugins     []core.Plugin `group:"plugins"`
}

func newServer(in serverIn) *server.Server {
	s := &server.Server{
		Objects: in.Objects, Firewall: in.Firewall, Boxes: in.Boxes, Plugins: in.Plugins,
		State: in.State, Tokens: in.Tokens, Credentials: in.Credentials, Run: in.Run, Systemctl: units.Real,
		Domain: in.Options.Domain, HTTPSPort: in.Options.HTTPSPort, RoutesChanged: in.Tables.Reload,
	}
	if in.Options.ModelKey != "" {
		s.Decider = decision.Anthropic{KeyFile: in.Options.ModelKey}
	}
	s.Register()
	return s
}

// tables are the routes of the local proxy, and those of each edge.
type tables struct {
	state  *state.Store
	tokens *token.Store
	local  *proxy.Table

	mu    sync.Mutex
	edges map[string]*proxy.Table
}

func newTables(o daemonOptions, st *state.Store, tokens *token.Store) (*tables, error) {
	t := &tables{
		state: st, tokens: tokens, edges: map[string]*proxy.Table{},
		local: &proxy.Table{Source: st, Tokens: tokens, Domain: o.Domain, Edge: proxy.LocalEdge},
	}
	return t, t.Reload()
}

func (t *tables) Reload() error {
	t.mu.Lock()
	all := append([]*proxy.Table{t.local}, slices.Collect(maps.Values(t.edges))...)
	t.mu.Unlock()
	for _, table := range all {
		if err := table.Reload(); err != nil {
			return err
		}
	}
	return nil
}

// edge returns the table of edge name, whose hostnames are from s.
func (t *tables) edge(name string, s *server.Server) (*proxy.Table, error) {
	if name == "" {
		name = proxy.RemoteEdge
	}
	if !conf.ValidName(name) || name == proxy.LocalEdge {
		return nil, fmt.Errorf("invalid edge name %q", name)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if table, ok := t.edges[name]; ok {
		return table, nil
	}
	table := &proxy.Table{
		Source: t.state, Tokens: t.tokens, Edge: name,
		HostFunc: func(box, port string) (string, bool) { return s.EndpointHost(name, box, port) },
	}
	if err := table.Reload(); err != nil {
		return nil, err
	}
	t.edges[name] = table
	return table, nil
}

func serveAPI(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, s *server.Server) {
	hs := &http.Server{Handler: s.Handler(), ConnContext: server.ConnContext}
	serveUnix(lc, sh, o.Socket, o.Group, func(ln *net.UnixListener) error { return hs.Serve(ln) })
}

func serveBrokers(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, t *tables, s *server.Server, rn *run.Runner) {
	dial := func(t proxy.Target) (net.Conn, error) { return rn.Dial(t.Box, t.Addr) }
	serveUnix(lc, sh, o.Broker, o.ProxyGroup, func(ln *net.UnixListener) error {
		return proxy.ServeBroker(ln, t.local, dial, s)
	})
	if o.EdgeBroker != "" {
		serveUnix(lc, sh, o.EdgeBroker, o.EdgeGroup, func(ln *net.UnixListener) error {
			return proxy.ServeBrokerFunc(ln, func(edge string) (*proxy.Table, error) { return t.edge(edge, s) }, dial)
		})
	}
}

// serveUnix has serve answer on a unix socket while the daemon runs. The daemon
// ends if serve does.
func serveUnix(lc fx.Lifecycle, sh fx.Shutdowner, path, group string, serve func(*net.UnixListener) error) {
	var ln *net.UnixListener
	lc.Append(fx.StartStopHook(func() (err error) {
		if ln, err = listenUnix(path, group); err != nil {
			return err
		}
		slog.Info("listening", "socket", path)
		go func() {
			if err := serve(ln); !errors.Is(err, net.ErrClosed) {
				slog.Error("serving", "socket", path, "error", err)
				sh.Shutdown(fx.ExitCode(1))
			}
		}()
		return nil
	}, func() error { return ln.Close() }))
}

// followBoxes learns what the boxes do, and keeps their files and MCP servers
// up to date.
func followBoxes(lc fx.Lifecycle, rn *run.Runner, b *boxes.Boxes, s *server.Server) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		go func() {
			if err := rn.Supervised(b.Recovered); err != nil {
				slog.Error("asking supervisors", "error", err)
			}
		}()
		every(ctx, 5*time.Second, b.SyncFiles)
		every(ctx, 5*time.Second, s.SyncMCP)
	}, cancel))
}

type pluginsIn struct {
	fx.In

	Plugins []core.Plugin `group:"plugins"`
}

func runPlugins(lc fx.Lifecycle, in pluginsIn) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		for _, p := range in.Plugins {
			go func() {
				if err := p.Run(ctx); err != nil {
					slog.Error("a plugin stopped", "plugin", fmt.Sprintf("%T", p), "error", err)
				}
			}()
		}
	}, cancel))
}
