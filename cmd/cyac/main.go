// Command cyac is the daemon (`cyac daemon`), which owns the state
// directory, the proxy (`cyac proxy`), which runs unprivileged and gets
// what it needs from the daemon, and the CLI, which talks to the daemon
// over a unix socket.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/acme/autocert"

	"github.com/makethisright/cy/internal/agent"
	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/egress"
	"github.com/makethisright/cy/internal/helper"
	"github.com/makethisright/cy/internal/localca"
	"github.com/makethisright/cy/internal/mapping"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/run"
	"github.com/makethisright/cy/internal/runtime/cloudhypervisor"
	"github.com/makethisright/cy/internal/runtime/runc"
	"github.com/makethisright/cy/internal/server"
	"github.com/makethisright/cy/internal/token"
)

// version is the release, set at build time from VERSION (the Nix package
// passes -ldflags "-X main.version=..."); plain go builds say "dev".
var version = "dev"

func main() {
	log.SetFlags(0)
	if err := rootCmd().Execute(); err != nil {
		log.Fatal("cyac: ", err)
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "cyac",
		Short: "Disk-backed boxes under Cloud Hypervisor or runc, behind a closed-by-default proxy",
		Long: `Disk-backed boxes under Cloud Hypervisor or runc, behind a closed-by-default proxy.

Boxes, networks and services are files in $CYAC_CONF/<tenant>
(default /var/lib/cyac/conf), default/ for the default tenant (see cyac-generator);
write them by hand for now, then systemctl daemon-reload.

The CLI talks to the daemon on $CYAC_SOCKET (default /run/cyac/cyac.sock).
The daemon keeps state in /var/lib/cyac, and box disks as zvols
under the ZFS dataset $CYAC_ZFS (e.g. rpool/cyac).
CYAC_RUNTIME=cloud-hypervisor, runc or runsc is the runtime for boxes
whose file sets no Runtime=.`,
		SilenceErrors: true,
		// Arguments and flags are checked before this runs: past it, an
		// error is the command's own, not a reason to print its usage.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return checkContext(cmd)
		},
	}
	root.AddGroup(
		&cobra.Group{ID: "box", Title: "Boxes:"},
		&cobra.Group{ID: "access", Title: "Access:"},
		&cobra.Group{ID: "host", Title: "Run by the host's units:"},
	)
	root.AddCommand(boxCmds()...)
	root.AddCommand(exportCmds()...)
	root.AddCommand(contextCmd())
	root.AddCommand(tokenCmd(), credentialCmd(), edgeCmd())
	root.AddCommand(hostCmds()...)
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the release",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Println(version) },
	})
	return root
}

