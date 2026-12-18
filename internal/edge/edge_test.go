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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/token"
)

func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cCh := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		cCh <- c
	}()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c2 := <-cCh
	t.Cleanup(func() {
		c1.Close()
		c2.Close()
	})
	return c1, c2
}

func TestKeygenPinAndPQCHandshake(t *testing.T) {
	dir := t.TempDir()
	srvPath := filepath.Join(dir, "server.key")
	if _, err := GenerateKeyFile(srvPath, false); err != nil {
		t.Fatal(err)
	}
	// Refuses to overwrite without force.
	if _, err := GenerateKeyFile(srvPath, false); err == nil {
		t.Fatal("overwrote existing key without force")
	}
	// With force, an existing overly permissive file (0644) must be tightened to 0600.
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
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Pin != srvID.Pin {
		t.Fatalf("loaded pin = %s, want %s", loaded.Pin, srvID.Pin)
	}
	parsed, err := ParsePin(loaded.Pin)
	if err != nil || parsed != srvID.Hash {
		t.Fatalf("ParsePin: %v %x", err, parsed)
	}

	cliID, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peers := map[string][32]byte{"home": cliID.Hash}

	// 1. Valid PQC mTLS 1.3 handshake succeeds and identifies peer.
	c1, c2 := tcpPair(t)

	srvTLS := tls.Server(c1, ServerTLSConfig(srvID, peers))
	cliTLS := tls.Client(c2, ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash))

	errCh := make(chan error, 1)
	go func() { errCh <- srvTLS.Handshake() }()
	if err := cliTLS.Handshake(); err != nil {
		t.Fatalf("client PQC handshake: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server PQC handshake: %v", err)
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
		c3, c4 := tcpPair(t)
		srvWeak := tls.Server(c3, ServerTLSConfig(srvID, peers))
		weakCfg := ClientTLSConfig(cliID, "tunnel.edge.test", srvID.Hash)
		weakCfg.CurvePreferences = curves
		cliWeak := tls.Client(c4, weakCfg)

		go func() { errCh <- srvWeak.Handshake() }()
		cliErr := cliWeak.Handshake()
		srvErr := <-errCh
		if cliErr == nil || srvErr == nil {
			t.Fatalf("classical-only client with curves %v was not refused: cliErr=%v srvErr=%v", curves, cliErr, srvErr)
		}
	}

	// 3. Unknown client pin must be refused.
	otherID, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	c5, c6 := tcpPair(t)
	srvUnknown := tls.Server(c5, ServerTLSConfig(srvID, peers))
	cliUnknown := tls.Client(c6, ClientTLSConfig(otherID, "tunnel.edge.test", srvID.Hash))
	go func() { errCh <- srvUnknown.Handshake() }()
	_ = cliUnknown.Handshake()
	srvErr := <-errCh
	if srvErr == nil {
		t.Fatalf("unknown client pin was not refused: srvErr=%v", srvErr)
	}
}

func TestKeyPolicy(t *testing.T) {
	// Allowed: ML-DSA-87, ML-DSA-65, ECDSA P-384, and unknown future types.
	m87, _ := mldsa.GenerateKey(mldsa.MLDSA87())
	m65, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	for _, pub := range []any{m87.Public(), m65.Public(), p384.Public(), struct{}{}} {
		if err := CheckPublicKey(pub); err != nil {
			t.Errorf("allowed key %T rejected: %v", pub, err)
		}
	}
	if _, err := NewIdentity(p384); err != nil {
		t.Errorf("ECDSA P-384 NewIdentity failed: %v", err)
	}

	// Disallowed: ML-DSA-44, ECDSA P-256, Ed25519, RSA.
	m44, _ := mldsa.GenerateKey(mldsa.MLDSA44())
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	for _, pub := range []any{m44.Public(), p256.Public(), edPub, rsaKey.Public()} {
		if err := CheckPublicKey(pub); err == nil {
			t.Errorf("disallowed key %T was accepted", pub)
		}
	}
}

