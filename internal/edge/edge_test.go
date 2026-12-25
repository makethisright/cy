package edge

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/token"
)

func tlsHandshake(t *testing.T, srvCfg, cliCfg *tls.Config) (*tls.Conn, error, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srvCh := make(chan struct {
		c   *tls.Conn
		err error
	}, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			srvCh <- struct {
				c   *tls.Conn
				err error
			}{nil, err}
			return
		}
		t.Cleanup(func() { raw.Close() })
		tc := tls.Server(raw, srvCfg)
		srvCh <- struct {
			c   *tls.Conn
			err error
		}{tc, tc.Handshake()}
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	cliErr := tls.Client(raw, cliCfg).Handshake()
	res := <-srvCh
	return res.c, cliErr, res.err
}

func TestKeygenPinAndPQCHandshake(t *testing.T) {
	srvPath := filepath.Join(t.TempDir(), "server.key")
	if _, err := GenerateKeyFile(srvPath, false); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKeyFile(srvPath, false); err == nil {
		t.Fatal("overwrote existing key without force")
	}
	// With force, an overly permissive file (0644) must be tightened to 0600.
	if err := os.Chmod(srvPath, 0o644); err != nil {
		t.Fatal(err)
	}
	srvID, err := GenerateKeyFile(srvPath, true)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(srvPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("forced key mode = %v, err = %v, want 0600", fi.Mode().Perm(), err)
	}
	loaded, err := LoadIdentity(srvPath)
	if err != nil || loaded.Pin != srvID.Pin {
		t.Fatalf("LoadIdentity = %v, %v; want %s", loaded, err, srvID.Pin)
	}
	if parsed, err := ParsePin(loaded.Pin); err != nil || parsed != srvID.Hash {
		t.Fatalf("ParsePin: %v %x", err, parsed)
	}

	cliID, err := generateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peers := map[string][32]byte{"home": cliID.Hash}

	// 1. Valid PQC mTLS 1.3 handshake succeeds and identifies peer.
	srvTLS, cliErr, srvErr := tlsHandshake(t, ServerTLSConfig(srvID, peers), ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash))
	if cliErr != nil || srvErr != nil {
		t.Fatalf("PQC handshake: cli=%v srv=%v", cliErr, srvErr)
	}
	if peer, ok := PeerName(srvTLS, peers); !ok || peer != "home" {
		t.Errorf("PeerName = %q %v", peer, ok)
	}
	if st := srvTLS.ConnectionState(); st.Version != tls.VersionTLS13 || st.NegotiatedProtocol != ALPN {
		t.Errorf("unexpected TLS state: version=%x alpn=%q", st.Version, st.NegotiatedProtocol)
	}

	// 2. Classical-only clients (no ML-KEM) must be refused.
	for _, curves := range [][]tls.CurveID{
		{tls.X25519, tls.CurveP256},
		{tls.CurveP384, tls.CurveP521},
	} {
		weakCfg := ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash)
		weakCfg.CurvePreferences = curves
		if _, ce, se := tlsHandshake(t, ServerTLSConfig(srvID, peers), weakCfg); ce == nil || se == nil {
			t.Fatalf("classical-only client %v was not refused: cli=%v srv=%v", curves, ce, se)
		}
	}

	// 3. Unknown client pin must be refused.
	otherID, err := generateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, se := tlsHandshake(t, ServerTLSConfig(srvID, peers), ClientTLSConfig(otherID, "tunnel.edge.test", srvID.Hash)); se == nil {
		t.Fatal("unknown client pin was not refused")
	}
}

func TestKeyPolicy(t *testing.T) {
	m87, _ := mldsa.GenerateKey(mldsa.MLDSA87())
	m65, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	for _, pub := range []any{m87.Public(), m65.Public(), p384.Public(), struct{}{}} {
		if err := checkPublicKey(pub); err != nil {
			t.Errorf("allowed key %T rejected: %v", pub, err)
		}
	}
	if _, err := newIdentity(p384); err != nil {
		t.Errorf("ECDSA P-384 newIdentity failed: %v", err)
	}

	m44, _ := mldsa.GenerateKey(mldsa.MLDSA44())
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	for _, pub := range []any{m44.Public(), p256.Public(), edPub, rsaKey.Public()} {
		if err := checkPublicKey(pub); err == nil {
			t.Errorf("disallowed key %T was accepted", pub)
		}
	}
}

