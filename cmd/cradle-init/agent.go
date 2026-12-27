package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/agent"
)

var agentOOMProtected bool

// serveAgent serves the guest HTTP/WebSocket API on vsock port 52.
func serveAgent() error {
	// Keep the agent out of the OOM killer's path so the host can still
	// poll metrics and deflate the memory balloon under pressure.
	if err := setOOMScoreAdj("/proc/self/oom_score_adj", -1000); err != nil {
		logf("oom_score_adj: %v", err)
	} else {
		agentOOMProtected = true
	}
	ln, err := listenVsock(agent.Port)
	if err != nil {
		return err
	}
	defer ln.Close()
	srv := &http.Server{
		Handler:           newAgentHandler("/proc", configPath, defaultPowerOff),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.Serve(ln)
}

func setOOMScoreAdj(path string, score int) error {
	return os.WriteFile(path, []byte(strconv.Itoa(score)), 0o644)
}

// execResetOOM resets oom_score_adj to 0 before exec'ing args so commands
// launched by the OOM-protected agent never inherit its exemption.
func execResetOOM(args []string) error {
	if err := setOOMScoreAdj("/proc/self/oom_score_adj", 0); err != nil {
		return fmt.Errorf("reset oom_score_adj: %w", err)
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, args, os.Environ())
}

func defaultPowerOff() error {
	return syscall.Kill(1, agent.PowerOffSignal)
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
	mux.Handle("GET /exec", agent.ExecHandler(handleExec))
	return mux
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
	if !agent.VolumeOK(path) {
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
	if err := writeFileAtomic(r.Context(), path, mode, dirMode, data); err != nil {
		if r.Context().Err() == nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	if path == agent.InternalCAPath {
		if err := agent.InstallCA("/", data); err != nil {
			logf("install internal CA: %v", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeFileAtomic(ctx context.Context, path string, mode, dirMode os.FileMode, data []byte) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, dirMode); err != nil {
		return err
	}
	if err := os.Chmod(parent, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".cradle-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			os.Remove(tmpName)
		}
	}()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	filesMu.Lock()
	defer filesMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

var filesMu sync.Mutex

func handleRemoveFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if !agent.VolumeOK(path) {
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
	if path == agent.InternalCAPath {
		if err := agent.InstallCA("/", nil); err != nil {
			logf("remove internal CA: %v", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDial dials a TCP address inside the VM and upgrades the HTTP
// connection to a raw bidirectional stream (Upgrade: cradle-tcp).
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

// handleExec runs one command on a PTY over a WebSocket: text frames carry
// JSON control messages (start, resize, exit, error) and binary frames carry
// raw terminal I/O.
func handleExec(ws *agent.WSConn) {
	defer ws.Close()
	sendExit := func(code int) { _ = ws.WriteControl(agent.ExecMessage{Type: "exit", Code: &code}) }

	_, req, err := ws.ReadFrame()
	if err != nil {
		return
	}
	if req == nil || req.Type != "start" || len(req.Args) == 0 {
		_ = ws.WriteControl(agent.ExecMessage{Type: "error", Text: "cradle-init: expected start message with command"})
		sendExit(127)
		return
	}
	var cmd *exec.Cmd
	if agentOOMProtected {
		cmd = exec.Command(self, append([]string{"exec"}, req.Args...)...)
	} else {
		cmd = exec.Command(req.Args[0], req.Args[1:]...)
	}
	cmd.Dir = "/"
	// NixOS keeps its tools out of the usual directories.
	cmd.Env = []string{defaultEnv + ":/run/wrappers/bin:/run/current-system/sw/bin", "HOME=/root", "TERM=" + cmp.Or(req.Term, "xterm-256color")}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		_ = ws.WriteControl(agent.ExecMessage{Type: "error", Text: "cradle-init: " + err.Error()})
		sendExit(127)
		return
	}
	defer tty.Close()

	// Input ends when the host hangs up; closing the pty then hangs up the
	// command, as a dropped ssh session would.
	go func() {
		defer tty.Close()
		for {
			data, ctrl, err := ws.ReadFrame()
			if err != nil {
				return
			}
			if ctrl == nil {
				if _, err := tty.Write(data); err != nil {
					return
				}
			} else if ctrl.Type == "resize" {
				_ = pty.Setsize(tty, &pty.Winsize{Rows: ctrl.Rows, Cols: ctrl.Cols})
			}
		}
	}()

	buf := make([]byte, 32<<10)
	for {
		n, err := tty.Read(buf) // EIO once the command and its children let go
		if n > 0 && ws.WriteBinary(buf[:n]) != nil {
			break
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