// hostCmds are what the host's units run, and the daemon itself.
func hostCmds() []*cobra.Command {
	var d daemonOptions
	daemonCmd := &cobra.Command{
		Use:     "daemon",
		GroupID: "host",
		Short:   "Serve the API",
		Long: `Serves the API on $CYAC_SOCKET, and the proxy its routes and connections
to boxes on the broker socket.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return daemon(env("CYAC_SOCKET", api.DefaultSocket), d) },
	}
	f := daemonCmd.Flags()
	f.StringVar(&d.Domain, "domain", "", "root domain; box b's port p answers at p.b.<domain> (required)")
	f.StringVar(&d.Group, "group", "", "let this group use the API socket, like the docker group (root only if empty)")
	f.StringVar(&d.ProxyGroup, "proxy-group", "", "let this group, the proxy's, use the broker socket (root only if empty)")
	f.StringVar(&d.Broker, "broker", proxy.DefaultBroker, "the broker socket")
	f.StringVar(&d.EdgeGroup, "edge-group", "", "let this group, the edge connector's, use the edge broker socket (root only if empty)")
	f.StringVar(&d.EdgeBroker, "edge-broker", proxy.DefaultEdgeBroker, "the edge broker socket (empty to disable)")

	var p proxyOptions
	proxyCmd := &cobra.Command{
		Use:     "proxy",
		GroupID: "host",
		Short:   "Serve :80 and :443 for the exposed hosts",
		Long: `Serves :80 and :443 with Let's Encrypt, or with a local CA (offline
hosts; http://<root>/ca.crt). Runs unprivileged and reaches boxes through
the daemon.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return serveProxy(p) },
	}
	p.flags(proxyCmd, proxy.DefaultBroker, env("STATE_DIRECTORY", "/var/lib/cyac-proxy"))

	return []*cobra.Command{daemonCmd, proxyCmd, {
		Use:       "run (start|stop) <kind> <name>",
		GroupID:   "host",
		Short:     "Start or stop one object; run by the units cyac-generator writes",
		Long:      "Starts or stops one object. A box runs in the foreground.",
		Args:      cobra.ExactArgs(3),
		ValidArgs: []string{"start", "stop"},
		RunE:      func(_ *cobra.Command, args []string) error { return runUnit(args) },
	}, {
		Use:     "dns <tenant>",
		GroupID: "host",
		Short:   "Serve a tenant's resolver; run by cydns@.service",
		Args:    cobra.ExactArgs(1),
		RunE:    func(_ *cobra.Command, args []string) error { return serveDNS(args[0]) },
	}, {
		Use:     "map <tenant> <socket>",
		GroupID: "host",
		Short:   "Set where virtual IPs lead, for the tenant's resolver; run by cymap@.service",
		Args:    cobra.ExactArgs(2),
		RunE:    func(_ *cobra.Command, args []string) error { return serveMap(args[0], args[1]) },
	}, {
		Use:     "egress <tenant> <socket>",
		GroupID: "host",
		Short:   "Allow and record what boxes connect to, for the tenant's resolver; run by cyegress@.service",
		Args:    cobra.ExactArgs(2),
		RunE:    func(_ *cobra.Command, args []string) error { return serveEgress(args[0], args[1]) },
	}, {
		// The daemon runs this on a pty to exec into a VM.
		Use:                "agent-exec <vsock socket> <cmd>...",
		GroupID:            "host",
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			status, err := agent.Run(args[0], args[1:])
			if err == nil {
				os.Exit(status)
			}
			return err
		},
	}}
}

// stateDir is where the daemon and the units keep their state.
const stateDir = "/var/lib/cyac"

var errNoDataset = errors.New("CYAC_ZFS must name the ZFS dataset for disks, e.g. rpool/cyac")

// runUnit is ExecStart/ExecStop of a generated unit.
func runUnit(args []string) error {
	if args[0] != "start" && args[0] != "stop" {
		return errors.New("usage: cyac run start|stop <kind> <name>")
	}
	dir := stateDir
	rts, err := runtimes(dir)
	if err != nil {
		return err
	}
	ds := os.Getenv("CYAC_ZFS")
	if ds == "" && args[1] == conf.KindBox {
		return errNoDataset
	}
	r := &run.Runner{Conf: conf.Dir(), Dir: run.Dir, DNS: dns.Dir, Leases: filepath.Join(dir, "leases"), Exec: run.Command(os.Stderr), State: dir, Dataset: ds, Runtimes: rts}
	c := apiClient().WithTimeout(5 * time.Second)
	r.Report = func(kind, name string, st api.State) error {
		return c.Do("PUT", "/v1/state/"+kind+"/"+name, st, nil)
	}
	if args[0] == "start" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return r.Start(ctx, args[1], args[2])
	}
	return r.StopUnit(args[1], args[2])
}

// serveDNS is cydns@<tenant>.service: the tenant's resolver, on port 53 of
// the netns the unit put it in (the router's).
func serveDNS(tenant string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cyac dns <tenant>")
	}
	mapper, err := passed("mapping")
	if err != nil {
		return err
	}
	auditor, err := passed("egress")
	if err != nil {
		return err
	}
	pc, err := net.ListenPacket("udp", ":53")
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", ":53")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var lost atomic.Bool
	check := func(err error) error {
		if errors.Is(err, helper.ErrLost) {
			lost.Store(true)
			stop()
		}
		return err
	}
	s := &dns.Server{
		File:     dns.Path(dns.Dir, tenant),
		Forward:  dns.Upstream,
		Map:      func(vip, addr netip.Addr) error { return check(mapping.Map(mapper, vip, addr)) },
		Resolved: func(l dns.Lookup) error { return check(egress.Report(auditor, l)) },
	}
	if err := ready(); err != nil {
		return err
	}
	s.Serve(ctx, pc, l)
	if lost.Load() {
		return helper.ErrLost // systemd restarts it with a new connection
	}
	return nil
}