type fakeBroker struct {
	mu    sync.Mutex
	state proxy.State
	dial  func(ctx context.Context, host string, port uint16) (net.Conn, error)
}

func (f *fakeBroker) State(context.Context) (proxy.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *fakeBroker) setState(st proxy.State) {
	f.mu.Lock()
	f.state = st
	f.mu.Unlock()
}

func (f *fakeBroker) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return f.dial(ctx, host, port)
}

func TestEndToEndTunnelAndMultiBackend(t *testing.T) {
	homeApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("from-home:" + r.Host)) }))
	defer homeApp.Close()
	localApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("from-local:" + r.Host)) }))
	defer localApp.Close()

	srvID, err := generateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := generateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peers := map[string][32]byte{"home": cliID.Hash}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rawLn.Close()

	tb := NewTunnelBackend("edge.test")
	stateReady := make(chan struct{}, 4)
	tb.OnChange = func() {
		select {
		case stateReady <- struct{}{}:
		default:
		}
	}
	go ServeTunnels(ctx, rawLn, ServerTLSConfig(srvID, peers), peers, func(tc *tls.Conn, peer string) {
		_ = tb.Accept(ctx, tc, peer)
	})

	homeTok, localTok := "home-secret-token", "local-secret-token"
	homeBroker := &fakeBroker{
		state: proxy.State{
			Hosts:  map[string]proxy.HostRecord{"web.app.edge.test": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: proxy.RemoteEdge}},
			Grants: []proxy.Grant{{Hash: token.Hash(homeTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{proxy.RemoteEdge}}}},
		},
		dial: func(ctx context.Context, _ string, _ uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", homeApp.Listener.Addr().String())
		},
	}

	attached := make(chan StateAck, 4)
	conn := &Connector{
		Broker:       homeBroker,
		Sessions:     2,
		PollInterval: 50 * time.Millisecond,
		Dial: func(ctx context.Context) (net.Conn, error) {
			return (&tls.Dialer{Config: ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash)}).DialContext(ctx, "tcp", rawLn.Addr().String())
		},
		OnAttach: func(ack StateAck, _ int, _ time.Duration) error {
			select {
			case attached <- ack:
			default:
			}
			return nil
		},
	}
	go conn.Run(ctx)

	select {
	case ack := <-attached:
		if ack.Domain != "edge.test" {
			t.Fatalf("ack domain = %q", ack.Domain)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for attach")
	}
	select {
	case <-stateReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for VPS state")
	}

	localBroker := &fakeBroker{
		state: proxy.State{
			Hosts:  map[string]proxy.HostRecord{"web.localbox.edge.test": {Tenant: "default", Box: "localbox", Name: "web", Port: 9000}},
			Grants: []proxy.Grant{{Hash: token.Hash(localTok), Scope: token.Scope{Tenant: "default", Box: "localbox"}}},
		},
		dial: func(ctx context.Context, _ string, _ uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", localApp.Listener.Addr().String())
		},
	}
	px := &proxy.Server{Domain: "edge.test", Backend: &MultiBackend{Local: localBroker, Tunnel: tb}}
	if err := px.Refresh(); err != nil {
		t.Fatalf("proxy refresh: %v", err)
	}

	get := func(host, tok string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://"+host+"/", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		px.ServeHTTP(w, r)
		return w
	}

	// 1-2. Authorized requests succeed on both tunneled and local hosts.
	if w := get("web.app.edge.test", homeTok); w.Code != 200 || w.Body.String() != "from-home:web.app.edge.test" {
		t.Fatalf("home request: %d %q", w.Code, w.Body.String())
	}
	if w := get("web.localbox.edge.test", localTok); w.Code != 200 || w.Body.String() != "from-local:web.localbox.edge.test" {
		t.Fatalf("local request: %d %q", w.Code, w.Body.String())
	}
	// 3. Cross-edge token isolation.
	if w := get("web.localbox.edge.test", homeTok); w.Code != http.StatusUnauthorized {
		t.Fatalf("home token opened local box: %d", w.Code)
	}
	if w := get("web.app.edge.test", localTok); w.Code != http.StatusUnauthorized {
		t.Fatalf("local token opened home box: %d", w.Code)
	}

	// 4. Forged local-scope grant and cross-peer grants must be rejected.
	forgedLocalTok, peerBTok := "forged-local-token", "peer-b-token"
	tb.reconcilePeer("home", proxy.State{
		Hosts: map[string]proxy.HostRecord{"web.app.edge.test": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: "perimeter"}},
		Grants: []proxy.Grant{
			{Hash: token.Hash(homeTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{"perimeter"}}},
			{Hash: token.Hash(forgedLocalTok), Scope: token.Scope{Tenant: "default", Edges: []string{proxy.LocalEdge, "perimeter"}}},
		},
	})
	tb.reconcilePeer("peerB", proxy.State{
		Hosts:  map[string]proxy.HostRecord{"web.app": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: proxy.RemoteEdge}},
		Grants: []proxy.Grant{{Hash: token.Hash(peerBTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{proxy.RemoteEdge}}}},
	})
	if err := px.Refresh(); err != nil {
		t.Fatal(err)
	}
	if w := get("web.localbox.edge.test", forgedLocalTok); w.Code != http.StatusUnauthorized {
		t.Fatalf("forged local grant opened local box: %d", w.Code)
	}
	if w := get("web.app.edge.test", peerBTok); w.Code != http.StatusUnauthorized {
		t.Fatalf("peer B grant opened home box: %d", w.Code)
	}

	// 5. Two named connectors sharing one peer stay isolated; shared multi-edge token authorizes both.
	if ownerKey("home", "west") == ownerKey("home/west", "") || ownerKey("home", "west") == ownerKey("home:west", "") {
		t.Fatalf("ownerKey collision: %q", ownerKey("home", "west"))
	}
	sharedTok := "shared-multi-edge-token"
	for _, tc := range []struct {
		edge, host, name string
		port             uint16
	}{
		{"west", "west.app.edge.test", "west", 8001},
		{"perimeter", "perim.app.edge.test", "perim", 8002},
	} {
		tb.reconcilePeer(ownerKey("home", tc.edge), proxy.State{
			Edge:   tc.edge,
			Hosts:  map[string]proxy.HostRecord{tc.host: {Tenant: "default", Box: "app", Name: tc.name, Port: tc.port, Edge: tc.edge}},
			Grants: []proxy.Grant{{Hash: token.Hash(sharedTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{"west", "perimeter"}}}},
		})
	}
	if err := px.Refresh(); err != nil {
		t.Fatal(err)
	}
	st, _ := tb.State(context.Background())
	for _, host := range []string{"west.app.edge.test", "perim.app.edge.test"} {
		if _, ok := st.Hosts[host]; !ok {
			t.Fatalf("host %s lost: %+v", host, st.Hosts)
		}
		if w := get(host, sharedTok); w.Code == http.StatusUnauthorized {
			t.Fatalf("shared multi-edge token rejected for %s: %d", host, w.Code)
		}
	}
}

