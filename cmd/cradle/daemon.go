package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/export"
	"github.com/makethisright/cradle/internal/internalproxy"
	"github.com/makethisright/cradle/internal/localca"
	"github.com/makethisright/cradle/internal/mcp"
	"github.com/makethisright/cradle/internal/metrics"
	"github.com/makethisright/cradle/internal/panel"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/server"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

// linkDir has the socket of each endpoint, <name>.sock.
const linkDir = "/run/cradle/links"

type daemonOptions struct {
	Socket     string // of the API
	Dataset    string // the ZFS dataset for disks
	Group      string // of the API socket
	Endpoints  []proxyplugin.Endpoint
	LinkGroups map[string]string // of the endpoints' sockets, by endpoint
	Pages      string            // the endpoint with the pages
}

// daemonCore is the daemon without its plugins.
func daemonCore() fx.Option {
	return fx.Options(
		fx.Provide(openState, newRunner, newObjects, newBoxes, newServer, func() synced { return make(synced) }),
		fx.Provide(
			func(o *objects.Objects) core.Objects { return o },
			func(o *objects.Objects) core.Services { return o },
			func(b *boxes.Boxes) core.Boxes { return b },
			func(o core.Objects) core.Firewall { return &firewall.Firewall{Objects: o} },
		),
		fx.Invoke(serveAPI, followBoxes, runPlugins),
	)
}

// daemonPlugins are the features that the daemon also runs without.
func daemonPlugins() []fx.Option {
	return []fx.Option{
		fx.Options(
			fx.Provide(func() credential.Store { return credential.Store{Dir: filepath.Join(stateDir, "credentials")} }, credential.New, func(p *credential.Plugin) panel.Credentials { return p }),
			plugin(func(p *credential.Plugin) *credential.Plugin { return p }, fx.As(new(export.Part))),
		),
		fx.Options(
			fx.Provide(func() secret.Store { return secret.Store{Dir: conf.SecretsDir} }, secret.New, func(p *secret.Plugin) panel.Secrets { return p }),
			plugin(func(p *secret.Plugin) *secret.Plugin { return p }),
		),
		plugin(metrics.New),
		fx.Options(
			fx.Provide(openGrants, openInternalCA, newProxy, func(p *proxyplugin.Plugin) (mcp.Approvers, panel.Admins) { return p, p }),
			plugin(func(p *proxyplugin.Plugin) *proxyplugin.Plugin { return p }),
			fx.Invoke(serveLinks),
		),
		fx.Options(fx.Provide(openRequests), plugin(newMCP)),
		plugin(newPanel),
		plugin(newExport),
	}
}

// plugin adds what constructor returns to the group of the daemon's plugins, and
// also to the groups of that name for other types.
func plugin(constructor any, also ...fx.Annotation) fx.Option {
	return fx.Provide(fx.Annotate(constructor, append(also, fx.As(new(core.Plugin)), fx.ResultTags(`group:"plugins"`))...))
}

