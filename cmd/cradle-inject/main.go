// Command cradle-inject is a reverse proxy that adds one header to every
// request it forwards. Services with Type=inject run it: boxes on a
// network with a route to the service call it over plain HTTP, and it calls
// the upstream with a secret (an API key, say) that the boxes never see.
//
// The header's value comes from a file, normally from the unit's
// LoadCredential=, read once at start. Restart the unit to pick up a new
// one.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	listen := flag.String("listen", ":8080", "address to serve on")
	upstream := flag.String("upstream", "", "URL to forward to; the request's path is appended to its path")
	header := flag.String("header", "Authorization", "header to set on every request")
	file := flag.String("value-file", "", "file holding the header's value, e.g. %d/<name> in a unit")
	prefix := flag.String("prefix", "", `put before the file's contents, e.g. "Bearer "`)
	dns := flag.String("dns", os.Getenv("CRADLE_DNS"), "DNS server address (host or host:port) for upstream lookups; empty uses system resolver")
	flag.Parse()

	value, err := readValue(*file)
	if err != nil {
		log.Fatal(err)
	}
	h, err := handler(*upstream, *header, *prefix+value, *dns)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("forwarding %s to %s, setting %s", *listen, *upstream, http.CanonicalHeaderKey(*header))
	srv := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 30 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// readValue reads the header's value from path, without the trailing
// newline that files written by hand usually have.
func readValue(path string) (string, error) {
	if path == "" {
		return "", errors.New("-value-file is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" || strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("%s: want one non-empty line", path)
	}
	return v, nil
}

// handler forwards every request to upstream with header set to value,
// replacing any value the caller sent. It adds no X-Forwarded-* headers
// and drops the caller's, so the upstream learns nothing about the boxes.
// When dnsAddr is set, upstream lookups dial it directly instead of relying
// on /etc/resolv.conf.
func handler(upstream, header, value, dnsAddr string) (http.Handler, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("-upstream %q: want an http or https URL", upstream)
	}
	if header == "" {
		return nil, errors.New("-header is required")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if dnsAddr != "" {
		if _, _, err := net.SplitHostPort(dnsAddr); err != nil {
			dnsAddr = net.JoinHostPort(dnsAddr, "53")
		}
		if _, _, err := net.SplitHostPort(dnsAddr); err != nil {
			return nil, fmt.Errorf("-dns %q: %w", dnsAddr, err)
		}
		dialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
			Resolver: &net.Resolver{
				PreferGo: true,
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, dnsAddr)
				},
			},
		}
		tr.DialContext = dialer.DialContext
	}
	return &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u) // also sends the upstream's Host
			r.Out.Header.Set(header, value)
		},
		// Stream responses as they come, for server-sent events.
		FlushInterval: -1,
	}, nil
}