// passed is the connection to a helper that systemd passed under name (see
// sd_listen_fds(3)).
func passed(name string) (*helper.Client, error) {
	i := slices.Index(strings.Split(os.Getenv("LISTEN_FDNAMES"), ":"), name)
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || i < 0 {
		return nil, fmt.Errorf("no connection to the %s helper: it comes from the unit's OpenFile=", name)
	}
	f := os.NewFile(uintptr(3+i), name)
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("%s helper: %w", name, err)
	}
	return helper.NewClient(c), nil
}

// serveMap is cymap@<tenant>.service: it sets where the virtual IPs of
// tenant's router lead, in the netns the unit put it in (the router's).
func serveMap(tenant, socket string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cyac map <tenant> <socket>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	h := &mapping.Helper{File: dns.Path(dns.Dir, tenant), Exec: run.Command(io.Discard)}
	return serveHelper(ctx, socket, h.Handle)
}

// serveEgress is cyegress@<tenant>.service, which runs in the host's netns
// (see package egress).
func serveEgress(tenant, socket string) error {
	if !conf.ValidName(tenant) {
		return errors.New("usage: cyac egress <tenant> <socket>")
	}
	dir := os.Getenv("LOGS_DIRECTORY")
	if dir == "" {
		return errors.New("no LOGS_DIRECTORY: it comes from the unit's LogsDirectory=")
	}
	sets, err := egress.OpenSets()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	h := &egress.Helper{File: dns.Path(dns.Dir, tenant), Tenant: tenant, Sets: sets, Log: &egress.Log{Dir: dir}}
	go h.Collect(ctx)
	return serveHelper(ctx, socket, h.Handle)
}

// serveHelper answers the resolver's requests on socket until ctx ends.
func serveHelper(ctx context.Context, socket string, handle func(string) error) error {
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { l.Close() })
	if err := ready(); err != nil {
		return err
	}
	return helper.Serve(l, handle)
}

// ready tells systemd that a Type=notify unit is up (see sd_notify(3)).
func ready() error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	c, err := net.Dial("unixgram", path)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte("READY=1"))
	return err
}

