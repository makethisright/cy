package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/makethisright/cy/internal/agent"
)

const (
	agentLockPath    = "/run/cyac/agent.lock"
	bootstrapPIDPath = "/run/cyac/bootstrap.pid"
	systemdOwnedPath = "/run/cyac/systemd-owned"
)

// serveAgent serves the guest HTTP/WebSocket API on vsock port 52.
// With takeover set (used by the systemd unit), it marks systemd as the
// owner, asks any pre-boot bootstrap supervisor to step aside, and takes
// ownership of the port.
func serveAgent(takeover bool) error {
	lock, err := acquireAgentLock(agentLockPath, bootstrapPIDPath, systemdOwnedPath, takeover)
	if err != nil {
		return err
	}
	defer lock.Close()

	ln, err := listenVsockRetry(agent.Port, 2*time.Second)
	if err != nil {
		return err
	}
	sdNotifyReady(os.Getenv("NOTIFY_SOCKET"))
	return serveHTTPWithSignals(ln, lock, newAgentHandler("/proc", configPath, defaultPowerOff))
}

func sdNotifyReady(sock string) {
	if sock == "" {
		return
	}
	// Abstract sockets are written with a leading '@' in NOTIFY_SOCKET.
	if strings.HasPrefix(sock, "@") {
		sock = "\x00" + sock[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	_, _ = c.Write([]byte("READY=1"))
}

func defaultPowerOff() error {
	return syscall.Kill(1, agent.PowerOffSignal)
}

func serveHTTPWithSignals(ln net.Listener, lock *os.File, handler http.Handler) error {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)

	var stopping atomic.Bool
	go func() {
		<-sigs
		stopping.Store(true)
		ln.Close()
		if lock != nil {
			lock.Close()
		}
	}()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	err := srv.Serve(ln)
	if stopping.Load() && (err == nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed)) {
		return nil
	}
	return err
}

