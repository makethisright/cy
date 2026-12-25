package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/makethisright/cradle/internal/agent"
)

// startTestAgent runs the guest agent HTTP server behind a unix socket
// speaking Cloud Hypervisor's CONNECT 52 handshake.
func startTestAgent(t *testing.T, proc, cfgPath string, powerOff func() error) string {
	t.Helper()
	uds := filepath.Join(t.TempDir(), "vsock")
	ln, err := net.Listen("unix", uds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	srv := &http.Server{Handler: newAgentHandler(proc, cfgPath, powerOff)}
	go srv.Serve(&connectListener{ln: ln})
	t.Cleanup(func() { srv.Close() })
	return uds
}

type connectListener struct{ ln net.Listener }

func (l *connectListener) Accept() (net.Conn, error) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return nil, err
		}
		var line []byte
		var b [1]byte
		for len(line) < 64 {
			if _, err := c.Read(b[:]); err != nil || b[0] == '\n' {
				break
			}
			line = append(line, b[0])
		}
		if string(line) != "CONNECT 52" {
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
func (l *connectListener) Close() error   { return l.ln.Close() }
func (l *connectListener) Addr() net.Addr { return l.ln.Addr() }

func runExec(t *testing.T, uds string, args []string, resize *agent.ExecMessage, stdin string) (string, int) {
	t.Helper()
	ws, err := agent.DialExec(uds)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteControl(agent.ExecMessage{Type: "start", Args: args, Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	if resize != nil {
		if err := ws.WriteControl(*resize); err != nil {
			t.Fatal(err)
		}
	}
	if stdin != "" {
		if err := ws.WriteBinary([]byte(stdin)); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	for {
		data, msg, err := ws.ReadFrame()
		if err != nil {
			t.Fatalf("%v: %v (output %q)", args, err, out.String())
		}
		if msg == nil {
			out.Write(data)
			continue
		}
		if msg.Type != "exit" || msg.Code == nil {
			t.Fatalf("%v: unexpected ctrl %+v", args, msg)
		}
		return out.String(), *msg.Code
	}
}

func TestExecWebSocket(t *testing.T) {
	uds := startTestAgent(t, "/proc", configPath, func() error { return nil })

	for _, tc := range []struct {
		script, stdin, want string
		status              int
	}{
		{"read l; echo got $l; exit 3", "hello\n", "got hello", 3},
		{"true", "", "", 0},
		{"kill -9 $$", "", "", 137},
	} {
		out, code := runExec(t, uds, []string{"sh", "-c", tc.script}, nil, tc.stdin)
		if code != tc.status {
			t.Errorf("%q: status %d, want %d", tc.script, code, tc.status)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%q: output %q, want %q", tc.script, out, tc.want)
		}
	}

	if sttyPath, err := exec.LookPath("stty"); err == nil {
		out, _ := runExec(t, uds, []string{"sh", "-c", `read _; "$1" size`, "sh", sttyPath},
			&agent.ExecMessage{Type: "resize", Rows: 42, Cols: 132}, "\n")
		if !strings.Contains(out, "42 132") {
			t.Errorf("stty size output %q, want %q", out, "42 132")
		}
	}
}

// POST /dial upgrades to a raw TCP stream, passes bytes both ways with
// half-closes, and rejects invalid addresses with a non-101 error.
func TestDialUpgrade(t *testing.T) {
	app, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	go func() {
		c, err := app.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b, _ := io.ReadAll(c) // until the host's half-close
		c.Write([]byte("echo " + string(b)))
	}()

	uds := startTestAgent(t, "/proc", configPath, func() error { return nil })
	conn, err := agent.DialTCP(uds, netip.MustParseAddrPort(app.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err != nil || string(got) != "echo ping" {
		t.Fatalf("got %q, %v; want %q", got, err, "echo ping")
	}

	if _, err := agent.DialTCP(uds, netip.MustParseAddrPort("127.0.0.1:1")); err == nil {
		t.Fatal("expected error for closed port")
	}
}

func TestFilesAndPowerOff(t *testing.T) {
	var poweredOff atomic.Bool
	uds := startTestAgent(t, "/proc", configPath, func() error {
		poweredOff.Store(true)
		return nil
	})

	dir := t.TempDir()
	target := filepath.Join(dir, "credentials", "key")
	// Control bytes and large payload to verify binary cleanliness.
	data := append([]byte("tskey-\x00\x03\x04\x15\r\nsecond\n"), bytes.Repeat([]byte("x"), 5000)...)
	if err := agent.WriteFile(uds, target, 0o600, 0o700, data); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back: len=%d err=%v", len(got), err)
	}
	for p, want := range map[string]os.FileMode{
		target:                            0o600,
		filepath.Join(dir, "credentials"): 0o700 | os.ModeDir,
	} {
		st, err := os.Stat(p)
		if err != nil || st.Mode() != want {
			t.Errorf("%s: mode %v, want %v (%v)", p, st.Mode(), want, err)
		}
	}

	// Oversized file is refused.
	if err := agent.WriteFile(uds, target, 0o600, 0o700, make([]byte, agent.MaxFileSize+1)); err == nil {
		t.Error("expected error for oversized file")
	}
	// Non-clean or root paths are refused.
	for _, bad := range []string{"relative", "/", "/tmp/../etc/passwd"} {
		if err := agent.WriteFile(uds, bad, 0o600, 0o700, []byte("x")); err == nil {
			t.Errorf("WriteFile(%q) succeeded, want error", bad)
		}
	}

	// RemoveFile deletes the file and is idempotent.
	if err := agent.RemoveFile(uds, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}
	if err := agent.RemoveFile(uds, target); err != nil {
		t.Fatalf("second RemoveFile: %v", err)
	}

	// PowerOff triggers the poweroff callback.
	if err := agent.PowerOff(uds); err != nil {
		t.Fatal(err)
	}
	if !poweredOff.Load() {
		t.Error("poweroff callback was not invoked")
	}
}
