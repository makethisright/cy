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
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	"github.com/makethisright/cy/internal/localca"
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

Boxes, networks, gateways and services are files in $CYAC_CONF/<tenant>
(default /var/lib/cyac/conf), default/ for the default tenant (see cyac-generator);
write them by hand for now, then systemctl daemon-reload.

The CLI talks to the daemon on $CYAC_SOCKET (default /run/cyac/cyac.sock).
The daemon keeps state in /var/lib/cyac, and box and service disks as zvols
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
	f = proxyCmd.Flags()
	f.StringVar(&p.Domain, "domain", "", "root domain; box b's port p answers at p.b.<domain> (required)")
	f.StringVar(&p.Email, "acme-email", "", "contact address for Let's Encrypt")
	f.BoolVar(&p.LocalCA, "local-ca", false, "issue certificates from a local CA in <state>/ca, made on first start, instead of Let's Encrypt")
	f.StringVar(&p.CACert, "ca-cert", "", "local CA certificate (PEM); with --ca-key, use this CA instead of making one")
	f.StringVar(&p.CAKey, "ca-key", "", "local CA private key (PEM)")
	f.StringVar(&p.Broker, "broker", proxy.DefaultBroker, "the daemon's broker socket")
	f.StringVar(&p.State, "state", env("STATE_DIRECTORY", "/var/lib/cyac-proxy"), "where certificates are kept")

	return []*cobra.Command{daemonCmd, proxyCmd, {
		Use:       "run (start|stop) <kind> <name>",
		GroupID:   "host",
		Short:     "Start or stop one object; run by the units cyac-generator writes",
		Long:      "Starts or stops one object. A box or service runs in the foreground.",
		Args:      cobra.ExactArgs(3),
		ValidArgs: []string{"start", "stop"},
		RunE:      func(_ *cobra.Command, args []string) error { return runUnit(args) },
	}, {
		Use:     "dns <gateway>",
		GroupID: "host",
		Short:   "Serve the gateway's resolver; run by cydns@<gateway>.service",
		Args:    cobra.ExactArgs(1),
		RunE:    func(_ *cobra.Command, args []string) error { return serveDNS(args) },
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
	if len(args) != 3 || (args[0] != "start" && args[0] != "stop") {
		return errors.New("usage: cyac run start|stop <kind> <name>")
	}
	dir := stateDir
	rts, err := runtimes(dir)
	if err != nil {
		return err
	}
	ds := os.Getenv("CYAC_ZFS")
	if ds == "" && (args[1] == conf.KindBox || args[1] == conf.KindService) {
		return errNoDataset
	}
	r := &run.Runner{Conf: conf.Dir(), Dir: run.Dir, DNS: dns.Dir, Leases: filepath.Join(dir, "leases"), Exec: run.Command(os.Stderr), State: dir, Dataset: ds, Runtimes: rts}
	c := apiClient().WithTimeout(5 * time.Second)
	r.Report = func(kind, name string, st api.State) error {
		return c.Do("PUT", "/v1/state/"+kind+"/"+name, st, nil)
	}
	if args[0] == "start" {
		// systemd stops a box or service with SIGTERM; Start then stops
		// the workload cleanly and returns.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return r.Start(ctx, args[1], args[2])
	}
	return r.StopUnit(args[1], args[2])
}

// serveDNS is cydns@<gateway>.service: the gateway's resolver, on port 53
// of whatever netns the unit put it in (the gateway's).
func serveDNS(args []string) error {
	if len(args) != 1 || !conf.ValidFullName(args[0]) {
		return errors.New("usage: cyac dns <gateway>")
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
	s := &dns.Server{File: dns.Path(dns.Dir, args[0]), Forward: dns.Upstream}
	s.Serve(ctx, pc, l)
	return nil
}

// runtimes are the runtimes a workload can use, by name (see run.Runner).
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
		// under gVisor. Services prefer it (see run.Runner.service).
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
	if err := lock(dir); err != nil {
		return err
	}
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
		ets := make([]*proxy.Table, 0, len(edgeTables))
		for _, et := range edgeTables {
			ets = append(ets, et)
		}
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
	go func() {
		for range time.Tick(5 * time.Second) {
			if err := reloadTables(); err != nil {
				slog.Error("routes reload", "err", err)
			}
		}
	}()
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
		et, ok := edgeTables[edge]
		edgeTablesMu.Unlock()
		if ok {
			return et, nil
		}
		et = &proxy.Table{
			Conf:   confDir,
			Leases: table.Leases,
			Routes: routes,
			Tokens: tokens,
			Edge:   edge,
			HostFunc: func(box, port string) (string, bool) {
				return srv.EndpointHost(edge, box, port)
			},
		}
		if err := et.Reload(); err != nil {
			return nil, err
		}
		edgeTablesMu.Lock()
		if existing, ok := edgeTables[edge]; ok {
			edgeTablesMu.Unlock()
			return existing, nil
		}
		edgeTables[edge] = et
		edgeTablesMu.Unlock()
		return et, nil
	}
	// Boxes get their files once they run, and again when they change.
	go func() {
		for range time.Tick(5 * time.Second) {
			srv.SyncBoxFiles()
		}
	}()
	// Ask running boxes how they are, and notice when they stop answering.
	go func() {
		for range time.Tick(server.MetricsEvery) {
			srv.PollMetrics()
		}
	}()
	slog.Info("API listening", "socket", socket)
	hs := &http.Server{Handler: srv.Handler(), ConnContext: server.ConnContext}
	go func() { log.Fatal(hs.Serve(ln)) }()
	// Supervisors report changes from now on; ask them where things stand.
	go func() {
		if err := rn.Supervised(srv.Recovered); err != nil {
			slog.Error("asking supervisors", "err", err)
		}
	}()

	dialBox := func(t proxy.Target) (net.Conn, error) {
		return rn.Dial(t.Box, t.Addr)
	}
	bl, err := listenUnix(o.Broker, o.ProxyGroup)
	if err != nil {
		return err
	}
	slog.Info("proxy broker listening", "socket", o.Broker)
	go func() {
		log.Fatal(proxy.ServeBroker(bl.(*net.UnixListener), table, dialBox))
	}()
	if o.EdgeBroker != "" {
		ebl, err := listenUnix(o.EdgeBroker, o.EdgeGroup)
		if err != nil {
			return err
		}
		slog.Info("edge broker listening", "socket", o.EdgeBroker)
		go func() {
			log.Fatal(proxy.ServeBrokerFunc(ebl.(*net.UnixListener), edgeTableFor, dialBox))
		}()
	}

	// Boxes are their units' business; they outlive the daemon.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	slog.Info("exiting", "signal", <-sigs)
	return nil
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

// serveProxy is the proxy: :80 and :443 for the exposed hosts, which it
// learns from the daemon, as it does connections to their boxes (see
// proxy.ServeBroker). It needs nothing of the host but those ports, the
// broker socket and its own state dir for certificates.
func serveProxy(o proxyOptions) error {
	if err := checkDomain(&o.Domain); err != nil {
		return err
	}
	setupLog()

	px := &proxy.Server{Domain: o.Domain, Backend: &proxy.UnixBroker{Socket: o.Broker}}
	if err := px.Refresh(); err != nil {
		slog.Warn("no routes from the daemon yet", "err", err)
	}
	go func() {
		for range time.Tick(5 * time.Second) {
			if err := px.Refresh(); err != nil {
				slog.Error("routes", "err", err)
			}
		}
	}()

	// Certificates are only issued on demand, during the first TLS
	// handshake for an exposed host; every other name, and a handshake
	// without one, is refused with unrecognized_name.
	https := proxyServer(":443", px)
	tlsCfg, http80, err := buildProxyTLS(o, px.HostPolicy, px.KnownNamesOnly)
	if err != nil {
		return err
	}
	https.TLSConfig = tlsCfg
	go func() { log.Fatal(proxyServer(":80", http80).ListenAndServe()) }()
	slog.Info("proxy listening", "version", version, "domain", o.Domain, "http", ":80", "https", ":443", "broker", o.Broker)
	return https.ListenAndServeTLS("", "")
}

func buildProxyTLS(
	o proxyOptions,
	hostPolicy func(context.Context, string) error,
	wrapGetCert func(func(*tls.ClientHelloInfo) (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error),
) (*tls.Config, http.Handler, error) {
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
		// :80 hands out the CA certificate on the root domain, for
		// clients to trust, and redirects everything else to HTTPS.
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
		// :80 answers ACME challenges and redirects everything else to HTTPS.
		http80 = m.HTTPHandler(nil)
	}
	tlsCfg.GetCertificate = wrapGetCert(tlsCfg.GetCertificate)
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

// lock takes an exclusive lock on dir for the life of the process, so
// only one daemon serves it.
func lock(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	// Released when the process exits.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("%s is in use by another cyac daemon", dir)
	}
	return nil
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
func listenUnix(path, group string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	os.Remove(path) // stale socket from an earlier run; the store lock rules out a live one
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if group == "" {
		return ln, os.Chmod(path, 0o600)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		ln.Close()
		return nil, err
	}
	gid, _ := strconv.Atoi(g.Gid)
	if err := os.Chown(path, 0, gid); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, os.Chmod(path, 0o660)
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
	switch {
	case bareLocal && len(edges) == 1:
		fmt.Printf("make one with: cyac token create <box> [<pname>] (or with --edge %s)\n", edges[0])
	case bareLocal && len(edges) > 1:
		fmt.Println("make one with: cyac token create <box> [<pname>] (or with --edge <edge>)")
	case len(edges) == 1:
		fmt.Printf("make one with: cyac token create --edge %s <box> [<pname>]\n", edges[0])
	case len(edges) > 1:
		fmt.Println("make one with: cyac token create --edge <edge> <box> [<pname>]")
	case bareLocal:
		fmt.Println("make one with: cyac token create <box> [<pname>]")
	}
}