func TestAllocatorFCFSAndGrace(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	alloc := NewAllocator("edge.test")
	alloc.Now = func() time.Time { return now }
	alloc.Grace = 60 * time.Second

	// Local host on combined node reserves web.localbox.edge.test.
	alloc.ReserveLocal(map[string]proxy.HostRecord{
		"web.localbox.edge.test": {Tenant: "default", Box: "localbox", Name: "web", Port: 80},
	})

	// Peer 1 claims web.app (preferred) and web.localbox (collides with local -> fallback).
	a1, h1 := alloc.Sync("home1", map[string]proxy.HostRecord{
		"web.app":      {Tenant: "default", Box: "app", Name: "web", Port: 8000},
		"web.localbox": {Tenant: "default", Box: "localbox", Name: "web", Port: 8001},
	})
	if a1["app/web"] != "web.app.edge.test" {
		t.Fatalf("peer1 app/web = %q", a1["app/web"])
	}
	if a1["localbox/web"] == "web.localbox.edge.test" || !strings.HasPrefix(a1["localbox/web"], "web.localbox-") {
		t.Fatalf("peer1 localbox/web should get fallback, got %q", a1["localbox/web"])
	}
	if h1[a1["app/web"]].Edge != proxy.RemoteEdge {
		t.Errorf("host record edge = %q", h1[a1["app/web"]].Edge)
	}

	// Peer 2 tries to claim web.app -> gets fallback.
	a2, _ := alloc.Sync("home2", map[string]proxy.HostRecord{
		"web.app": {Tenant: "default", Box: "app", Name: "web", Port: 8000},
	})
	if a2["app/web"] == "web.app.edge.test" || !strings.HasPrefix(a2["app/web"], "web.app-") {
		t.Fatalf("peer2 app/web should get fallback, got %q", a2["app/web"])
	}

	// Peer 1 disconnects -> claim held during grace window.
	alloc.PeerDisconnected("home1")
	now = now.Add(30 * time.Second)
	a3, _ := alloc.Sync("home3", map[string]proxy.HostRecord{
		"web.app": {Tenant: "default", Box: "app", Name: "web", Port: 8000},
	})
	if a3["app/web"] == "web.app.edge.test" {
		t.Fatalf("peer3 stole claim during grace window")
	}

	// After grace expires, peer 4 can claim web.app.
	now = now.Add(31 * time.Second)
	a4, _ := alloc.Sync("home4", map[string]proxy.HostRecord{
		"web.app": {Tenant: "default", Box: "app", Name: "web", Port: 8000},
	})
	if a4["app/web"] != "web.app.edge.test" {
		t.Fatalf("peer4 after grace = %q, want web.app.edge.test", a4["app/web"])
	}
}

type fakeBroker struct {
	mu    sync.RWMutex
	state proxy.State
	dial  func(ctx context.Context, host string, port uint16) (net.Conn, error)
}

func (f *fakeBroker) State(_ context.Context) (proxy.State, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.state, nil
}

func (f *fakeBroker) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return f.dial(ctx, host, port)
}

