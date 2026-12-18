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
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/client"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/edge"
	"github.com/makethisright/cy/internal/proxy"
)

func edgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "edge",
		GroupID: "access",
		Short:   "Serve, connect, or inspect a remote edge proxy",
	}

	var keyOut string
	var keyForce bool
	keygen := &cobra.Command{
		Use:   "keygen",
		Short: "Generate an ML-DSA-87 edge keypair and print its SPKI pin",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if keyOut == "" {
				return errors.New("--out is required")
			}
			id, err := edge.GenerateKeyFile(keyOut, keyForce)
			if err != nil {
				return err
			}
			fmt.Println(id.Pin)
			return nil
		},
	}
	keygen.Flags().StringVar(&keyOut, "out", "", "path to write the private key PEM (required)")
	keygen.Flags().BoolVar(&keyForce, "force", false, "overwrite an existing key file")

	pin := &cobra.Command{
		Use:   "pin <key-file>",
		Short: "Print the SPKI pin of an existing edge key file",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := edge.LoadIdentity(args[0])
			if err != nil {
				return err
			}
			fmt.Println(id.Pin)
			return nil
		},
	}

	var so edgeServeOptions
	serve := &cobra.Command{
		Use:   "serve",
		Short: "Serve :80 and :443 for tunneled edge peers (and optionally local boxes)",
		Long: `Runs the edge proxy server, accepting PQC mTLS 1.3 + yamux backhaul
tunnels from internal cyac hosts. With --broker, also serves local boxes on the
same node alongside tunneled peers.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return serveEdge(so) },
	}
	f := serve.Flags()
	f.StringVar(&so.Domain, "domain", "", "root domain served by the edge (required)")
	f.StringVar(&so.TunnelName, "tunnel-name", "", "SNI hostname for demuxing edge tunnels on :443")
	f.StringVar(&so.TunnelListen, "tunnel-listen", "", "optional dedicated TCP address for edge tunnels (e.g. 10.77.0.1:7443)")
	f.StringVar(&so.Key, "key", "", "edge private key PEM (ML-DSA-65+, ECDSA P-384+, or newer) (required)")
	f.StringArrayVar(&so.Peers, "peer", nil, "allowed peer as <name>=sha256/<pin> (repeatable)")
	f.StringVar(&so.Broker, "broker", "", "optional local daemon broker socket to also serve local boxes (combined mode)")
	f.StringVar(&so.Email, "acme-email", "", "contact address for Let's Encrypt")
	f.BoolVar(&so.LocalCA, "local-ca", false, "issue certificates from a local CA instead of Let's Encrypt")
	f.StringVar(&so.CACert, "ca-cert", "", "local CA certificate (PEM); with --ca-key")
	f.StringVar(&so.CAKey, "ca-key", "", "local CA private key (PEM)")
	f.StringVar(&so.State, "state", env("STATE_DIRECTORY", "/var/lib/cyac-edge"), "where certificates are kept")

	var co edgeConnectOptions
	connect := &cobra.Command{
		Use:   "connect",
		Short: "Connect this host's edge broker to a remote edge server",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return connectEdge(co) },
	}
	f = connect.Flags()
	f.StringVar(&co.Name, "name", proxy.RemoteEdge, "endpoint name registered with the daemon")
	f.StringVar(&co.Server, "server", "", "edge server URL: tls://<host>:443 or tcp://<host>:<port> (required)")
	f.StringVar(&co.ServerName, "server-name", "", "TLS SNI hostname (defaults to host from --server)")
	f.StringVar(&co.ServerPin, "server-pin", "", "server SPKI pin as sha256/<base64> (required)")
	f.StringVar(&co.Key, "key", "", "edge private key PEM (ML-DSA-65+, ECDSA P-384+, or newer) (required)")
	f.IntVar(&co.Sessions, "sessions", 2, "concurrent mTLS + yamux sessions")
	f.StringVar(&co.Broker, "broker", proxy.DefaultEdgeBroker, "daemon's edge broker socket")
	f.StringVar(&co.Socket, "socket", env("CYAC_SOCKET", api.DefaultSocket), "daemon API socket for attach/detach")

	status := &cobra.Command{
		Use:   "status",
		Short: "Show active endpoints, sessions, RTT, and assigned hostnames",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return edgeStatus(apiClient()) },
	}

	cmd.AddCommand(keygen, pin, serve, connect, status)
	return cmd
}

type edgeServeOptions struct {
	proxyOptions
	TunnelName   string
	TunnelListen string
	Key          string
	Peers        []string
}

func parsePeers(raw []string) (map[string][32]byte, error) {
	peers := make(map[string][32]byte, len(raw))
	for _, entry := range raw {
		name, pinStr, ok := strings.Cut(entry, "=")
		if !ok || name == "" || pinStr == "" {
			return nil, fmt.Errorf("bad --peer %q: want <name>=sha256/<pin>", entry)
		}
		pin, err := edge.ParsePin(pinStr)
		if err != nil {
			return nil, fmt.Errorf("peer %q: %w", name, err)
		}
		peers[name] = pin
	}
	return peers, nil
}

func serveEdge(o edgeServeOptions) error {
	if err := checkDomain(&o.Domain); err != nil {
		return err
	}
	if o.Key == "" {
		return errors.New("--key is required")
	}
	if o.TunnelName == "" && o.TunnelListen == "" {
		return errors.New("set --tunnel-name (to share :443) or --tunnel-listen")
	}
	if o.TunnelName != "" {
		if err := checkDomain(&o.TunnelName); err != nil {
			return fmt.Errorf("--tunnel-name: %w", err)
		}
		if strings.EqualFold(o.TunnelName, o.Domain) {
			return errors.New("--tunnel-name must differ from --domain")
		}
	}
	peers, err := parsePeers(o.Peers)
	if err != nil {
		return err
	}
	id, err := edge.LoadIdentity(o.Key)
	if err != nil {
		return err
	}
	setupLog()
	slog.Info("edge identity loaded", "pin", id.Pin, "peers", len(peers))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	tb := edge.NewTunnelBackend(o.Domain)
	var backend proxy.Backend = tb
	if o.Broker != "" {
		backend = &edge.MultiBackend{
			Local:  &proxy.UnixBroker{Socket: o.Broker},
			Tunnel: tb,
		}
	}

	px := &proxy.Server{Domain: o.Domain, Backend: backend}
	tb.OnChange = func() {
		if err := px.Refresh(); err != nil {
			slog.Warn("edge refresh", "err", err)
		}
	}
	if err := px.Refresh(); err != nil {
		slog.Warn("initial routes refresh", "err", err)
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := px.Refresh(); err != nil {
					slog.Error("routes", "err", err)
				}
			}
		}
	}()

	hostPolicy := func(ctx context.Context, host string) error {
		if o.TunnelName != "" && strings.EqualFold(host, o.TunnelName) {
			return errors.New("tunnel host excluded from public certificates")
		}
		return px.HostPolicy(ctx, host)
	}
	httpsTLS, http80, err := buildProxyTLS(o.proxyOptions, hostPolicy, px.KnownNamesOnly)
	if err != nil {
		return err
	}
	edgeTLS := edge.ServerTLSConfig(id, peers)

	onTunnel := func(tc *tls.Conn, peer string) {
		slog.Info("edge peer connected", "peer", peer, "remote", tc.RemoteAddr())
		err := tb.Accept(ctx, tc, peer)
		slog.Info("edge peer disconnected", "peer", peer, "err", err)
	}

	var tln net.Listener
	if o.TunnelListen != "" {
		tln, err = net.Listen("tcp", o.TunnelListen)
		if err != nil {
			return err
		}
		slog.Info("edge tunnel listener", "addr", o.TunnelListen)
		go func() {
			defer tln.Close()
			for {
				raw, err := tln.Accept()
				if err != nil {
					if ctx.Err() == nil {
						slog.Error("tunnel accept", "err", err)
					}
					return
				}
				go func(c net.Conn) {
					tc := tls.Server(c, edgeTLS)
					hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
					err := tc.HandshakeContext(hctx)
					cancel()
					if err != nil {
						tc.Close()
						return
					}
					if tc.ConnectionState().NegotiatedProtocol != edge.ALPN {
						tc.Close()
						return
					}
					peer, ok := edge.PeerName(tc, peers)
					if !ok {
						tc.Close()
						return
					}
					onTunnel(tc, peer)
				}(raw)
			}
		}()
	}

	httpSrv := proxyServer(":80", http80)
	httpsSrv := proxyServer(":443", px)
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		if tln != nil {
			tln.Close()
		}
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

	if o.TunnelName != "" {
		raw443, err := net.Listen("tcp", ":443")
		if err != nil {
			return err
		}
		demux := edge.NewDemuxListener(raw443, o.TunnelName, edgeTLS, httpsTLS, peers, onTunnel)
		slog.Info("edge proxy listening", "version", version, "domain", o.Domain, "tunnel_name", o.TunnelName, "broker", o.Broker)
		if err := httpsSrv.Serve(demux); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		<-shutdownDone
		return nil
	}
	httpsSrv.TLSConfig = httpsTLS
	slog.Info("edge proxy listening", "version", version, "domain", o.Domain, "tunnel_listen", o.TunnelListen, "broker", o.Broker)
	if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	return nil
}

type edgeConnectOptions struct {
	Name       string
	Server     string
	ServerName string
	ServerPin  string
	Key        string
	Sessions   int
	Broker     string
	Socket     string
}

func connectEdge(o edgeConnectOptions) error {
	if o.Name == "" {
		o.Name = proxy.RemoteEdge
	}
	if !conf.ValidName(o.Name) || o.Name == proxy.LocalEdge {
		return fmt.Errorf("invalid --name %q", o.Name)
	}
	if o.Server == "" {
		return errors.New("--server is required")
	}
	if o.ServerPin == "" {
		return errors.New("--server-pin is required")
	}
	if o.Key == "" {
		return errors.New("--key is required")
	}
	u, err := url.Parse(o.Server)
	if err != nil || (u.Scheme != "tls" && u.Scheme != "tcp") || u.Host == "" {
		return fmt.Errorf("bad --server %q: want tls://<host>:<port> or tcp://<host>:<port>", o.Server)
	}
	addr := u.Host
	if u.Port() == "" {
		if u.Scheme == "tls" {
			addr = net.JoinHostPort(u.Hostname(), "443")
		} else {
			return fmt.Errorf("bad --server %q: port required for tcp://", o.Server)
		}
	}
	serverName := o.ServerName
	if serverName == "" {
		serverName = u.Hostname()
	}
	serverPin, err := edge.ParsePin(o.ServerPin)
	if err != nil {
		return err
	}
	id, err := edge.LoadIdentity(o.Key)
	if err != nil {
		return err
	}
	setupLog()
	slog.Info("edge connector starting", "name", o.Name, "server", o.Server, "sni", serverName, "pin", id.Pin, "sessions", o.Sessions)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	apiCli := client.New(o.Socket).WithTimeout(5 * time.Second)
	tlsCfg := edge.ClientTLSConfig(id, serverName, serverPin)
	epPath := "/v1/endpoints/" + url.PathEscape(o.Name)

	detach := func() error {
		if err := apiCli.Do("DELETE", epPath, nil, nil); err != nil {
			slog.Warn("edge detach failed", "name", o.Name, "err", err)
			return err
		}
		return nil
	}

	conn := &edge.Connector{
		Broker:   &proxy.UnixBroker{Socket: o.Broker, Edge: o.Name},
		Sessions: o.Sessions,
		Dial: func(ctx context.Context) (net.Conn, error) {
			d := &tls.Dialer{
				NetDialer: &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second},
				Config:    tlsCfg,
			}
			return d.DialContext(ctx, "tcp", addr)
		},
		OnAttach: func(ack edge.StateAck, sessions int, rtt time.Duration) error {
			req := api.EdgeAttach{
				Domain:   ack.Domain,
				Hosts:    ack.Hosts,
				Sessions: sessions,
				RTT:      rtt,
			}
			if err := apiCli.Do("PUT", epPath, req, nil); err != nil {
				slog.Warn("edge attach failed", "name", o.Name, "err", err)
				return err
			}
			slog.Info("edge attached", "name", o.Name, "domain", ack.Domain, "sessions", sessions, "rtt", rtt.Round(time.Millisecond), "hosts", len(ack.Hosts))
			return nil
		},
		OnDetach: func() error {
			slog.Info("all edge sessions down, detaching", "name", o.Name)
			return detach()
		},
	}
	_ = conn.Run(ctx)
	return nil
}

func edgeStatus(c *client.Client) error {
	var eps []api.EndpointStatus
	if err := c.Do("GET", "/v1/endpoints", nil, &eps); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ENDPOINT\tSTATE\tDOMAIN\tSESSIONS\tRTT\tHOSTS")
	for _, ep := range eps {
		state := "detached"
		if ep.Active {
			state = "active"
		}
		domain := ep.Domain
		if domain == "" {
			domain = "-"
		}
		sessions := "-"
		if ep.Sessions > 0 {
			sessions = fmt.Sprintf("%d", ep.Sessions)
		}
		rtt := "-"
		if ep.RTT > 0 {
			rtt = ep.RTT.Round(time.Millisecond).String()
		}
		hosts := "-"
		if len(ep.Hosts) > 0 {
			hosts = fmt.Sprintf("%d", len(ep.Hosts))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", ep.Name, state, domain, sessions, rtt, hosts)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, ep := range eps {
		if len(ep.Hosts) == 0 {
			continue
		}
		fmt.Printf("\n%s assigned hosts:\n", ep.Name)
		for _, k := range slices.Sorted(maps.Keys(ep.Hosts)) {
			fmt.Printf("  %s -> https://%s\n", k, ep.Hosts[k])
		}
	}
	return nil
}