// runtimes are the runtimes a box can use, by name (see run.Runner).
func runtimes(dir string) ([]driver.Runtime, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// The static PID 1 for VMs and init-less boxes; the Nix package sets it.
	init := env("CYAC_INIT", filepath.Join(filepath.Dir(self), "cyac-init"))
	return []driver.Runtime{
		cloudhypervisor.Runtime{Kernel: filepath.Join(dir, "vmlinux"), Init: init},
		runc.Runtime{Init: init},
		// A box only gets it with Runtime=runsc: systemd doesn't run
		// under gVisor.
		runc.Runtime{Init: init, GVisor: true},
	}, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type daemonOptions struct {
	Domain     string
	Group      string // of the API socket
	ProxyGroup string // of the broker socket
	Broker     string
	EdgeGroup  string // of the edge broker socket
	EdgeBroker string
}

// daemon owns the state directory: it serves the API on the unix socket,
// and the proxy its routes and connections to boxes on the broker
// socket (see proxy.ServeBroker).
func daemon(socket string, o daemonOptions) error {
	if err := checkDomain(&o.Domain); err != nil {
		return err
	}
	setupLog()
	ds := os.Getenv("CYAC_ZFS")
	if ds == "" {
		return errNoDataset
	}

	dir, confDir := stateDir, conf.Dir()
	rts, err := runtimes(dir)
	if err != nil {
		return err
	}
	lockFile, err := lock(dir)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	slog.Info("cyac daemon starting", "version", version, "state_dir", dir, "conf", confDir, "socket", socket)
	routes := filepath.Join(dir, "routes")
	tokens, err := token.Open(filepath.Join(dir, "tokens.db"))
	if err != nil {
		return err
	}
	table := &proxy.Table{Conf: confDir, Leases: filepath.Join(dir, "leases"), Routes: routes, Tokens: tokens, Domain: o.Domain, Edge: proxy.LocalEdge}
	var edgeTablesMu sync.Mutex
	edgeTables := map[string]*proxy.Table{}
	reloadTables := func() error {
		if err := table.Reload(); err != nil {
			return err
		}
		edgeTablesMu.Lock()
		ets := slices.Collect(maps.Values(edgeTables))
		edgeTablesMu.Unlock()
		for _, et := range ets {
			if err := et.Reload(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := reloadTables(); err != nil {
		return err
	}
	// Boxes come and go with their units and their files; pick that up.
	every(context.Background(), 5*time.Second, func() {
		if err := reloadTables(); err != nil {
			slog.Error("routes reload", "err", err)
		}
	})
	rn := &run.Runner{Dir: run.Dir, State: dir, Dataset: ds, Runtimes: rts}

	ln, err := listenUnix(socket, o.Group)
	if err != nil {
		return err
	}
	srv := &server.Server{
		Conf: confDir, Leases: table.Leases, Routes: routes, Domain: o.Domain, RoutesChanged: reloadTables, Tokens: tokens, Run: rn,
		Credentials: credential.Store{Dir: filepath.Join(dir, "credentials")},
	}
	edgeTableFor := func(edge string) (*proxy.Table, error) {
		if edge == "" {
			edge = proxy.RemoteEdge
		}
		if !conf.ValidName(edge) || edge == proxy.LocalEdge {
			return nil, fmt.Errorf("invalid edge name %q", edge)
		}
		edgeTablesMu.Lock()
		defer edgeTablesMu.Unlock()
		if et, ok := edgeTables[edge]; ok {
			return et, nil
		}
		et := &proxy.Table{
			Conf: confDir, Leases: table.Leases, Routes: routes, Tokens: tokens, Edge: edge,
			HostFunc: func(box, port string) (string, bool) { return srv.EndpointHost(edge, box, port) },
		}
		if err := et.Reload(); err != nil {
			return nil, err
		}
		edgeTables[edge] = et
		return et, nil
	}
	every(context.Background(), 5*time.Second, srv.SyncBoxFiles)
	every(context.Background(), server.MetricsEvery, srv.PollMetrics)
	slog.Info("API listening", "socket", socket)
	hs := &http.Server{Handler: srv.Handler(), ConnContext: server.ConnContext}
	go func() { log.Fatal(hs.Serve(ln)) }()
	go func() {
		if err := rn.Supervised(srv.Recovered); err != nil {
			slog.Error("asking supervisors", "err", err)
		}
	}()

	dialBox := func(t proxy.Target) (net.Conn, error) { return rn.Dial(t.Box, t.Addr) }
	bl, err := listenUnix(o.Broker, o.ProxyGroup)
	if err != nil {
		return err
	}
	slog.Info("proxy broker listening", "socket", o.Broker)
	go func() { log.Fatal(proxy.ServeBroker(bl, table, dialBox)) }()
	if o.EdgeBroker != "" {
		ebl, err := listenUnix(o.EdgeBroker, o.EdgeGroup)
		if err != nil {
			return err
		}
		slog.Info("edge broker listening", "socket", o.EdgeBroker)
		go func() { log.Fatal(proxy.ServeBrokerFunc(ebl, edgeTableFor, dialBox)) }()
	}

	// Boxes are their units' business; they outlive the daemon.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	slog.Info("exiting", "signal", <-sigs)
	return nil
}

func every(ctx context.Context, d time.Duration, fn func()) {
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				fn()
			}
		}
	}()
}

type proxyOptions struct {
	Domain  string
	Email   string // for Let's Encrypt
	LocalCA bool
	CACert  string // a local CA of one's own
	CAKey   string
	Broker  string
	State   string // certificates
}

func (o *proxyOptions) flags(cmd *cobra.Command, defaultBroker, defaultState string) {
	f := cmd.Flags()
	f.StringVar(&o.Domain, "domain", "", "root domain; box b's port p answers at p.b.<domain> (required)")
	f.StringVar(&o.Email, "acme-email", "", "contact address for Let's Encrypt")
	f.BoolVar(&o.LocalCA, "local-ca", false, "issue certificates from a local CA in <state>/ca instead of Let's Encrypt")
	f.StringVar(&o.CACert, "ca-cert", "", "local CA certificate (PEM); with --ca-key")
	f.StringVar(&o.CAKey, "ca-key", "", "local CA private key (PEM)")
	f.StringVar(&o.Broker, "broker", defaultBroker, "daemon's broker socket")
	f.StringVar(&o.State, "state", defaultState, "where certificates are kept")
}

// serveProxy serves :80 and :443 for exposed hosts reached through the daemon broker.
func serveProxy(o proxyOptions) error {
	if err := checkDomain(&o.Domain); err != nil {
		return err
	}
	setupLog()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	px := &proxy.Server{Domain: o.Domain, Backend: &proxy.UnixBroker{Socket: o.Broker}}
	slog.Info("proxy listening", "version", version, "domain", o.Domain, "http", ":80", "https", ":443", "broker", o.Broker)
	return serveHTTPProxy(ctx, o, px, nil, nil)
}

// serveHTTPProxy refreshes px's routes, builds TLS/HTTP handlers from o,
// serves :80 and :443, and shuts both down when ctx is canceled.
func serveHTTPProxy(
	ctx context.Context,
	o proxyOptions,
	px *proxy.Server,
	hostPolicy func(context.Context, string) error,
	configure func(*http.Server, *tls.Config),
) error {
	if err := px.Refresh(); err != nil {
		slog.Warn("initial routes refresh", "err", err)
	}
	every(ctx, 5*time.Second, func() {
		if err := px.Refresh(); err != nil {
			slog.Error("routes", "err", err)
		}
	})
	if hostPolicy == nil {
		hostPolicy = px.HostPolicy
	}
	tlsCfg, http80, err := buildProxyTLS(o, px, hostPolicy)
	if err != nil {
		return err
	}
	httpSrv, httpsSrv := proxyServer(":80", http80), proxyServer(":443", px)
	httpsSrv.TLSConfig = tlsCfg
	if configure != nil {
		configure(httpsSrv, tlsCfg)
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() { _ = httpSrv.Shutdown(shutCtx) })
		wg.Go(func() { _ = httpsSrv.Shutdown(shutCtx) })
		wg.Wait()
	}()
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	return nil
}