func TestEndToEndTunnelAndMultiBackend(t *testing.T) {
	// Target HTTP apps: one tunneled from "home", one local on "perimeter".
	homeApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from-home:" + r.Host))
	}))
	defer homeApp.Close()
	localApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from-local:" + r.Host))
	}))
	defer localApp.Close()

	srvID, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peers := map[string][32]byte{"home": cliID.Hash}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start TLS listener on localhost.
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rawLn.Close()
	tlsLn := tls.NewListener(rawLn, ServerTLSConfig(srvID, peers))

	tb := NewTunnelBackend("edge.test")
	stateReady := make(chan struct{}, 4)
	tb.OnChange = func() {
		select {
		case stateReady <- struct{}{}:
		default:
		}
	}

	go func() {
		for {
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			tc := conn.(*tls.Conn)
			go func() {
				if err := tc.HandshakeContext(ctx); err != nil {
					tc.Close()
					return
				}
				peer, ok := PeerName(tc, peers)
				if !ok {
					tc.Close()
					return
				}
				_ = tb.Accept(ctx, tc, peer)
			}()
		}
	}()

	homeTok := "home-secret-token"
	localTok := "local-secret-token"
	homeBroker := &fakeBroker{
		state: proxy.State{
			Hosts: map[string]proxy.HostRecord{
				"web.app.edge.test": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: proxy.RemoteEdge},
			},
			Grants: []proxy.Grant{{
				Hash:  token.Hash(homeTok),
				Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{proxy.RemoteEdge}},
			}},
		},
		dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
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
		OnAttach: func(ack StateAck, sessions int, rtt time.Duration) error {
			select {
			case attached <- ack:
			default:
			}
			return nil
		},
	}
	go conn.Run(ctx)

	// Wait for connector attach and VPS state sync.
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

	// Combine with a local broker (simulating perimeter running both local runc + edge).
	localBroker := &fakeBroker{
		state: proxy.State{
			Hosts: map[string]proxy.HostRecord{
				"web.localbox.edge.test": {Tenant: "default", Box: "localbox", Name: "web", Port: 9000},
			},
			Grants: []proxy.Grant{{
				Hash:  token.Hash(localTok),
				Scope: token.Scope{Tenant: "default", Box: "localbox"},
			}},
		},
		dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", localApp.Listener.Addr().String())
		},
	}
	multi := &MultiBackend{Local: localBroker, Tunnel: tb}
	px := &proxy.Server{Domain: "edge.test", Backend: multi}
	if err := px.Refresh(); err != nil {
		t.Fatalf("proxy refresh: %v", err)
	}

	// 1. Request to tunneled home box with home edge token succeeds.
	r := httptest.NewRequest("GET", "https://web.app.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+homeTok)
	w := httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "from-home:web.app.edge.test" {
		t.Fatalf("home request: %d %q", w.Code, w.Body.String())
	}

	// 2. Request to local box with local token succeeds.
	r = httptest.NewRequest("GET", "https://web.localbox.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+localTok)
	w = httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "from-local:web.localbox.edge.test" {
		t.Fatalf("local request: %d %q", w.Code, w.Body.String())
	}

	// 3. Cross-edge token isolation: home edge token must NOT open local box,
	//    even if tenant-scoped; local token must NOT open tunneled box.
	r = httptest.NewRequest("GET", "https://web.localbox.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+homeTok)
	w = httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("home token opened local box: %d", w.Code)
	}
	r = httptest.NewRequest("GET", "https://web.app.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+localTok)
	w = httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("local token opened home box: %d", w.Code)
	}

	// 4. Forged local-scope grant from a remote peer must be rejected, and
	//    peer A's grant must not authorize peer B's identically named box.
	forgedLocalTok := "forged-local-token"
	peerBTok := "peer-b-token"
	tb.reconcilePeer("home", proxy.State{
		Hosts: map[string]proxy.HostRecord{
			"web.app.edge.test": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: "perimeter"},
		},
		Grants: []proxy.Grant{
			{Hash: token.Hash(homeTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{"perimeter"}}},
			{Hash: token.Hash(forgedLocalTok), Scope: token.Scope{Tenant: "default", Edges: []string{proxy.LocalEdge, "perimeter"}}},
		},
	})
	tb.reconcilePeer("peerB", proxy.State{
		Hosts: map[string]proxy.HostRecord{
			"web.app": {Tenant: "default", Box: "app", Name: "web", Port: 8000, Edge: proxy.RemoteEdge},
		},
		Grants: []proxy.Grant{
			{Hash: token.Hash(peerBTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{proxy.RemoteEdge}}},
		},
	})
	if err := px.Refresh(); err != nil {
		t.Fatal(err)
	}
	// Forged local grant must NOT open localbox.
	r = httptest.NewRequest("GET", "https://web.localbox.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+forgedLocalTok)
	w = httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("forged local grant from tunnel opened local box: %d", w.Code)
	}
	// Peer B's grant must NOT open home's web.app.edge.test.
	r = httptest.NewRequest("GET", "https://web.app.edge.test/", nil)
	r.Header.Set("Authorization", "Bearer "+peerBTok)
	w = httptest.NewRecorder()
	px.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("peer B grant opened home box: %d", w.Code)
	}

	// 5. Two named connectors sharing one client peer stay isolated and never
	//    collide with another peer containing "/" or ":"; a shared multi-edge
	//    token hash authorizes both peers on the same proxy.
	if ownerKey("home", "west") == ownerKey("home/west", "") || ownerKey("home", "west") == ownerKey("home:west", "") {
		t.Fatalf("ownerKey collision: %q", ownerKey("home", "west"))
	}
	sharedTok := "shared-multi-edge-token"
	tb.reconcilePeer(ownerKey("home", "west"), proxy.State{
		Edge: "west",
		Hosts: map[string]proxy.HostRecord{
			"west.app.edge.test": {Tenant: "default", Box: "app", Name: "west", Port: 8001, Edge: "west"},
		},
		Grants: []proxy.Grant{
			{Hash: token.Hash(sharedTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{"west", "perimeter"}}},
		},
	})
	tb.reconcilePeer(ownerKey("home", "perimeter"), proxy.State{
		Edge: "perimeter",
		Hosts: map[string]proxy.HostRecord{
			"perim.app.edge.test": {Tenant: "default", Box: "app", Name: "perim", Port: 8002, Edge: "perimeter"},
		},
		Grants: []proxy.Grant{
			{Hash: token.Hash(sharedTok), Scope: token.Scope{Tenant: "default", Box: "app", Edges: []string{"west", "perimeter"}}},
		},
	})
	if err := px.Refresh(); err != nil {
		t.Fatal(err)
	}
	st, err := tb.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Hosts["west.app.edge.test"]; !ok {
		t.Fatalf("home/west host lost: %+v", st.Hosts)
	}
	if _, ok := st.Hosts["perim.app.edge.test"]; !ok {
		t.Fatalf("home/perimeter host lost: %+v", st.Hosts)
	}
	for _, host := range []string{"west.app.edge.test", "perim.app.edge.test"} {
		r = httptest.NewRequest("GET", "https://"+host+"/", nil)
		r.Header.Set("Authorization", "Bearer "+sharedTok)
		w = httptest.NewRecorder()
		px.ServeHTTP(w, r)
		// Auth must pass (dial fails with 502 because no live yamux session).
		if w.Code == http.StatusUnauthorized {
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
	rest, err := io.ReadAll(pr)
	if err != nil || string(rest) != "HTTP/1.1 200 OK\r\n" {
		t.Fatalf("remaining = %q %v", rest, err)
	}
}