// acquireAgentLock takes an exclusive flock on lockPath so only one agent
// owns vsock port 52 at a time. When takeover is true, it records systemd
// ownership in ownedPath, signals the bootstrap supervisor in pidPath (if
// any) to exit, and waits for the lock.
func acquireAgentLock(lockPath, pidPath, ownedPath string, takeover bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	if takeover {
		if ownedPath != "" {
			if err := os.MkdirAll(filepath.Dir(ownedPath), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(ownedPath, nil, 0o644); err != nil {
				return nil, err
			}
		}
		signalBootstrap(pidPath)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			f.Close()
			return nil, fmt.Errorf("agent lock: %w", err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("agent lock %s busy", lockPath)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func signalBootstrap(pidPath string) {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 || pid == os.Getpid() {
		return
	}
	// Confirm the PID is still our bootstrap supervisor, not a recycled PID.
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || !strings.Contains(string(cmdline), "agent-bootstrap\x00") {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
}

func listenVsockRetry(port uint32, wait time.Duration) (net.Listener, error) {
	deadline := time.Now().Add(wait)
	for {
		ln, err := listenVsock(port)
		if err == nil || !errors.Is(err, unix.EADDRINUSE) || time.Now().After(deadline) {
			return ln, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

type vsockAddr uint32

func (vsockAddr) Network() string  { return "vsock" }
func (a vsockAddr) String() string { return fmt.Sprintf("vsock:%d", a) }

type vsockConn struct {
	*os.File
	local vsockAddr
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr(0) }

func (c *vsockConn) CloseWrite() error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := raw.Control(func(fd uintptr) {
		serr = unix.Shutdown(int(fd), unix.SHUT_WR)
	}); err != nil {
		return err
	}
	return serr
}

type vsockListener struct {
	file *os.File
	addr vsockAddr
}

func listenVsock(port uint32) (*vsockListener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind: %w", err)
	}
	if err := unix.Listen(fd, 64); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock listen: %w", err)
	}
	return &vsockListener{file: os.NewFile(uintptr(fd), "vsock-listen"), addr: vsockAddr(port)}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	raw, err := l.file.SyscallConn()
	if err != nil {
		return nil, err
	}
	for {
		var nfd int
		var aerr error
		err := raw.Read(func(fd uintptr) bool {
			nfd, _, aerr = unix.Accept4(int(fd), unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
			return aerr != unix.EAGAIN && aerr != unix.EWOULDBLOCK
		})
		if err != nil {
			return nil, err
		}
		switch aerr {
		case nil:
			return &vsockConn{File: os.NewFile(uintptr(nfd), "vsock"), local: l.addr}, nil
		case unix.EINTR, unix.ECONNABORTED, unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM:
			// Out of descriptors or memory for now: wait for some to free
			// up instead of taking the agent, and every session, down.
			time.Sleep(100 * time.Millisecond)
		default:
			return nil, aerr
		}
	}
}

func (l *vsockListener) Close() error   { return l.file.Close() }
func (l *vsockListener) Addr() net.Addr { return l.addr }

func newAgentHandler(proc, cfgPath string, powerOff func() error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		m, err := measure(proc, cfgPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("POST /poweroff", func(w http.ResponseWriter, _ *http.Request) {
		if err := powerOff(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /files", handleWriteFile)
	mux.HandleFunc("DELETE /files", handleRemoveFile)
	mux.HandleFunc("POST /dial", handleDial)
	mux.HandleFunc("GET /exec", handleExec)
	return mux
}

func validFilePath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/"
}

func parseOctalMode(raw string, def os.FileMode) (os.FileMode, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseUint(raw, 8, 32)
	if err != nil || v > 0o777 {
		return 0, fmt.Errorf("invalid mode %q", raw)
	}
	return os.FileMode(v), nil
}

func handleWriteFile(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := q.Get("path")
	if !validFilePath(path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	mode, err := parseOctalMode(q.Get("mode"), 0o600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dirMode, err := parseOctalMode(q.Get("dir"), 0o700)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, agent.MaxFileSize+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(data) > agent.MaxFileSize {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, dirMode); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := os.Chmod(parent, dirMode); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(parent, ".cyac-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	filesMu.Lock()
	if r.Context().Err() != nil {
		filesMu.Unlock()
		os.Remove(tmpName)
		return
	}
	err = os.Rename(tmpName, path)
	filesMu.Unlock()
	if err != nil {
		os.Remove(tmpName)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var filesMu sync.Mutex

func handleRemoveFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if !validFilePath(path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	filesMu.Lock()
	err := os.Remove(path)
	filesMu.Unlock()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDial dials a TCP address inside the VM and upgrades the HTTP
// connection to a raw bidirectional stream (Upgrade: cyac-tcp).
func handleDial(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), agent.TCPUpgrade) {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return
	}
	addr, err := netip.ParseAddrPort(strings.TrimSpace(r.URL.Query().Get("addr")))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	app, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		app.Close()
		return
	}
	defer conn.Close()
	defer app.Close()

	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", agent.TCPUpgrade)
	if err := rw.Flush(); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		io.Copy(app, rw.Reader)
		closeWrite(app)
		close(done)
	}()
	io.Copy(conn, app)
	closeWrite(conn)
	<-done
}

// closeWrite says "no more data" to the other side but keeps reading.
func closeWrite(c any) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// handleExec upgrades to a WebSocket and runs one command on a PTY:
// text frames carry JSON control messages (start, resize, exit, error)
// and binary frames carry raw terminal I/O.
func handleExec(w http.ResponseWriter, r *http.Request) {
	ws, err := agent.UpgradeWS(w, r)
	if err != nil {
		return
	}
	defer ws.Close()

	sendCtrl := func(msg agent.ExecMessage) {
		if raw, err := json.Marshal(msg); err == nil {
			_ = ws.WriteMessage(agent.OpText, raw)
		}
	}
	sendExit := func(code int) {
		sendCtrl(agent.ExecMessage{Type: "exit", Code: &code})
	}

	op, p, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var req agent.ExecMessage
	if op != agent.OpText || json.Unmarshal(p, &req) != nil || req.Type != "start" || len(req.Args) == 0 {
		sendCtrl(agent.ExecMessage{Type: "error", Text: "cyac-init: expected start message with command"})
		sendExit(127)
		return
	}
	termEnv := req.Term
	if termEnv == "" {
		termEnv = "xterm-256color"
	}
	cmd := exec.Command(req.Args[0], req.Args[1:]...)
	cmd.Dir = "/"
	// NixOS keeps its tools out of the usual directories.
	cmd.Env = []string{defaultEnv + ":/run/wrappers/bin:/run/current-system/sw/bin", "HOME=/root", "TERM=" + termEnv}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		sendCtrl(agent.ExecMessage{Type: "error", Text: "cyac-init: " + err.Error()})
		sendExit(127)
		return
	}
	defer tty.Close()

	// Input ends when the host hangs up; closing the pty then hangs up the
	// command, as a dropped ssh session would.
	go func() {
		defer tty.Close()
		for {
			op, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			switch op {
			case agent.OpBinary:
				if _, err := tty.Write(data); err != nil {
					return
				}
			case agent.OpText:
				var ctrl agent.ExecMessage
				if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" {
					_ = pty.Setsize(tty, &pty.Winsize{Rows: ctrl.Rows, Cols: ctrl.Cols})
				}
			}
		}
	}()

	buf := make([]byte, 32<<10)
	for {
		n, err := tty.Read(buf) // EIO once the command and its children let go
		if n > 0 {
			if werr := ws.WriteMessage(agent.OpBinary, buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	_ = cmd.Wait()
	status := cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		status = 128 + int(ws.Signal())
	}
	sendExit(status)
}