func TestReadLineDoesNotOverread(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		pw.Write([]byte("OK\nHTTP/1.1 200 OK\r\n"))
		pw.Close()
	}()
	line, err := readLine(pr, 512)
	if err != nil || line != "OK\n" {
		t.Fatalf("readLine = %q %v", line, err)
	}
	if rest, err := io.ReadAll(pr); err != nil || string(rest) != "HTTP/1.1 200 OK\r\n" {
		t.Fatalf("remaining = %q %v", rest, err)
	}
}

// TestDemuxHTTPAndTunnelOnSamePort verifies that HTTP/2, HTTP/1.1, and an
// ALPN cyac-edge/1 PQC mTLS tunnel all share one http.Server via DemuxTLSConfig.
func TestDemuxHTTPAndTunnelOnSamePort(t *testing.T) {
	dir := t.TempDir()
	srvID, err := GenerateKeyFile(filepath.Join(dir, "srv.key"), false)
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := GenerateKeyFile(filepath.Join(dir, "cli.key"), false)
	if err != nil {
		t.Fatal(err)
	}
	peers := map[string][32]byte{"home": cliID.Hash}
	edgeTLS := ServerTLSConfig(srvID, peers)

	// Self-signed TLS cert for HTTP/1.1 + HTTP/2 traffic on the same listener.
	httpID, err := GenerateKeyFile(filepath.Join(dir, "http.key"), false)
	if err != nil {
		t.Fatal(err)
	}
	httpsTLS := &tls.Config{Certificates: []tls.Certificate{httpID.Cert}}

	tunnelPeer := make(chan string, 1)
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetHTTP2(true)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, r.Proto)
		}),
		TLSConfig: DemuxTLSConfig("tunnel.edge.test", edgeTLS, httpsTLS),
		Protocols: &protos,
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){
			ALPN: func(_ *http.Server, tc *tls.Conn, _ http.Handler) {
				if peer, ok := PeerName(tc, peers); ok {
					tunnelPeer <- peer
				}
				tc.Close()
			},
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.ServeTLS(ln, "", "")

	// 1. HTTP/2 and HTTP/1.1 requests work over the shared listener.
	for _, tc := range []struct {
		nextProtos []string
		wantProto  string
	}{
		{[]string{"h2"}, "HTTP/2.0"},
		{[]string{"http/1.1"}, "HTTP/1.1"},
	} {
		var cp http.Protocols
		if tc.wantProto == "HTTP/2.0" {
			cp.SetHTTP2(true)
		} else {
			cp.SetHTTP1(true)
		}
		cli := &http.Client{Transport: &http.Transport{
			Protocols: &cp,
			TLSClientConfig: &tls.Config{
				ServerName:         "app.edge.test",
				InsecureSkipVerify: true,
				NextProtos:         tc.nextProtos,
			},
		}}
		resp, err := cli.Get("https://" + ln.Addr().String() + "/")
		if err != nil {
			t.Fatalf("%s request: %v", tc.wantProto, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != tc.wantProto {
			t.Fatalf("got proto %q, want %q", body, tc.wantProto)
		}
	}

	// 2. PQC mTLS tunnel with SNI=tunnel.edge.test and ALPN=cyac-edge/1 routes to TLSNextProto.
	tc, err := tls.Dial("tcp", ln.Addr().String(), ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash))
	if err != nil {
		t.Fatalf("tunnel dial: %v", err)
	}
	tc.Close()
	select {
	case peer := <-tunnelPeer:
		if peer != "home" {
			t.Fatalf("tunnel peer = %q, want home", peer)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for demuxed tunnel")
	}
}

// The daemon forgets its endpoints when it restarts, so the connector
// attaches again on every tick, with no session change to prompt it.
func TestReconcilerReattaches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attaches := 0
		c := &Connector{
			live:     map[*yamux.Session]struct{}{nil: {}},
			ack:      StateAck{Domain: "edge.test"},
			OnAttach: func(StateAck, int, time.Duration) error { attaches++; return nil },
		}
		stop := make(chan struct{})
		go c.runReconciler(stop)
		time.Sleep(11 * time.Second)
		close(stop)
		synctest.Wait()
		if attaches != 2 {
			t.Errorf("attached %d times in two ticks", attaches)
		}
	})
}