func buildProxyTLS(o proxyOptions, px *proxy.Server, hostPolicy func(context.Context, string) error) (*tls.Config, http.Handler, error) {
	var tlsCfg *tls.Config
	var http80 http.Handler
	if o.LocalCA || o.CACert != "" || o.CAKey != "" {
		var ca *localca.CA
		var err error
		if o.CACert != "" || o.CAKey != "" {
			if o.CACert == "" || o.CAKey == "" {
				return nil, nil, errors.New("--ca-cert and --ca-key go together")
			}
			ca, err = localca.Load(o.CACert, o.CAKey)
		} else {
			ca, err = localca.LoadOrCreate(filepath.Join(o.State, "ca"), o.Domain)
		}
		if err != nil {
			return nil, nil, err
		}
		ca.HostPolicy = hostPolicy
		tlsCfg = &tls.Config{GetCertificate: ca.GetCertificate}
		http80 = caHandler(o.Domain, ca.PEM())
		slog.Info("local CA", "sha256", ca.Fingerprint(), "url", "http://"+o.Domain+"/ca.crt")
	} else {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			Email:      o.Email,
			HostPolicy: hostPolicy,
			Cache:      autocert.DirCache(filepath.Join(o.State, "acme")),
		}
		tlsCfg = m.TLSConfig()
		http80 = m.HTTPHandler(nil)
	}
	tlsCfg.GetCertificate = px.KnownNamesOnly(tlsCfg.GetCertificate)
	return tlsCfg, http80, nil
}

