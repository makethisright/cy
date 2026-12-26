package agent

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteNetConfig(t *testing.T) {
	dir := t.TempDir()
	// An image's resolv.conf is often a symlink out of the root; it must be
	// replaced, not followed.
	outside := filepath.Join(t.TempDir(), "stub")
	os.WriteFile(outside, []byte("stub"), 0o644)
	os.MkdirAll(filepath.Join(dir, "etc/systemd/network"), 0o755)
	os.Symlink(outside, filepath.Join(dir, "etc/resolv.conf"))
	os.WriteFile(filepath.Join(dir, "etc/systemd/network/10-cyac.network"), []byte("Address=10.88.0.2/16"), 0o644)
	os.WriteFile(filepath.Join(dir, "etc/machine-id"), []byte("picked-by-the-box\n"), 0o444)

	if err := WriteNetConfig(dir, Config{DNS: "1.1.1.1", Network: "Address=10.44.0.2/16\n", MachineID: "0123456789abcdef0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"etc/resolv.conf":                     "# written by cradle on every start\nnameserver 1.1.1.1\n",
		"etc/systemd/network/10-cyac.network": "Address=10.44.0.2/16\n",
		"etc/machine-id":                      "0123456789abcdef0123456789abcdef\n",
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if got, _ := os.ReadFile(outside); string(got) != "stub" {
		t.Errorf("followed the symlink: %q", got)
	}
}

func TestWriteNetConfigHostname(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	// A box that set its own hosts keeps them; a missing hostname is written.
	os.WriteFile(filepath.Join(dir, "etc/hosts"), []byte("mine\n"), 0o644)
	if err := WriteNetConfig(dir, Config{Hostname: "a"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"etc/hostname": "a\n", "etc/hosts": "mine\n"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestVolumeDir(t *testing.T) {
	for in, want := range map[string]string{
		"/home":               "home",
		"/var/lib/docker":     "var-lib-docker",
		"/var/lib/my-app":     `var-lib-my\x2dapp`,
		"/srv/.hidden":        "srv-.hidden",
		"/.dot":               `\x2edot`,
		"/var/lib/tailscale/": "var-lib-tailscale",
	} {
		if got := VolumeDir(in); got != want {
			t.Errorf("VolumeDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVolumeOK(t *testing.T) {
	for p, want := range map[string]bool{
		"/home": true, "/var/lib/docker": true, "/etc/nginx": true, "/etc/ssh": true,
		"/": false, "home": false, "/home/": false, "/a/../b": false, "../etc": false,
		"/run": true, "/etc": true,
	} {
		if got := VolumeOK(p); got != want {
			t.Errorf("VolumeOK(%q) = %v, want %v", p, got, want)
		}
	}
}

// startFakeVMM runs h behind a unix socket speaking Cloud Hypervisor's
// "CONNECT 52\n" -> "OK 52\n" handshake.
func startFakeVMM(t *testing.T, h http.Handler) string {
	t.Helper()
	uds := filepath.Join(t.TempDir(), "vsock")
	ln, err := net.Listen("unix", uds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srv := &http.Server{Handler: h}
	bridge := &vmmListener{ln: ln}
	go srv.Serve(bridge)
	t.Cleanup(func() { srv.Close() })
	return uds
}

type vmmListener struct {
	ln net.Listener
}

func (l *vmmListener) Accept() (net.Conn, error) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return nil, err
		}
		if line, err := readLine(c); err != nil || line != "CONNECT 52" {
			c.Close()
			continue
		}
		if _, err := io.WriteString(c, "OK 52\n"); err != nil {
			c.Close()
			continue
		}
		return c, nil
	}
}
func (l *vmmListener) Close() error   { return l.ln.Close() }
func (l *vmmListener) Addr() net.Addr { return l.ln.Addr() }

// ReadMetrics speaks the VMM's CONNECT 52 protocol + GET /metrics, and
// turns down what doesn't add up or exceeds 64 KiB.
func TestReadMetrics(t *testing.T) {
	good := `{"load":[0.5,0.25,0],"mem_total":4096,"mem_available":1024,"disks":{"root":{"size":100,"free":40}}}`
	exact64K := good + strings.Repeat(" ", (64<<10)-len(good))
	over64K := good + strings.Repeat(" ", (64<<10)-len(good)+1)
	for _, tc := range []struct {
		code    int
		body    string
		wantErr string
	}{
		{http.StatusOK, good, ""},
		{http.StatusOK, exact64K, ""},
		{http.StatusOK, over64K, "metrics: response exceeds 65536 bytes"},
		{http.StatusInternalServerError, "loadavg: gone\n", "metrics: loadavg: gone"},
		{http.StatusOK, `{"load":[-1,0,0]}`, "metrics: load -1"},
		{http.StatusOK, `{"mem_total":1,"mem_available":2,"disks":{"root":{}}}`, "metrics: 2 bytes available of 1"},
		{http.StatusOK, `{"disks":{"root":{"size":1,"free":2}}}`, "metrics: root disk has 2 bytes free of 1"},
		{http.StatusOK, `{"disks":{"root":{},"swap":{}}}`, `metrics: unknown disk "swap"`},
		{http.StatusOK, `{"load":[0,0,0]}`, "metrics: no root disk"},
	} {
		uds := startFakeVMM(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/metrics" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(tc.code)
			io.WriteString(w, tc.body)
		}))
		m, err := ReadMetrics(uds)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("len=%d: %v", len(tc.body), err)
		case tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr):
			t.Errorf("len=%d: error %v, want %q", len(tc.body), err, tc.wantErr)
		case tc.wantErr == "" && (m.MemAvailable != 1024 || m.Disks["root"].Free != 40 || m.Load[0] != 0.5):
			t.Errorf("len=%d: got %+v", len(tc.body), m)
		}
	}
}

// DialTCP returns the bare *net.UnixConn (so the daemon can pass its fd via
// SCM_RIGHTS) with zero bytes lost even when the server speaks immediately,
// and rejects incomplete or mismatched upgrades.
func TestDialTCPServerSpeaksFirst(t *testing.T) {
	uds := startFakeVMM(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/dial" || r.Header.Get("Upgrade") != TCPUpgrade {
			http.Error(w, "bad dial", http.StatusBadRequest)
			return
		}
		switch r.URL.Query().Get("addr") {
		case "127.0.0.1:1":
			http.Error(w, "connection refused", http.StatusBadGateway)
			return
		case "127.0.0.1:2":
			// Incomplete headers (EOF before blank line).
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err == nil {
				io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "+TCPUpgrade+"\r\n")
				rw.Flush()
				conn.Close()
			}
			return
		case "127.0.0.1:3":
			// Wrong Upgrade token.
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err == nil {
				io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: wrong\r\n\r\n")
				rw.Flush()
				conn.Close()
			}
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+TCPUpgrade+"\r\n\r\nBANNER!")
		rw.Flush()
	}))

	conn, err := DialTCP(uds, netip.MustParseAddrPort("127.0.0.1:8080"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := conn.(interface{ File() (*os.File, error) }); !ok {
		t.Fatalf("DialTCP returned %T, want File() for SCM_RIGHTS", conn)
	}
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "BANNER!" {
		t.Fatalf("got %q, %v; want %q", got, err, "BANNER!")
	}

	if _, err := DialTCP(uds, netip.MustParseAddrPort("127.0.0.1:1")); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("refused dial: got %v, want connection refused", err)
	}
	if _, err := DialTCP(uds, netip.MustParseAddrPort("127.0.0.1:2")); err == nil || !strings.Contains(err.Error(), "incomplete response headers") {
		t.Fatalf("truncated 101: got %v, want incomplete response headers", err)
	}
	if _, err := DialTCP(uds, netip.MustParseAddrPort("127.0.0.1:3")); err == nil || !strings.Contains(err.Error(), "unexpected upgrade") {
		t.Fatalf("wrong upgrade: got %v, want unexpected upgrade", err)
	}
}