// daemon owns the state directory: it serves the API on the unix socket, and
// what the proxies get on those of the endpoints (see package link).
func daemon(o daemonOptions) error {
	if o.Dataset == "" {
		return errNoDataset
	}
	applog.Setup()
	lockFile, err := lock(stateDir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	slog.Info("cradle daemon starting", "version", version, "state_dir", stateDir, "socket", o.Socket)

	var objs *objects.Objects
	var done synced
	app := fx.New(
		fx.WithLogger(func() fxevent.Logger {
			l := &fxevent.SlogLogger{Logger: slog.Default()}
			l.UseLogLevel(slog.LevelDebug)
			l.UseErrorLevel(slog.LevelDebug) // Err, Start and Stop return them
			return l
		}),
		fx.Supply(o), daemonCore(), fx.Options(daemonPlugins()...), fx.Populate(&objs, &done),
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
	close(done)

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

// Nothing closes the databases before the process ends, because requests and
// plugins can still use them.

func openState() (*state.Store, error) {
	return state.Open(filepath.Join(stateDir, "state.db"), serviceTypes...)
}

func openGrants() (*grants.Store, error) { return grants.Open(filepath.Join(stateDir, "tokens.db")) }

func openInternalCA(o daemonOptions) (*localca.CA, error) {
	if len(o.Endpoints) == 0 {
		return nil, nil
	}
	domains := make([]string, len(o.Endpoints))
	for i, e := range o.Endpoints {
		domains[i] = e.Domain
	}
	ca, err := localca.LoadOrRecreate(filepath.Join(stateDir, "internal-ca"), domains...)
	if err != nil {
		return nil, err
	}
	slog.Info("internal CA ready", "sha256", ca.Fingerprint(), "domains", domains)
	return ca, nil
}

func openRequests() (*mcp.Store, error) {
	return mcp.OpenStore(filepath.Join(stateDir, "requests.db"))
}

func newRunner(o daemonOptions) (*run.Runner, error) {
	rt, err := newRuntime(stateDir)
	if err != nil {
		return nil, err
	}
	return &run.Runner{Dir: run.Dir, State: stateDir, Dataset: o.Dataset, Runtime: rt}, nil
}

func newObjects(o daemonOptions, st *state.Store, rn *run.Runner) (*objects.Objects, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var endpoints []internalproxy.Endpoint
	var caDir string
	if len(o.Endpoints) > 0 {
		caDir = filepath.Join(stateDir, "internal-ca")
		for _, e := range o.Endpoints {
			endpoints = append(endpoints, internalproxy.Endpoint{Name: e.Name, Domain: e.Domain, HTTPSPort: e.HTTPSPort})
		}
	}
	return &objects.Objects{
		State: st, Run: rn, Units: units.Dir, Zones: dns.Dir,
		InternalDir: internalproxy.Dir, InternalCADir: caDir, Endpoints: endpoints,
		Systemctl: units.Real, States: units.States,
		// Not self: the Nix package wraps cradle, for its PATH.
		Cradle: filepath.Join(filepath.Dir(self), "cradle"),
	}, nil
}

func newBoxes(objs *objects.Objects, rn *run.Runner) *boxes.Boxes {
	return &boxes.Boxes{Objects: objs, Run: rn, Systemctl: units.Real}
}

type serverIn struct {
	fx.In

	Objects *objects.Objects
	Boxes   *boxes.Boxes
	Run     *run.Runner
	Plugins []core.Plugin `group:"plugins"`
}

func newServer(in serverIn) *server.Server {
	return &server.Server{Objects: in.Objects, Boxes: in.Boxes, Plugins: in.Plugins, Run: in.Run}
}

type proxyIn struct {
	fx.In

	Options    daemonOptions
	Objects    core.Objects
	Firewall   core.Firewall
	Boxes      core.Boxes
	Grants     *grants.Store
	InternalCA *localca.CA
}

func newProxy(in proxyIn) (*proxyplugin.Plugin, error) {
	var caPEM []byte
	if in.InternalCA != nil {
		caPEM = in.InternalCA.PEM()
	}
	return proxyplugin.New(proxyplugin.Options{
		Endpoints: in.Options.Endpoints, Pages: in.Options.Pages,
		Homes:         map[string]string{auth.Approve: mcp.RequestsPath, auth.Admin: panel.Path},
		InternalCAPEM: caPEM,
	}, in.Objects, in.Firewall, in.Boxes, in.Grants)
}

type mcpIn struct {
	fx.In

	Store     *mcp.Store
	Objects   core.Objects
	Firewall  core.Firewall
	Boxes     core.Boxes
	Approvers mcp.Approvers `optional:"true"`
}

func newMCP(in mcpIn) *mcp.Plugin {
	return mcp.New(in.Store, in.Objects, in.Firewall, in.Boxes, in.Approvers)
}

type panelIn struct {
	fx.In

	Objects  core.Objects
	Firewall core.Firewall
	Services core.Services
	Boxes    core.Boxes
	Admins   panel.Admins      `optional:"true"`
	Secrets  panel.Secrets     `optional:"true"`
	Creds    panel.Credentials `optional:"true"`
}

func newPanel(in panelIn) *panel.Plugin {
	return panel.New(in.Objects, in.Firewall, in.Services, in.Boxes, in.Admins, in.Secrets, in.Creds, serviceTypes...)
}

type exportIn struct {
	fx.In

	Options daemonOptions
	Objects core.Objects
	Boxes   core.Boxes
	Parts   []export.Part `group:"plugins"`
}

func newExport(in exportIn) *export.Plugin {
	var endpoint string
	if len(in.Options.Endpoints) > 0 {
		endpoint = in.Options.Endpoints[0].Name
	}
	return export.New(in.Objects, in.Boxes, in.Parts, endpoint)
}

func serveAPI(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, s *server.Server) {
	api, _ := s.Handlers()
	hs := &http.Server{Handler: api, ConnContext: server.ConnContext}
	serveUnix(lc, sh, o.Socket, o.Group, func(ln *net.UnixListener) error { return hs.Serve(ln) })
}

// serveLinks serves what the proxies get, on a socket for each endpoint.
func serveLinks(lc fx.Lifecycle, sh fx.Shutdowner, o daemonOptions, p *proxyplugin.Plugin, s *server.Server) error {
	_, pages := s.Handlers()
	sources := p.Sources(pages)
	for name := range o.LinkGroups {
		if sources[name] == nil {
			return fmt.Errorf("--link-group %s: no such endpoint", name)
		}
	}
	for name, src := range sources {
		serveUnix(lc, sh, filepath.Join(linkDir, name+".sock"), o.LinkGroups[name], func(ln *net.UnixListener) error {
			return link.Serve(ln, src)
		})
	}
	return nil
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

// followBoxes learns what the boxes do, and keeps their files up to date.
func followBoxes(lc fx.Lifecycle, rn *run.Runner, b *boxes.Boxes) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		go func() {
			if err := rn.Supervised(b.Recovered); err != nil {
				slog.Error("asking supervisors", "error", err)
			}
		}()
		every(ctx, 5*time.Second, b.SyncFiles)
	}, cancel))
}

type pluginsIn struct {
	fx.In

	Plugins []core.Plugin `group:"plugins"`
	Synced  synced
}

// synced is closed once the units are up to date and systemd knows that the
// daemon is ready. Plugins only run then: a change that they make can wait for
// units that start after the daemon.
type synced chan struct{}

func runPlugins(lc fx.Lifecycle, in pluginsIn) {
	ctx, cancel := context.WithCancel(context.Background())
	lc.Append(fx.StartStopHook(func() {
		for _, p := range in.Plugins {
			go func() {
				select {
				case <-in.Synced:
				case <-ctx.Done():
					return
				}
				if err := p.Run(ctx); err != nil {
					slog.Error("a plugin stopped", "plugin", fmt.Sprintf("%T", p), "error", err)
				}
			}()
		}
	}, cancel))
}
