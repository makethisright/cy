package panel

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"unicode/utf8"

	"github.com/creack/pty"
	"golang.org/x/net/websocket"

	"github.com/makethisright/cradle/internal/conf"
)

type shellClientMsg struct {
	Type string `json:"type"`
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
	Data string `json:"data,omitempty"`
}

type shellServerMsg struct {
	Type    string `json:"type"`
	Pid     int    `json:"pid,omitempty"`
	Data    string `json:"data,omitempty"`
	Code    *int   `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func clampSize(cols, rows uint16) *pty.Winsize {
	if cols == 0 {
		cols = 80
	} else if cols > 500 {
		cols = 500
	}
	if rows == 0 {
		rows = 24
	} else if rows > 200 {
		rows = 200
	}
	return &pty.Winsize{Cols: cols, Rows: rows}
}

// boxShell serves an interactive PTY shell over WebSocket for a running box.
func (p *Plugin) boxShell(w http.ResponseWriter, r *http.Request, by map[string]string) {
	box := r.PathValue("name")
	who := by[conf.TenantOf(box)]
	if who == "" {
		http.Error(w, "no such box", http.StatusNotFound)
		return
	}
	if st, err := p.objects.Load(); err != nil {
		http.Error(w, "the daemon failed", http.StatusInternalServerError)
		return
	} else if st.Config.Boxes[box] == nil {
		http.Error(w, "no such box", http.StatusNotFound)
		return
	}

	websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler: func(ws *websocket.Conn) {
			p.serveShell(ws, box, who)
		},
	}.ServeHTTP(w, r)
}

func (p *Plugin) serveShell(ws *websocket.Conn, box, who string) {
	var writeMu sync.Mutex
	send := func(msg shellServerMsg) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = websocket.JSON.Send(ws, msg)
	}

	var (
		mu   sync.Mutex
		cmd  *exec.Cmd
		tty  *os.File
		done chan struct{}
	)
	stop := func() {
		mu.Lock()
		c, f, d := cmd, tty, done
		cmd, tty, done = nil, nil, nil
		mu.Unlock()
		if f != nil {
			_ = f.Close()
		}
		if c != nil && c.Process != nil {
			_ = c.Process.Kill()
		}
		if d != nil {
			<-d
		}
	}
	defer stop()

	start := func(cols, rows uint16) {
		stop()
		c, err := p.boxes.Command(box, []string{"/bin/bash", "-l"}, false, "xterm-256color")
		if err != nil {
			send(shellServerMsg{Type: "error", Message: err.Error()})
			return
		}
		f, err := pty.StartWithSize(c, clampSize(cols, rows))
		if err != nil {
			send(shellServerMsg{Type: "error", Message: err.Error()})
			return
		}
		d := make(chan struct{})
		mu.Lock()
		cmd, tty, done = c, f, d
		mu.Unlock()
		slog.Info("panel shell started", "by", who, "box", box, "pid", c.Process.Pid)
		send(shellServerMsg{Type: "ready", Pid: c.Process.Pid})

		go func() {
			defer close(d)
			buf := make([]byte, 4096)
			var carry []byte
			for {
				n, rerr := f.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					if len(carry) > 0 {
						chunk = append(carry, chunk...)
						carry = nil
					}
					valid, tail := splitUTF8(chunk)
					if len(tail) > 0 {
						carry = append([]byte(nil), tail...)
					}
					if len(valid) > 0 {
						send(shellServerMsg{Type: "output", Data: string(valid)})
					}
				}
				if rerr != nil {
					if len(carry) > 0 {
						send(shellServerMsg{Type: "output", Data: string(carry)})
					}
					break
				}
			}
			_ = f.Close()
			werr := c.Wait()
			code := 0
			if werr != nil {
				var ee *exec.ExitError
				if errors.As(werr, &ee) {
					code = ee.ExitCode()
				} else {
					code = -1
				}
			}
			slog.Info("panel shell ended", "by", who, "box", box, "code", code)
			send(shellServerMsg{Type: "exit", Code: &code})
		}()
	}

	for {
		var msg shellClientMsg
		if err := websocket.JSON.Receive(ws, &msg); err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Debug("panel shell receive", "box", box, "error", err)
			}
			return
		}
		switch msg.Type {
		case "open":
			start(msg.Cols, msg.Rows)
		case "input":
			mu.Lock()
			f := tty
			mu.Unlock()
			if f != nil && msg.Data != "" {
				_, _ = io.WriteString(f, msg.Data)
			}
		case "resize":
			mu.Lock()
			f := tty
			mu.Unlock()
			if f != nil {
				_ = pty.Setsize(f, clampSize(msg.Cols, msg.Rows))
			}
		case "kill":
			mu.Lock()
			c := cmd
			mu.Unlock()
			if c != nil && c.Process != nil {
				_ = c.Process.Kill()
			}
		}
	}
}

// splitUTF8 separates complete UTF-8 bytes from up to 3 trailing bytes of an
// incomplete multi-byte rune at the end of b.
func splitUTF8(b []byte) (valid, tail []byte) {
	n := len(b)
	for i := 1; i <= 3 && i <= n; i++ {
		if utf8.RuneStart(b[n-i]) {
			if !utf8.FullRune(b[n-i:]) {
				return b[:n-i], b[n-i:]
			}
			break
		}
	}
	return b, nil
}