func TestWebSocketRoundTrip(t *testing.T) {
	uds := startFakeVMM(t, ExecHandler(func(ws *WSConn) {
		defer ws.Close()
		for {
			data, ctrl, err := ws.ReadFrame()
			if err != nil {
				return
			}
			if ctrl != nil {
				if err := ws.WriteControl(*ctrl); err != nil {
					return
				}
			} else if err := ws.WriteBinary(data); err != nil {
				return
			}
		}
	}))

	ws, err := DialExec(uds)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	// Control frame and small/large binary frames round-trip intact.
	wantCtrl := ExecMessage{Type: "start", Args: []string{"sh"}, Rows: 24, Cols: 80}
	if err := ws.WriteControl(wantCtrl); err != nil {
		t.Fatal(err)
	}
	if _, got, err := ws.ReadFrame(); err != nil || got == nil || got.Type != "start" || got.Rows != 24 {
		t.Fatalf("ctrl echo: got %+v, err=%v", got, err)
	}
	for _, size := range []int{300, 70_000} {
		orig := bytes.Repeat([]byte("A"), size)
		if err := ws.WriteBinary(orig); err != nil {
			t.Fatal(err)
		}
		if got, ctrl, err := ws.ReadFrame(); err != nil || ctrl != nil || !bytes.Equal(got, orig) {
			t.Fatalf("binary echo len=%d: got len=%d ctrl=%v err=%v", size, len(got), ctrl, err)
		}
	}
	// Oversized frame is rejected by MaxPayloadBytes.
	if err := ws.WriteBinary(make([]byte, maxWSMessage+1)); err == nil {
		if _, _, err := ws.ReadFrame(); err == nil {
			t.Fatal("expected oversized frame to fail")
		}
	}
}