func checkDomain(domain *string) error {
	*domain = strings.TrimSuffix(strings.ToLower(*domain), ".")
	if !validDomain.MatchString(*domain) {
		return fmt.Errorf("--domain must be a domain name like boxes.example.com, not %q", *domain)
	}
	return nil
}

// setupLog logs to stderr, without timestamps under systemd, whose
// journal adds its own.
func setupLog() {
	opts := &slog.HandlerOptions{}
	if os.Getenv("JOURNAL_STREAM") != "" {
		opts.ReplaceAttr = func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, opts)))
}

// caHandler serves the local CA certificate at http://<domain>/ca.crt and
// redirects every other request to HTTPS.
func caHandler(domain string, caPEM []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if strings.EqualFold(host, domain) && r.URL.Path == "/ca.crt" {
			w.Header().Set("Content-Type", "application/x-x509-ca-cert")
			w.Write(caPEM)
			return
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusFound)
	})
}

// lock takes an exclusive lock on dir and returns the open lock file. The
// caller must keep the file open for as long as the lock should be held.
func lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is in use by another cyac daemon", dir)
	}
	return f, nil
}

var validDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// proxyServer has timeouts for slow or idle clients. The proxy lifts the
// read and write timeouts once a request has a valid token, so uploads,
// long polls, streams and websockets take as long as they take.
func proxyServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// listenUnix opens the API socket, readable and writable by root only, or
// also by group if one is given. That is the only access control, so the
// group is as good as root, as with docker's.
func listenUnix(path, group string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	os.Remove(path) // stale socket from an earlier run; the store lock rules out a live one
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ul := ln.(*net.UnixListener)
	if group == "" {
		return ul, os.Chmod(path, 0o600)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		ul.Close()
		return nil, err
	}
	gid, _ := strconv.Atoi(g.Gid)
	if err := os.Chown(path, 0, gid); err != nil {
		ul.Close()
		return nil, err
	}
	return ul, os.Chmod(path, 0o660)
}

// printable drops control characters but newlines and tabs: an error
// can quote a box's console.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

// describe is a state in a few words: "running (runc)", "starting:
// reseeding", "stopped (failed)".
func describe(st api.State) string {
	s := st.Phase
	switch {
	case st.Op != "":
		s += ": " + st.Op
	case st.Phase == api.Running && st.Runtime != "":
		s += " (" + st.Runtime + ")"
	case st.Phase == api.Stopped && st.Error != "":
		s += " (failed)"
	}
	return s
}

func printExposed(e api.Exposed) {
	bareLocal := false
	bareEdges := map[string]bool{}
	for _, h := range slices.Sorted(maps.Keys(e.Hosts)) {
		host := e.Hosts[h]
		fmt.Printf("https://%s → :%d", h, host.Port)
		switch {
		case host.Public:
			fmt.Print("  (public: takes no token, anyone may use it)")
		case host.Tokens == 0:
			fmt.Print("  (no token opens it yet)")
			if host.Endpoint != "" && host.Endpoint != proxy.LocalEdge {
				bareEdges[host.Endpoint] = true
			} else {
				bareLocal = true
			}
		}
		fmt.Println()
	}
	edges := slices.Sorted(maps.Keys(bareEdges))
	edgeArg := "<edge>"
	if len(edges) == 1 {
		edgeArg = edges[0]
	}
	switch {
	case bareLocal && len(edges) > 0:
		fmt.Printf("make one with: cyac token create <box> [<pname>] (or with --edge %s)\n", edgeArg)
	case len(edges) > 0:
		fmt.Printf("make one with: cyac token create --edge %s <box> [<pname>]\n", edgeArg)
	case bareLocal:
		fmt.Println("make one with: cyac token create <box> [<pname>]")
	}
}