func TestUnexposeLastPortClearsTunnelState(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tb := NewTunnelBackend("edge.test")
	stateChanged := make(chan struct{}, 8)
	tb.OnChange = func() {
		select {
		case stateChanged <- struct{}{}:
		default:
		}
	}

	broker := &fakeBroker{
		state: proxy.State{
			Hosts: map[string]proxy.HostRecord{
				"web.app.edge.test": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: proxy.RemoteEdge},
			},
		},
	}

	attached := make(chan StateAck, 4)
	conn := &Connector{
		Broker:       broker,
		Sessions:     1,
		PollInterval: 20 * time.Millisecond,
		Dial: func(ctx context.Context) (net.Conn, error) {
			c, s := net.Pipe()
			go func() { _ = tb.Accept(ctx, s, "home") }()
			return c, nil
		},
		OnAttach: func(ack StateAck, _ int, _ time.Duration) error {
			select {
			case attached <- ack:
			default:
			}
			return nil
		},
	}
	go conn.Run(ctx)

	deadline := time.After(5 * time.Second)
	select {
	case ack := <-attached:
		if ack.Domain != "edge.test" {
			t.Fatalf("ack domain = %q", ack.Domain)
		}
	case <-deadline:
		t.Fatal("timed out waiting for attach")
	}

	for {
		st, err := tb.State(ctx)
		if err != nil {
			t.Fatalf("TunnelBackend.State: %v", err)
		}
		if _, ok := st.Hosts["web.app.edge.test"]; ok {
			break
		}
		select {
		case <-stateChanged:
		case <-deadline:
			t.Fatal("timed out waiting for exposed host")
		}
	}

	broker.setState(proxy.State{})
	for {
		st, err := tb.State(ctx)
		if err != nil {
			t.Fatalf("TunnelBackend.State: %v", err)
		}
		if len(st.Hosts) == 0 {
			return
		}
		select {
		case <-stateChanged:
		case <-deadline:
			t.Fatalf("TunnelBackend still holds unexposed hosts: %+v", st.Hosts)
		}
	}
}
