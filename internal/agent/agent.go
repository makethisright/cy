// Package agent is what the daemon shares with cyac-init, the PID 1 cyac
// gives VMs and init-less boxes: the box's init config, the initramfs that
// carries both into a VM, and the HTTP/WebSocket protocol over vsock.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/makethisright/cy/internal/api"
)

// Config tells cyac-init what to run.
type Config struct {
	// Mode is "" to hand PID 1 to Args (the image's init, e.g. systemd),
	// "command" to run Args as a child, like a container, and power off
	// when it exits, or "pause" to run nothing and only serve exec.
	Mode string   `json:"mode,omitempty"`
	Args []string `json:"args,omitempty"`
	// The image's environment, working directory and USER, for commands.
	Env  []string `json:"env,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
	User string   `json:"user,omitempty"`
	// DNS, Network (a systemd-networkd config for eth0) and MachineID
	// are written into the box on every start, Hostname on its first,
	// see WriteNetConfig.
	Hostname  string `json:"hostname,omitempty"`
	MachineID string `json:"machine_id,omitempty"`
	DNS       string `json:"dns,omitempty"`
	Network   string `json:"network,omitempty"`
	// Volumes are the paths a VM's cyac-init bind-mounts from its data
	// disk (/dev/vdb), each from the directory VolumeDir names, shortest
	// path first.
	Volumes []string `json:"volumes,omitempty"`
}

// VolumeOK reports whether path can be a volume: a clean absolute path
// other than /. Where a box puts its volumes is its own business, even
// over /etc or /run.
func VolumeOK(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

// VolumeDir is the directory on a box's data disk that holds the volume
// at path, named the way systemd names a path's mount unit:
// /var/lib/docker is var-lib-docker, and a "-" in a name is \x2d.
func VolumeDir(path string) string {
	var b strings.Builder
	for i, c := range []byte(strings.Trim(path, "/")) {
		switch {
		case c == '/':
			b.WriteByte('-')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "\\x%02x", c)
		}
	}
	return b.String()
}

// WriteNetConfig writes c's resolver to /etc/resolv.conf and c.Network to
// /etc/systemd/network/10-cyac.network in the root filesystem at dir,
// before the box's init runs. Doing it on every start keeps a box in step
// with the host when cyac's subnet changes. resolv.conf replaces whatever
// the image has there, including a symlink to systemd-resolved's stub,
// which isn't running yet (or at all) when the box needs DNS.
// c.MachineID, which the host keeps, replaces /etc/machine-id, so a box
// keeps its ID across reseeds and can't pick another.
// /etc/hostname and /etc/hosts (so `hostname -f` resolves) are written
// only where missing, as on a box's first start: disks come from images
// that leave them out, so one image serves every box, and after that
// they are the box's to change. dir is untrusted image content, so the
// writes go through os.Root.
func WriteNetConfig(dir string, c Config) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll("etc/systemd/network", 0o755); err != nil {
		return err
	}
	if c.Hostname != "" {
		for name, content := range map[string]string{
			"etc/hostname": c.Hostname + "\n",
			"etc/hosts":    "127.0.0.1 localhost\n127.0.1.1 " + c.Hostname + "\n::1 localhost ip6-localhost ip6-loopback\n",
		} {
			if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				continue // there already, or something we leave be
			}
			if err := ReplaceFile(root, name, content); err != nil {
				return err
			}
		}
	}
	resolv := "# written by cyac on every start\n"
	if c.DNS != "" { // a box on a sealed network has no resolver
		resolv += "nameserver " + c.DNS + "\n"
	}
	if err := ReplaceFile(root, "etc/resolv.conf", resolv); err != nil {
		return err
	}
	if c.MachineID != "" {
		if err := ReplaceFile(root, "etc/machine-id", c.MachineID+"\n"); err != nil {
			return err
		}
	}
	return ReplaceFile(root, "etc/systemd/network/10-cyac.network", c.Network)
}

// ReplaceFile replaces name in root, without following a symlink there.
func ReplaceFile(root *os.Root, name, content string) error {
	if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// InitPath is where cyac-init copies itself in a VM; the agent runs from
// there once the initramfs is gone.
const InitPath = "/run/cyac/init"

// PowerOffSignal is what the agent sends PID 1 to power off: SIGRTMIN+4,
// which makes systemd power off, and cyac-init stop the box.
const PowerOffSignal = syscall.Signal(38)

// Port is the single vsock port the guest agent's HTTP server listens on.
const Port = 52

// TCPUpgrade is the HTTP Upgrade token for raw TCP forwarding (/dial).
const TCPUpgrade = "cyac-tcp"

// MaxFileSize is the largest file PUT /files accepts.
const MaxFileSize = 1 << 20

// ExecMessage is a JSON control frame on the /exec WebSocket. Binary frames
// carry raw PTY input (host to guest) and output (guest to host).
type ExecMessage struct {
	Type string   `json:"type"`           // "start", "resize", "exit", "error"
	Args []string `json:"args,omitempty"` // start
	Rows uint16   `json:"rows,omitempty"` // start, resize
	Cols uint16   `json:"cols,omitempty"` // start, resize
	Term string   `json:"term,omitempty"` // start
	Code *int     `json:"code,omitempty"` // exit
	Text string   `json:"text,omitempty"` // error
}

// Dial connects to the agent through the VMM's vsock socket, which speaks
// Firecracker's CONNECT protocol (Cloud Hypervisor's does too).
func Dial(uds string) (net.Conn, error) { return dialPort(uds, Port) }

func dialPort(uds string, port int) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", uds, 5*time.Second)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %d\n", port)
	// The VMM answers "OK <port>\n", or hangs up if nothing listens.
	if line, err := readLine(conn); err != nil || !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, errors.New("the box's agent isn't answering (still booting, or a guest kernel without vsock?)")
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// readLine reads a short \n-terminated line a byte at a time, so nothing
// after it is consumed.
func readLine(conn net.Conn) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 512 {
		if _, err := conn.Read(b); err != nil {
			return "", err
		}
		if b[0] == '\n' {
			return strings.TrimSuffix(string(line), "\r"), nil
		}
		line = append(line, b[0])
	}
	return "", errors.New("line too long")
}

func httpClient(uds string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return Dial(uds)
			},
		},
	}
}

// DialTCP connects to addr from inside the VM behind uds by upgrading a
// POST /dial request to a raw TCP stream. Response headers are read a byte
// at a time so the returned *net.UnixConn has no buffered unread bytes and
// can be passed directly over SCM_RIGHTS to cyac proxy.
func DialTCP(uds string, addr netip.AddrPort) (net.Conn, error) {
	conn, err := Dial(uds)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	req := fmt.Sprintf("POST /dial?addr=%s HTTP/1.1\r\nHost: cyac\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n",
		url.QueryEscape(addr.String()), TCPUpgrade)
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	status, err := readLine(conn)
	if err != nil || status == "" {
		conn.Close()
		return nil, fmt.Errorf("dial %s in the box: no answer", addr)
	}
	// Drain headers up to the terminating empty line.
	var contentLen int
	var upgrade string
	headersDone := false
	for range 64 {
		line, err := readLine(conn)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("dial %s in the box: incomplete response headers: %w", addr, err)
		}
		if line == "" {
			headersDone = true
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			key := strings.TrimSpace(k)
			val := strings.TrimSpace(v)
			switch {
			case strings.EqualFold(key, "Content-Length"):
				contentLen, _ = strconv.Atoi(val)
			case strings.EqualFold(key, "Upgrade"):
				upgrade = val
			}
		}
	}
	if !headersDone {
		conn.Close()
		return nil, fmt.Errorf("dial %s in the box: too many response headers", addr)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 101 ") && !strings.HasPrefix(status, "HTTP/1.0 101 ") {
		var reason string
		if n := min(contentLen, 512); n > 0 {
			body := make([]byte, n)
			m, _ := io.ReadFull(conn, body)
			reason = strings.TrimSpace(string(body[:m]))
		}
		conn.Close()
		if reason == "" {
			reason = status
		}
		return nil, fmt.Errorf("dial %s in the box: %s", addr, reason)
	}
	if !strings.EqualFold(upgrade, TCPUpgrade) {
		conn.Close()
		return nil, fmt.Errorf("dial %s in the box: unexpected upgrade %q", addr, upgrade)
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// ReadMetrics asks the agent in the VM behind uds for its metrics
// (GET /metrics). The guest is untrusted: responses over 64 KiB or that
// don't add up are rejected.
func ReadMetrics(uds string) (api.Metrics, error) {
	var m api.Metrics
	resp, err := httpClient(uds, 5*time.Second).Get("http://cyac/metrics")
	if err != nil {
		return m, fmt.Errorf("metrics: %w", err)
	}
	defer resp.Body.Close()
	const maxMetrics = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetrics+1))
	if err != nil {
		return m, fmt.Errorf("metrics: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body[:min(len(body), 512)]))
		if msg == "" {
			msg = resp.Status
		}
		return m, fmt.Errorf("metrics: %s", msg)
	}
	if len(body) > maxMetrics {
		return m, fmt.Errorf("metrics: response exceeds %d bytes", maxMetrics)
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return m, fmt.Errorf("metrics: %w", err)
	}
	return m, CheckMetrics(m)
}

// CheckMetrics reports what doesn't add up in m.
func CheckMetrics(m api.Metrics) error {
	for _, l := range m.Load {
		if !(l >= 0 && l < 1e6) { // NaN fails too
			return fmt.Errorf("metrics: load %v", l)
		}
	}
	if m.MemAvailable > m.MemTotal {
		return fmt.Errorf("metrics: %d bytes available of %d", m.MemAvailable, m.MemTotal)
	}
	for name, d := range m.Disks {
		if name != "root" && name != "data" {
			return fmt.Errorf("metrics: unknown disk %q", name)
		}
		if d.Free > d.Size {
			return fmt.Errorf("metrics: %s disk has %d bytes free of %d", name, d.Free, d.Size)
		}
	}
	if _, ok := m.Disks["root"]; !ok {
		return errors.New("metrics: no root disk")
	}
	return nil
}

// WriteFile atomically writes data to path inside the VM behind uds with
// file permissions mode and parent directory permissions dirMode.
func WriteFile(uds, path string, mode, dirMode os.FileMode, data []byte) error {
	q := url.Values{
		"path": {path},
		"mode": {fmt.Sprintf("%04o", mode.Perm())},
		"dir":  {fmt.Sprintf("%04o", dirMode.Perm())},
	}
	req, err := http.NewRequest(http.MethodPut, "http://cyac/files?"+q.Encode(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := httpClient(uds, 10*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("write %s: %s", path, msg)
	}
	return nil
}

// RemoveFile removes path inside the VM behind uds.
func RemoveFile(uds, path string) error {
	q := url.Values{"path": {path}}
	req, err := http.NewRequest(http.MethodDelete, "http://cyac/files?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := httpClient(uds, 10*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("remove %s: %s", path, msg)
	}
	return nil
}

// PowerOff asks the VM behind uds to power off via POST /poweroff.
func PowerOff(uds string) error {
	resp, err := httpClient(uds, 5*time.Second).Post("http://cyac/poweroff", "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("poweroff: %s", msg)
	}
	return nil
}

// DialExec opens a WebSocket connection to /exec in the VM behind uds.
func DialExec(uds string) (*WSConn, error) {
	conn, err := Dial(uds)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	ws, err := DialWS(conn, "/exec")
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return ws, nil
}

// Run runs args in the VM behind uds with this process's terminal over
// the /exec WebSocket, and returns the command's exit status.
func Run(uds string, args []string) (int, error) {
	ws, err := DialExec(uds)
	if err != nil {
		return 0, err
	}
	defer ws.Close()
	start := ExecMessage{Type: "start", Args: args, Term: os.Getenv("TERM")}
	fd := int(os.Stdin.Fd())
	if w, h, err := term.GetSize(fd); err == nil {
		start.Cols, start.Rows = uint16(w), uint16(h)
	}
	// The guest's pty does the line discipline; this one passes bytes.
	if st, err := term.MakeRaw(fd); err == nil {
		defer term.Restore(fd, st)
	}
	raw, err := json.Marshal(start)
	if err != nil {
		return 0, err
	}
	if err := ws.WriteMessage(OpText, raw); err != nil {
		return 0, err
	}
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				if werr := ws.WriteMessage(OpBinary, buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		op, p, err := ws.ReadMessage()
		if err != nil {
			return 0, fmt.Errorf("agent: %w", err)
		}
		switch op {
		case OpBinary:
			os.Stdout.Write(p)
		case OpText:
			var msg ExecMessage
			if err := json.Unmarshal(p, &msg); err != nil {
				return 0, fmt.Errorf("agent: %w", err)
			}
			switch msg.Type {
			case "exit":
				if msg.Code == nil {
					return 0, errors.New("agent: bad exit frame")
				}
				return *msg.Code, nil
			case "error":
				if msg.Text != "" {
					os.Stdout.WriteString(msg.Text + "\r\n")
				}
			}
		}
	}
}
