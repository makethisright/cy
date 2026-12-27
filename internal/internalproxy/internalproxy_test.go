package internalproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/localca"
)

func TestBuildAndExposedByNetwork(t *testing.T) {
	c := &conf.Config{
		Networks: map[string]*conf.Network{
			"dev":    {Name: "dev", Index: 1, Routes: []conf.Route{{Service: "direct"}}},
			"other":  {Name: "other", Index: 2, Routes: []conf.Route{{Service: "direct"}}},
			"sealed": {Name: "sealed", Index: 3},
		},
		Boxes: map[string]*conf.Box{
			"web": {Name: "web", Network: "dev", Address: netip.MustParseAddr("10.44.1.3")},
			"api": {Name: "api", Network: "other", Address: netip.MustParseAddr("10.44.2.3")},
			"iso": {Name: "iso", Network: "sealed", Address: netip.MustParseAddr("10.44.3.3")},
		},
	}
	endpoints := []Endpoint{
		{Name: "local", Domain: "boxes.example.com", HTTPSPort: 443},
		{Name: "alt", Domain: "alt.internal", HTTPSPort: 8443},
	}
	rules := []core.Rule{
		core.Expose("local", "web", "app", 8000, false),
		core.Expose("alt", "web", "app", 8000, false),
		core.Expose("local", "api", "http", 9000, true),
		core.Expose("local", "iso", "http", 7000, false),
	}

	exposed := ExposedByNetwork(c, rules, endpoints)
	if !slices.Equal(exposed["dev"], []string{"app.web.alt.internal", "app.web.boxes.example.com"}) {
		t.Errorf("dev exposed = %v", exposed["dev"])
	}
	if !slices.Equal(exposed["other"], []string{"http.api.boxes.example.com"}) {
		t.Errorf("other exposed = %v", exposed["other"])
	}
	if _, ok := exposed["sealed"]; ok {
		t.Errorf("sealed network should not have exposed hosts: %v", exposed["sealed"])
	}

	tbl := Build(c, rules, endpoints, conf.DefaultTenant)
	if len(tbl.Networks) != 2 {
		t.Fatalf("got %d networks, want 2", len(tbl.Networks))
	}
	if got := tbl.Networks[0].Hosts["app.web.boxes.example.com"]; got != (Target{Addr: netip.MustParseAddr("10.44.1.3"), Port: 8000, HTTPSPort: 443}) {
		t.Errorf("dev target = %+v", got)
	}
	if got := tbl.Networks[0].Hosts["app.web.alt.internal"]; got != (Target{Addr: netip.MustParseAddr("10.44.1.3"), Port: 8000, HTTPSPort: 8443}) {
		t.Errorf("dev alt target = %+v", got)
	}
	if _, leaked := tbl.Networks[0].Hosts["http.api.boxes.example.com"]; leaked {
		t.Error("other network's host leaked into dev")
	}

	if got := FirewallPorts(endpoints); !slices.Equal(got, []int{80, 443, 8443}) {
		t.Errorf("FirewallPorts = %v, want [80 443 8443]", got)
	}
}

func TestServerTLSAndIsolation(t *testing.T) {
	// Start a fake upstream box server on 127.0.0.1.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Host", r.Host)
		w.Header().Set("X-Seen-Proto", r.Header.Get("X-Forwarded-Proto"))
		_, _ = io.WriteString(w, "hello from box")
	}))
	defer upstream.Close()
	upHost, upPortStr, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	upPort, _ := strconv.Atoi(upPortStr)

	dir := t.TempDir()
	ca, err := localca.LoadOrRecreate(filepath.Join(dir, "ca"), "boxes.example.com")
	if err != nil {
		t.Fatal(err)
	}
	ca.HostPolicy = func(context.Context, string) error { return nil }

	tableFile := filepath.Join(dir, "default.json")
	tbl := Table{
		Networks: []Network{
			{
				From: netip.MustParsePrefix("127.0.0.0/8"),
				Hosts: map[string]Target{
					"app.web.boxes.example.com": {
						Addr:      netip.MustParseAddr(upHost),
						Port:      upPort,
						HTTPSPort: 443,
					},
				},
			},
			{
				From: netip.MustParsePrefix("10.44.2.0/24"),
				Hosts: map[string]Target{
					"secret.other.boxes.example.com": {
						Addr:      netip.MustParseAddr(upHost),
						Port:      upPort,
						HTTPSPort: 443,
					},
				},
			},
		},
	}
	data, _ := json.Marshal(tbl)
	if err := publish(tableFile, data); err != nil {
		t.Fatal(err)
	}

	srv := &Server{File: tableFile, CA: ca}
	ts := httptest.NewUnstartedServer(srv.HTTPSHandler(443))
	ts.TLS = &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: srv.GetCertificate,
	}
	ts.StartTLS()
	defer ts.Close()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca.PEM())

	dialToTS := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:     dialToTS,
			TLSClientConfig: &tls.Config{RootCAs: roots},
		},
	}

	// Known host on client's network succeeds with verified TLS.
	resp, err := client.Get("https://app.web.boxes.example.com/hello")
	if err != nil {
		t.Fatalf("GET exposed host: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "hello from box" {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Seen-Host"); got != "app.web.boxes.example.com" {
		t.Errorf("X-Seen-Host = %q, want app.web.boxes.example.com", got)
	}
	if got := resp.Header.Get("X-Seen-Proto"); got != "https" {
		t.Errorf("X-Seen-Proto = %q, want https", got)
	}

	// Host on another network must be rejected at TLS handshake.
	if _, err := client.Get("https://secret.other.boxes.example.com/"); err == nil {
		t.Error("expected TLS error for host on another network")
	}

	// HTTP redirect works for known host and 404s for another network's host.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://app.web.boxes.example.com/foo?x=1", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	srv.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://app.web.boxes.example.com/foo?x=1" {
		t.Errorf("HTTP redirect: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "http://secret.other.boxes.example.com/", nil)
	req2.RemoteAddr = "127.0.0.1:12345"
	srv.HTTPHandler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Errorf("HTTP redirect for other network: code=%d, want 404", rec2.Code)
	}
}
