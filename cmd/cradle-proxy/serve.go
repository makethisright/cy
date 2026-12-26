package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/acme/autocert"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/localca"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/link"
	"github.com/makethisright/cradle/internal/proxy/tunnel"
)

type serveOptions struct {
	Sites     []string
	Tunnel    string // address
	Key       string
	Peers     []string
	HTTPPort  int
	HTTPSPort int
	Email     string // for Let's Encrypt
	LocalCA   bool
	CACert    string // a local CA of one's own
	CAKey     string
	State     string // certificates and the session key
}

func serveCmd() *cobra.Command {
	var o serveOptions
	cmd := &cobra.Command{
		Use:   "serve --site <domain>=<source>...",
		Short: "Serve HTTP and HTTPS for the exposed ports of one or more daemons",
		Long: `Serves box b's port p at https://p.b.<domain>, for each --site. The source of
a site is an endpoint of a daemon: unix:<socket> on this host, or peer:<name>
on another host, whose relay connects to --tunnel.

Certificates are from Let's Encrypt, or from a local CA (offline hosts;
http://<domain>/ca.crt). On other ports than 80 and 443, use a local CA: Let's
Encrypt only connects to those.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return serve(o) },
	}
	f := cmd.Flags()
	f.StringArrayVar(&o.Sites, "site", nil, "a root domain and its source, <domain>=unix:<socket> or <domain>=peer:<name> (repeatable)")
	f.StringVar(&o.Tunnel, "tunnel", "", "address for the relays of other hosts, such as :7443")
	f.StringVar(&o.Key, "key", "", "with --tunnel: this side's private key (see keygen)")
	f.StringArrayVar(&o.Peers, "peer", nil, "with --tunnel: a relay and the pin of its key, <name>=sha256/<base64> (repeatable)")
	f.IntVar(&o.HTTPPort, "http-port", 80, "port for HTTP, which redirects to HTTPS")
	f.IntVar(&o.HTTPSPort, "https-port", 443, "port for HTTPS")
	f.StringVar(&o.Email, "acme-email", "", "contact address for Let's Encrypt")
	f.BoolVar(&o.LocalCA, "local-ca", false, "issue certificates from a local CA in <state>/ca instead of Let's Encrypt")
	f.StringVar(&o.CACert, "ca-cert", "", "local CA certificate (PEM); with --ca-key")
	f.StringVar(&o.CAKey, "ca-key", "", "local CA private key (PEM)")
	f.StringVar(&o.State, "state", cmp.Or(os.Getenv("STATE_DIRECTORY"), "/var/lib/cradle-proxy"), "where certificates and the key of the session cookies are kept")
	cmd.MarkFlagRequired("site")
	cmd.MarkFlagsRequiredTogether("tunnel", "key", "peer")
	cmd.MarkFlagsRequiredTogether("ca-cert", "ca-key")
	return cmd
}

func serve(o serveOptions) error {
	peers, err := parsePeers(o.Peers)
	if err != nil {
		return err
	}
	var tun *tunnel.Server
	if o.Tunnel != "" {
		id, err := tunnel.LoadIdentity(o.Key)
		if err != nil {
			return err
		}
		tun = tunnel.NewServer(id, peers)
	}
	parsed, err := parseSites(o.Sites, o.HTTPSPort, func(peer string) (link.Source, error) {
		if _, ok := peers[peer]; !ok {
			return nil, fmt.Errorf("no --peer %s", peer)
		}
		return link.NewClient(func(ctx context.Context) (net.Conn, error) { return tun.Dial(ctx, peer) }), nil
	})
	if err != nil {
		return err
	}
	applog.Setup()
	sessions, err := auth.LoadSessions(filepath.Join(o.State, "session.key"))
	if err != nil {
		return err
	}
	var sites proxy.Sites
	var domains []string
	for _, c := range parsed {
		sites = append(sites, proxy.New(c, sessions, token.New(c.Token)))
		domains = append(domains, c.Domain)
	}
	tlsConfig, onHTTP, err := certificates(o, sites, domains)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()

	ended := make(chan error, 3) // of each server below
	if tun != nil {
		ln, err := net.Listen("tcp", o.Tunnel)
		if err != nil {
			return err
		}
		go func() { ended <- tun.Serve(ctx, ln) }()
	}
	for _, s := range sites {
		go s.Run(ctx)
	}
	httpServer, httpsServer := newServer(o.HTTPPort, onHTTP), newServer(o.HTTPSPort, sites)
	httpsServer.TLSConfig = tlsConfig
	go func() { ended <- httpServer.ListenAndServe() }()
	go func() { ended <- httpsServer.ListenAndServeTLS("", "") }()
	slog.Info("serving", "version", version, "sites", domains, "http_port", o.HTTPPort, "https_port", o.HTTPSPort, "tunnel", o.Tunnel)

	select {
	case err := <-ended:
		if ctx.Err() == nil {
			return err
		}
	case <-ctx.Done():
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Requests that take longer than that are cut off, as they are by a stop.
	httpServer.Shutdown(ctx)
	httpsServer.Shutdown(ctx)
	return nil
}

func parsePeers(args []string) (map[string][32]byte, error) {
	peers := map[string][32]byte{}
	for _, s := range args {
		name, p, ok := strings.Cut(s, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("bad peer %q, want <name>=sha256/<base64>", s)
		}
		pin, err := tunnel.ParsePin(p)
		if err != nil {
			return nil, err
		}
		for other, has := range peers {
			if other == name || has == pin {
				return nil, fmt.Errorf("peers %s and %s have the same name or pin", other, name)
			}
		}
		peers[name] = pin
	}
	return peers, nil
}

// parseSites returns each site with its source.
func parseSites(args []string, httpsPort int, fromPeer func(string) (link.Source, error)) ([]*proxy.Cache, error) {
	var sites []link.Site
	var out []*proxy.Cache
	for _, s := range args {
		d, from, _ := strings.Cut(s, "=")
		domain, err := link.Domain(d)
		if err != nil {
			return nil, err
		}
		var src link.Source
		if peer, ok := strings.CutPrefix(from, "peer:"); ok {
			src, err = fromPeer(peer)
		} else {
			var socket string
			socket, err = socketPath(from)
			src = unixSource(socket)
		}
		if err != nil {
			return nil, fmt.Errorf("site %s: %w", domain, err)
		}
		site := link.Site{Domain: domain, HTTPSPort: httpsPort}
		sites = append(sites, site)
		out = append(out, proxy.NewCache(site, src))
	}
	return out, link.Separate(sites)
}

// certificates is how HTTPS gets them, and what answers over HTTP.
func certificates(o serveOptions, sites proxy.Sites, domains []string) (*tls.Config, http.Handler, error) {
	if !o.LocalCA && o.CACert == "" {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			Email:      o.Email,
			HostPolicy: sites.HostPolicy,
			Cache:      autocert.DirCache(filepath.Join(o.State, "acme")),
		}
		var fallback http.Handler // nil: autocert's own redirect, to port 443
		if o.HTTPSPort != 443 {
			fallback = toHTTPS(o.HTTPSPort)
		}
		cfg := m.TLSConfig()
		cfg.GetCertificate = sites.KnownNamesOnly(cfg.GetCertificate)
		return cfg, m.HTTPHandler(fallback), nil
	}
	var ca *localca.CA
	var err error
	if o.CACert != "" {
		ca, err = localca.Load(o.CACert, o.CAKey)
	} else {
		ca, err = localca.LoadOrCreate(filepath.Join(o.State, "ca"), domains...)
	}
	if err != nil {
		return nil, nil, err
	}
	ca.HostPolicy = sites.HostPolicy
	slog.Info("local CA", "sha256", ca.Fingerprint(), "url", "http://"+withPort(domains[0], o.HTTPPort)+"/ca.crt")
	return &tls.Config{GetCertificate: sites.KnownNamesOnly(ca.GetCertificate)}, caHandler(domains, ca.PEM(), o.HTTPSPort), nil
}

// caHandler serves the local CA certificate at http://<domain>/ca.crt and
// redirects every other request to HTTPS.
func caHandler(domains []string, caPEM []byte, httpsPort int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ca.crt" && slices.Contains(domains, strings.ToLower(withoutPort(r.Host))) {
			w.Header().Set("Content-Type", "application/x-x509-ca-cert")
			w.Write(caPEM)
			return
		}
		toHTTPS(httpsPort).ServeHTTP(w, r)
	})
}

// toHTTPS redirects every request to the same host on port.
func toHTTPS(port int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+link.AddPort(withoutPort(r.Host), port)+r.URL.RequestURI(), http.StatusFound)
	})
}

func withoutPort(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	return host
}

func withPort(host string, httpPort int) string {
	if httpPort == 80 {
		return host
	}
	return fmt.Sprintf("%s:%d", host, httpPort)
}

// newServer has timeouts for slow or idle clients. The proxy lifts the
// read and write timeouts once a grant lets a request through, so uploads,
// long polls, streams and websockets take as long as they take.
func newServer(port int, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}
