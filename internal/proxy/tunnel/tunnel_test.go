package tunnel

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
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestIdentity(t *testing.T) *Identity {
	t.Helper()
	id, err := generateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func tlsHandshake(t *testing.T, srvCfg, cliCfg *tls.Config) (srv *tls.Conn, cliErr, srvErr error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		raw, err := ln.Accept()
		if err != nil {
			srvErr = err
			return
		}
		t.Cleanup(func() { raw.Close() })
		srv = tls.Server(raw, srvCfg)
		srvErr = srv.Handshake()
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	cliErr = tls.Client(raw, cliCfg).Handshake()
	<-done
	return srv, cliErr, srvErr
}

func TestKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.key")
	if _, err := GenerateKeyFile(path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKeyFile(path, false); err == nil {
		t.Fatal("overwrote existing key without force")
	}
	// With force, an overly permissive file (0644) must be tightened to 0600.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := GenerateKeyFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("forced key mode = %v, err = %v, want 0600", fi.Mode().Perm(), err)
	}
	loaded, err := LoadIdentity(path)
	if err != nil || loaded.Pin != id.Pin {
		t.Fatalf("LoadIdentity = %v, %v; want %s", loaded, err, id.Pin)
	}
	if parsed, err := ParsePin(loaded.Pin); err != nil || parsed != id.Hash {
		t.Fatalf("ParsePin: %v %x", err, parsed)
	}
}

func TestHandshake(t *testing.T) {
	srvID, cliID, otherID := newTestIdentity(t), newTestIdentity(t), newTestIdentity(t)
	peers := map[string][32]byte{"home": cliID.Hash}

	srvTLS, cliErr, srvErr := tlsHandshake(t, serverTLS(srvID, peers), clientTLS(cliID, srvID.Hash))
	if cliErr != nil || srvErr != nil {
		t.Fatalf("PQC handshake: cli=%v srv=%v", cliErr, srvErr)
	}
	if peer, ok := peerName(srvTLS, peers); !ok || peer != "home" {
		t.Errorf("peerName = %q %v", peer, ok)
	}
	if st := srvTLS.ConnectionState(); st.Version != tls.VersionTLS13 || st.NegotiatedProtocol != ALPN {
		t.Errorf("unexpected TLS state: version=%x alpn=%q", st.Version, st.NegotiatedProtocol)
	}

	// Classical-only clients (no ML-KEM) must be refused.
	for _, curves := range [][]tls.CurveID{
		{tls.X25519, tls.CurveP256},
		{tls.CurveP384, tls.CurveP521},
	} {
		weak := clientTLS(cliID, srvID.Hash)
		weak.CurvePreferences = curves
		if _, ce, se := tlsHandshake(t, serverTLS(srvID, peers), weak); ce == nil || se == nil {
			t.Fatalf("classical-only client %v was not refused: cli=%v srv=%v", curves, ce, se)
		}
	}
	if _, _, se := tlsHandshake(t, serverTLS(srvID, peers), clientTLS(otherID, srvID.Hash)); se == nil {
		t.Error("a client with an unknown pin was not refused")
	}
	if _, ce, _ := tlsHandshake(t, serverTLS(otherID, peers), clientTLS(cliID, srvID.Hash)); ce == nil {
		t.Error("a server with another pin was not refused")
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

// Each peer gets the streams that are for it, and one that disconnects is
// connected again. A stream that breaks with its session doesn't look like one
// that has ended.
func TestSessions(t *testing.T) {
	srvID, one, two := newTestIdentity(t), newTestIdentity(t), newTestIdentity(t)
	srv := NewServer(srvID, map[string][32]byte{"one": one.Hash, "two": two.Hash})
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(t.Context(), tcp)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := srv.Dial(ctx, "one"); err == nil {
		t.Error("dialed a peer that isn't connected")
	}
	dial := func(peer string) net.Conn {
		t.Helper()
		for {
			c, err := srv.Dial(ctx, peer)
			if err == nil {
				return c
			}
			if ctx.Err() != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
	}
	greeting := func(c net.Conn) (string, error) {
		b := make([]byte, 3)
		_, err := io.ReadFull(c, b)
		return string(b), err
	}
	for name, id := range map[string]*Identity{"one": one, "two": two} {
		ln := Connect(id, tcp.Addr().String(), srvID.Hash, 1)
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				io.WriteString(c, name)
			}
		}()
	}
	for _, peer := range []string{"one", "two", "one"} {
		if got, err := greeting(dial(peer)); err != nil || got != peer {
			t.Errorf("%s answered %q, %v", peer, got, err)
		}
	}

	c := dial("one")
	greeting(c)
	srv.mu.Lock()
	srv.sessions["one"][0].Close()
	srv.mu.Unlock()
	if _, err := c.Read(make([]byte, 1)); err == nil || err == io.EOF {
		t.Errorf("read %v after the session broke", err)
	}
	if got, err := greeting(dial("one")); err != nil || got != "one" {
		t.Errorf("after connecting again: %q, %v", got, err)
	}
}
